// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package models

import (
	"fmt"
	"sort"
	"time"

	"code.vikunja.io/api/pkg/cron"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"

	"xorm.io/builder"
	"xorm.io/xorm"
)

// FilterHit describes one notification emitted while reconciling a subscription.
type FilterHit struct {
	Subscription *SavedFilterSubscription
	Filter       *SavedFilter
	Version      *SavedFilterVersion
	Subscriber   *user.User
	Task         *Task
	Project      *Project
	Notification *SavedFilterHitNotification
}

// matchingFilterTaskIDsForUser returns the ids of non-deleted tasks that match
// the saved filter's conditions AND live in a project the given user can
// currently read. When candidateIDs is non-empty the evaluation is restricted to
// those tasks (the event-driven path); nil runs the full filter (baseline and
// sweep paths).
//
// Permission is evaluated per subscriber on every call: the filter definition is
// owned by one user but the notification is about what the subscriber may see,
// so a permission revocation immediately removes tasks from the match set.
func matchingFilterTaskIDsForUser(s *xorm.Session, filter *SavedFilter, userID int64, candidateIDs []int64) (map[int64]struct{}, error) {
	matches := make(map[int64]struct{})
	if filter == nil || filter.Filters == nil {
		return matches, nil
	}

	timezone := filter.Filters.FilterTimezone
	if timezone == "" {
		// The filter UI evaluates date-relative expressions in the viewing
		// user's timezone when the saved filter carries none.
		if u, err := user.GetUserByID(s, userID); err == nil && u != nil && u.Timezone != "" {
			timezone = u.Timezone
		}
	}

	cond, joinTaskBuckets, err := parseFilterCond(filter.Filters.Filter, timezone, filter.Filters.FilterIncludeNulls)
	if err != nil {
		if isErrInvalidFilter(err) {
			log.Warningf("Skipping saved filter %d for user %d: filter cannot be parsed: %v", filter.ID, userID, err)
			return matches, nil
		}
		return nil, err
	}

	// A bucket_id condition resolves against task_buckets, which is view scoped;
	// the hit engine has no view, so evaluate through the full collection query
	// (it builds the same join and applies the subscriber's project access).
	if joinTaskBuckets {
		return matchingFilterTaskIDsViaCollection(s, filter, userID)
	}

	permissionCond, err := accessibleProjectIDsCond(s, &user.User{ID: userID}, "tasks.project_id")
	if err != nil {
		return nil, err
	}

	matchCond := builder.And(cond, permissionCond)
	if len(candidateIDs) > 0 {
		matchCond = builder.And(matchCond, builder.In("tasks.id", candidateIDs))
	}

	taskIDs, err := taskIDsMatching(s, matchCond)
	if err != nil {
		return nil, err
	}
	for _, taskID := range taskIDs {
		matches[taskID] = struct{}{}
	}
	return matches, nil
}

// matchingFilterTaskIDsViaCollection is the bucket-filter fallback. It runs the
// normal task collection read as the subscriber and collects task ids. page=0
// disables pagination so the whole result set is considered.
func matchingFilterTaskIDsViaCollection(s *xorm.Session, filter *SavedFilter, userID int64) (map[int64]struct{}, error) {
	collection := *filter.Filters
	collection.ProjectID = 0
	collection.ProjectViewID = 0
	collection.IncludeSubprojects = false
	collection.Expand = nil
	collection.SortBy = nil
	collection.OrderBy = nil
	collection.isSavedFilter = true

	result, _, _, err := collection.ReadAll(s, &user.User{ID: userID}, "", 0, 0)
	if err != nil {
		return nil, err
	}
	tasks, ok := result.([]*Task)
	if !ok {
		return nil, fmt.Errorf("saved filter collection returned unexpected type %T", result)
	}

	matches := make(map[int64]struct{}, len(tasks))
	for _, task := range tasks {
		matches[task.ID] = struct{}{}
	}
	return matches, nil
}

// establishVersionBaseline records every task currently matching the
// (subscription, version) pair as inside without sending notifications. It is a
// no-op once state rows exist for the version, which makes it safe to call on
// every reconciliation and gives new versions and restarts a correct baseline.
func establishVersionBaseline(s *xorm.Session, subscription *SavedFilterSubscription, filter *SavedFilter, version *SavedFilterVersion) error {
	count, err := s.
		Where("subscription_id = ? AND version_id = ?", subscription.ID, version.ID).
		Count(&SavedFilterHitState{})
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	matches, err := matchingFilterTaskIDsForUser(s, filter, subscription.UserID, nil)
	if err != nil {
		return err
	}

	taskIDs := make([]int64, 0, len(matches))
	for taskID := range matches {
		taskIDs = append(taskIDs, taskID)
	}
	sort.Slice(taskIDs, func(i, j int) bool { return taskIDs[i] < taskIDs[j] })

	rows := make([]*SavedFilterHitState, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		rows = append(rows, &SavedFilterHitState{
			SubscriptionID: subscription.ID,
			FilterID:       filter.ID,
			UserID:         subscription.UserID,
			VersionID:      version.ID,
			TaskID:         taskID,
			Inside:         true,
		})
	}
	if len(rows) > 0 {
		if _, err := s.Insert(rows); err != nil {
			return err
		}
	}
	return nil
}

// reconcileSubscription applies the edge state machine for one subscription
// against one filter version. candidateIDs restricts evaluation to the event's
// tasks; nil performs a full sweep. Notifications and state writes share the
// caller's transaction, so a failed notification rolls the edge transition
// back and the event retry can deliver exactly once.
func reconcileSubscription(s *xorm.Session, subscription *SavedFilterSubscription, filter *SavedFilter, version *SavedFilterVersion, subscriber *user.User, candidateIDs []int64) (hits []*FilterHit, err error) {
	if err := establishVersionBaseline(s, subscription, filter, version); err != nil {
		return nil, err
	}

	fullSweep := len(candidateIDs) == 0
	matches, err := matchingFilterTaskIDsForUser(s, filter, subscription.UserID, candidateIDs)
	if err != nil {
		return nil, err
	}

	states := []*SavedFilterHitState{}
	stateQuery := s.Where("subscription_id = ? AND version_id = ?", subscription.ID, version.ID)
	if !fullSweep {
		stateQuery = stateQuery.In("task_id", candidateIDs)
	}
	if err := stateQuery.Find(&states); err != nil {
		return nil, err
	}
	stateByTask := make(map[int64]*SavedFilterHitState, len(states))
	for _, state := range states {
		stateByTask[state.TaskID] = state
	}

	// Entries first, in task-id order so a batch event produces a stable sequence.
	entryTaskIDs := make([]int64, 0, len(matches))
	for taskID := range matches {
		if state := stateByTask[taskID]; state != nil && state.Inside {
			continue
		}
		entryTaskIDs = append(entryTaskIDs, taskID)
	}
	sort.Slice(entryTaskIDs, func(i, j int) bool { return entryTaskIDs[i] < entryTaskIDs[j] })

	now := time.Now().UTC()
	for _, taskID := range entryTaskIDs {
		hit, err := applyFilterHitEntry(s, subscription, filter, version, subscriber, taskID, stateByTask[taskID], now)
		if err != nil {
			return nil, err
		}
		if hit != nil {
			hits = append(hits, hit)
		}
	}

	// Leaves: rows still marked inside whose task no longer matches (condition
	// edit under this version is unlikely, but task changes, done state and
	// permission loss all flow here). Re-arming Inside=false is what allows a
	// later re-entry to notify again.
	for _, state := range states {
		if !state.Inside {
			continue
		}
		if _, stillMatches := matches[state.TaskID]; stillMatches {
			continue
		}
		state.Inside = false
		if _, err := s.ID(state.ID).Cols("inside", "updated").Update(state); err != nil {
			return nil, err
		}
	}

	return hits, nil
}

// applyFilterHitEntry claims the false/absent -> true transition, persists the
// edge and sends the notification. Returns nil hit when the row was claimed by
// a concurrent reconciler (its winner owns the notification).
func applyFilterHitEntry(s *xorm.Session, subscription *SavedFilterSubscription, filter *SavedFilter, version *SavedFilterVersion, subscriber *user.User, taskID int64, state *SavedFilterHitState, now time.Time) (*FilterHit, error) {
	task, err := GetTaskByIDSimple(s, taskID)
	if err != nil {
		if IsErrTaskDoesNotExist(err) {
			// The task was deleted between matching and loading; nothing to notify.
			return nil, nil
		}
		return nil, err
	}

	project, err := GetProjectSimpleByID(s, task.ProjectID)
	if err != nil {
		return nil, err
	}
	task.setIdentifier(project)

	if state == nil {
		state = &SavedFilterHitState{
			SubscriptionID: subscription.ID,
			FilterID:       filter.ID,
			UserID:         subscription.UserID,
			VersionID:      version.ID,
			TaskID:         taskID,
			Inside:         true,
			NotifiedAt:     &now,
		}
		if _, err := s.Insert(state); err != nil {
			// The unique (subscription, version, task) key means a concurrent
			// reconciler already claimed this entry. Its transaction sends the
			// notification; letting the error surface retries this event and the
			// next reconciliation sees the persisted inside row.
			return nil, err
		}
	} else {
		state.Inside = true
		state.NotifiedAt = &now
		if _, err := s.ID(state.ID).Cols("inside", "notified_at", "updated").Update(state); err != nil {
			return nil, err
		}
	}

	notification := &SavedFilterHitNotification{
		Filter:  filter,
		Task:    &task,
		Project: project,
		Target:  subscriber,
	}
	if err := notifications.Notify(subscriber, notification, s); err != nil {
		return nil, err
	}

	return &FilterHit{
		Subscription: subscription,
		Filter:       filter,
		Version:      version,
		Subscriber:   subscriber,
		Task:         &task,
		Project:      project,
		Notification: notification,
	}, nil
}

// ReconcileSavedFilterHitsForTasks reconciles the given tasks against every
// filter subscription that could be affected. It is the event-driven entry
// point: task.created / task.updated / task.restored listeners call it with the
// event's task ids. The caller owns the session and commits.
func ReconcileSavedFilterHitsForTasks(s *xorm.Session, taskIDs []int64) (hits []*FilterHit, err error) {
	taskIDs = uniquePositiveInt64s(taskIDs)
	if len(taskIDs) == 0 {
		return nil, nil
	}

	tasks, err := GetTasksSimpleByIDs(s, taskIDs)
	if err != nil {
		return nil, err
	}

	// Narrow to users with current access to the affected projects; the match
	// query re-checks permissions per subscriber regardless.
	candidateUserIDs := make(map[int64]struct{})
	seenProjects := make(map[int64]struct{})
	for _, task := range tasks {
		if task.ProjectID <= 0 {
			continue
		}
		if _, seen := seenProjects[task.ProjectID]; seen {
			continue
		}
		seenProjects[task.ProjectID] = struct{}{}

		accessUserIDs, accessErr := getUserIDsWithProjectAccess(s, task.ProjectID)
		if accessErr != nil {
			if IsErrProjectDoesNotExist(accessErr) {
				continue
			}
			return nil, accessErr
		}
		for _, userID := range accessUserIDs {
			candidateUserIDs[userID] = struct{}{}
		}
	}

	subscriptions := []*SavedFilterSubscription{}
	query := s.OrderBy("id ASC")
	if len(candidateUserIDs) > 0 {
		userIDs := make([]int64, 0, len(candidateUserIDs))
		for userID := range candidateUserIDs {
			userIDs = append(userIDs, userID)
		}
		sort.Slice(userIDs, func(i, j int) bool { return userIDs[i] < userIDs[j] })
		query = query.In("user_id", userIDs)
	}
	if err := query.Find(&subscriptions); err != nil {
		return nil, err
	}

	filterCache := make(map[int64]*SavedFilter)
	versionCache := make(map[int64]*SavedFilterVersion)
	userCache := make(map[int64]*user.User)

	for _, subscription := range subscriptions {
		filter, ok := filterCache[subscription.FilterID]
		if !ok {
			loaded, loadErr := GetSavedFilterSimpleByID(s, subscription.FilterID)
			if loadErr != nil {
				if IsErrSavedFilterDoesNotExist(loadErr) {
					// Cascade delete should have removed the row; skip defensively.
					continue
				}
				return nil, loadErr
			}
			filter = loaded
			filterCache[subscription.FilterID] = loaded
		}

		version, ok := versionCache[subscription.FilterID]
		if !ok {
			version, err = EnsureSavedFilterVersion(s, filter)
			if err != nil {
				return nil, err
			}
			versionCache[subscription.FilterID] = version
		}

		subscriber, ok := userCache[subscription.UserID]
		if !ok {
			loaded, loadErr := user.GetUserByID(s, subscription.UserID)
			if loadErr != nil {
				if user.IsErrUserDoesNotExist(loadErr) {
					continue
				}
				return nil, loadErr
			}
			subscriber = loaded
			userCache[subscription.UserID] = loaded
		}
		if subscriber.Status != user.StatusActive || subscriber.IsBot() {
			continue
		}

		subHits, reconcileErr := reconcileSubscription(s, subscription, filter, version, subscriber, taskIDs)
		if reconcileErr != nil {
			return nil, reconcileErr
		}
		hits = append(hits, subHits...)
	}

	return hits, nil
}

// ReconcileAllSavedFilterHits runs a full sweep over every subscription. It is
// used by the periodic cron (which also repairs missed events and restarts) and
// by verification tooling. The caller owns the session and commits.
func ReconcileAllSavedFilterHits(s *xorm.Session) (hits []*FilterHit, err error) {
	subscriptions := []*SavedFilterSubscription{}
	if err := s.OrderBy("id ASC").Find(&subscriptions); err != nil {
		return nil, err
	}

	filterCache := make(map[int64]*SavedFilter)
	versionCache := make(map[int64]*SavedFilterVersion)
	userCache := make(map[int64]*user.User)

	for _, subscription := range subscriptions {
		filter, ok := filterCache[subscription.FilterID]
		if !ok {
			loaded, loadErr := GetSavedFilterSimpleByID(s, subscription.FilterID)
			if loadErr != nil {
				if IsErrSavedFilterDoesNotExist(loadErr) {
					continue
				}
				return nil, loadErr
			}
			filter = loaded
			filterCache[subscription.FilterID] = loaded
		}

		version, ok := versionCache[subscription.FilterID]
		if !ok {
			version, err = EnsureSavedFilterVersion(s, filter)
			if err != nil {
				return nil, err
			}
			versionCache[subscription.FilterID] = version
		}

		subscriber, ok := userCache[subscription.UserID]
		if !ok {
			loaded, loadErr := user.GetUserByID(s, subscription.UserID)
			if loadErr != nil {
				if user.IsErrUserDoesNotExist(loadErr) {
					continue
				}
				return nil, loadErr
			}
			subscriber = loaded
			userCache[subscription.UserID] = loaded
		}
		if subscriber.Status != user.StatusActive || subscriber.IsBot() {
			continue
		}

		subHits, reconcileErr := reconcileSubscription(s, subscription, filter, version, subscriber, nil)
		if reconcileErr != nil {
			return nil, reconcileErr
		}
		hits = append(hits, subHits...)
	}

	return hits, nil
}

// ResetFilterHitStatesForLostProjects closes every membership edge of userID
// whose task lives in one of the lost projects. The access-loss cleanup calls
// this in the same transaction as the grant removal; the next reconciliation
// treats those tasks as outside (and suppresses notifications until access is
// restored and the task re-enters).
func ResetFilterHitStatesForLostProjects(s *xorm.Session, userID int64, projectIDs []int64) error {
	if userID <= 0 || len(projectIDs) == 0 {
		return nil
	}

	taskIDsInLostProjects := builder.Select("id").From("tasks").
		Where(builder.In("project_id", projectIDs))

	_, err := s.
		Where(builder.Eq{"user_id": userID}).
		And(builder.In("task_id", taskIDsInLostProjects)).
		Cols("inside").
		Update(&SavedFilterHitState{Inside: false})
	return err
}

func uniquePositiveInt64s(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// RegisterSavedFilterHitReconcileCron schedules the full hit sweep. The sweep is
// the restart/missed-event safety net: event-driven reconciliation handles the
// common path immediately, while this makes a missed or duplicate-safe recovery
// possible without relying on in-memory state.
func RegisterSavedFilterHitReconcileCron() {
	const logPrefix = "[Saved Filter Hit Cron] "

	err := cron.Schedule("*/2 * * * *", func() {
		s := db.NewSession()
		defer s.Close()

		hits, err := ReconcileAllSavedFilterHits(s)
		if err != nil {
			log.Errorf("%sReconciliation failed: %s", logPrefix, err)
			_ = s.Rollback()
			return
		}
		if err := s.Commit(); err != nil {
			log.Errorf("%sCould not commit reconciliation: %s", logPrefix, err)
			return
		}
		if len(hits) > 0 {
			log.Debugf("%sSent %d filter-hit notification(s)", logPrefix, len(hits))
		}
	})
	if err != nil {
		log.Fatalf("Could not register saved filter hit reconcile cron: %s", err)
	}
}
