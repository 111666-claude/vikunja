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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scenario ids are far above the fixture id range so the story is self-contained
// even though LoadAndAssertFixtures resets the shared in-memory database.
const (
	sfScenarioOwnerID int64 = 965001
	sfScenarioSubID   int64 = 965002

	sfScenarioProjectA int64 = 965101
	sfScenarioProjectB int64 = 965102

	sfScenarioTask1 int64 = 965201 // project A: exists before subscribing -> baseline only
	sfScenarioTask2 int64 = 965202 // project A: enters, duplicates, leaves/re-enters, enters new version
	sfScenarioTask3 int64 = 965203 // project B: enters, then the subscriber is revoked from project B

	sfScenarioOwnerName = "sf-hit-owner-65"
	sfScenarioSubName   = "sf-hit-subscriber-65"
)

type sfHitNotificationRow struct {
	ID           int64  `xorm:"id"`
	Name         string `xorm:"name"`
	NotifiableID int64  `xorm:"notifiable_id"`
	Notification string `xorm:"notification"`
}

func sfHitName() string {
	return (&SavedFilterHitNotification{}).Name()
}

func sfCleanupHitTables(t *testing.T) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.Where("id > 0").Delete(&SavedFilterHitState{})
	require.NoError(t, err)
	_, err = s.Where("id > 0").Delete(&SavedFilterVersion{})
	require.NoError(t, err)
	_, err = s.Where("id > 0").Delete(&SavedFilterSubscription{})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func sfCountHitNotifications(t *testing.T) int {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Table("notifications").
		Where("name = ? AND notifiable_id = ?", sfHitName(), sfScenarioSubID).
		Count()
	require.NoError(t, err)
	return int(count)
}

// sfHitSequence returns the ordered task ids of the scenario subscriber's
// filter-hit notifications, oldest first, by reading the persisted rows.
func sfHitSequence(t *testing.T) []int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	rows := []*sfHitNotificationRow{}
	require.NoError(t, s.Table("notifications").
		Where("name = ? AND notifiable_id = ?", sfHitName(), sfScenarioSubID).
		OrderBy("id ASC").
		Find(&rows))

	sequence := make([]int64, 0, len(rows))
	for _, row := range rows {
		payload := &SavedFilterHitNotification{}
		require.NoError(t, json.Unmarshal([]byte(row.Notification), payload))
		require.NotNil(t, payload.Task, "hit notification %d has no task payload", row.ID)
		sequence = append(sequence, payload.Task.ID)
	}
	return sequence
}

func sfCurrentVersionID(t *testing.T, filterID int64) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	version := &SavedFilterVersion{}
	has, err := s.Where("filter_id = ?", filterID).OrderBy("version DESC").Get(version)
	require.NoError(t, err)
	require.True(t, has)
	return version.ID
}

func sfHitStateInside(t *testing.T, subscriptionID, versionID, taskID int64) bool {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	state := &SavedFilterHitState{}
	has, err := s.
		Where("subscription_id = ? AND version_id = ? AND task_id = ?", subscriptionID, versionID, taskID).
		Get(state)
	require.NoError(t, err)
	require.True(t, has, "missing hit state for sub=%d version=%d task=%d", subscriptionID, versionID, taskID)
	return state.Inside
}

// sfHitStateExistsInside reports the persisted edge without requiring the row
// to exist (used to assert a task was never baselined into a version).
func sfHitStateExistsInside(t *testing.T, subscriptionID, versionID, taskID int64) bool {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	state := &SavedFilterHitState{}
	has, err := s.
		Where("subscription_id = ? AND version_id = ? AND task_id = ?", subscriptionID, versionID, taskID).
		Get(state)
	require.NoError(t, err)
	return has && state.Inside
}

func sfInsertScenarioTask(t *testing.T, id, projectID, index, priority int64, title string, done bool) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.Insert(&Task{
		ID:        id,
		ProjectID: projectID,
		Index:     index,
		Title:     title,
		Done:      done,
		Priority:  priority,
	})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func sfSetTaskDone(t *testing.T, taskID int64, done bool) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.ID(taskID).Cols("done").Update(&Task{Done: done})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func sfSetTaskPriority(t *testing.T, taskID, priority int64) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.ID(taskID).Cols("priority").Update(&Task{Priority: priority})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

// sfFireHitListener delivers a task event through the real registered listener
// Handle (its own session and transaction), exactly like the watermill consumer.
func sfFireHitListener(t *testing.T, taskID int64) {
	t.Helper()
	events.TestListener(t,
		&TaskUpdatedEvent{
			Task: &Task{ID: taskID},
			Doer: &user.User{ID: sfScenarioOwnerID},
		},
		&SavedFilterHitListener{})
}

func sfRunHitSweep(t *testing.T) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := ReconcileAllSavedFilterHits(s)
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

// TestSavedFilterHitNotificationsScenario verifies the complete notification
// sequence with two projects, three tasks and one permission revocation:
//
//	baseline (T1 already matches at subscribe) -> no notification
//	T2 enters project A                 -> notify T2
//	duplicate event + restart sweep     -> no duplicate
//	T2 leaves (done) then re-enters     -> notify T2 again
//	T3 enters project B                 -> notify T3
//	filter conditions edited (v2)       -> new version + baseline, no flood
//	T2 enters the v2 result             -> notify T2 (version-scoped edge)
//	filter broadened back (v3)          -> new version + baseline, no flood
//	revoke subscriber access to project B -> T3 edge closed, nothing sent
//	duplicate T3 event + restart sweep  -> still no notification
//	re-grant project B + sweep          -> T3 re-enters -> notify T3 (resume)
func TestSavedFilterHitNotificationsScenario(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	sfCleanupHitTables(t)
	t.Cleanup(func() { sfCleanupHitTables(t) })

	// ---- Cast: one filter owner, one subscriber, two projects -----------------
	setup := db.NewSession()
	defer setup.Close()
	_, err := setup.Insert(
		&user.User{ID: sfScenarioOwnerID, Username: sfScenarioOwnerName, Email: "sf-owner-65@example.com", Issuer: "local", BotOwnerID: 0, Status: user.StatusActive},
		&user.User{ID: sfScenarioSubID, Username: sfScenarioSubName, Email: "sf-sub-65@example.com", Issuer: "local", BotOwnerID: 0, Status: user.StatusActive},
	)
	require.NoError(t, err)

	insertTestProject(t, setup, &Project{ID: sfScenarioProjectA, OwnerID: sfScenarioOwnerID, Title: "Scenario Project A"})
	insertTestProject(t, setup, &Project{ID: sfScenarioProjectB, OwnerID: sfScenarioOwnerID, Title: "Scenario Project B"})

	// The subscriber initially has read access to both projects.
	_, err = setup.Insert(
		&ProjectUser{UserID: sfScenarioSubID, ProjectID: sfScenarioProjectA, Permission: PermissionRead},
		&ProjectUser{UserID: sfScenarioSubID, ProjectID: sfScenarioProjectB, Permission: PermissionRead},
	)
	require.NoError(t, err)

	// T1 exists before the subscription and is the baseline member.
	_, err = setup.Insert(&Task{
		ID:        sfScenarioTask1,
		ProjectID: sfScenarioProjectA,
		Index:     sfScenarioTask1,
		Title:     "Baseline task in project A",
		Done:      false,
		Priority:  1,
	})
	require.NoError(t, err)

	filter := &SavedFilter{
		Title:       "Team pending queue (scenario 65)",
		Description: "saved filter hit notification sequence",
		Filters:     &TaskCollection{Filter: "done = false", FilterTimezone: "UTC"},
	}
	require.NoError(t, filter.Create(setup, &user.User{ID: sfScenarioOwnerID}))
	require.NoError(t, setup.Commit())

	filterID := filter.ID
	v1ID := sfCurrentVersionID(t, filterID)
	assert.Positive(t, v1ID, "version 1 row exists")

	// ---- Subscribe: current matches (T1 only) become the baseline ----------
	subSession := db.NewSession()
	subscription, err := SubscribeToSavedFilter(subSession, filterID, sfScenarioSubID)
	require.NoError(t, err)
	require.NoError(t, subSession.Commit())
	_ = subSession.Close()

	require.Equal(t, 0, sfCountHitNotifications(t), "baseline must not notify")
	assert.True(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask1), "T1 is a baseline inside row")

	// ---- 1. T2 newly enters project A -> exactly one notification ------------
	sfInsertScenarioTask(t, sfScenarioTask2, sfScenarioProjectA, sfScenarioTask2, 2, "New queue task in project A", false)
	sfFireHitListener(t, sfScenarioTask2)
	assert.Equal(t, []int64{sfScenarioTask2}, sfHitSequence(t), "first entry sequence")
	require.Equal(t, 1, sfCountHitNotifications(t))
	assert.True(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask2))

	// ---- 2. Duplicate event and a restart-style sweep must not double-send ---
	sfFireHitListener(t, sfScenarioTask2) // redelivery of the same event
	sfRunHitSweep(t)                      // cron / process restart reconciliation
	sfFireHitListener(t, sfScenarioTask2) // another repeated event
	assert.Equal(t, []int64{sfScenarioTask2}, sfHitSequence(t), "duplicates and restart are idempotent")
	require.Equal(t, 1, sfCountHitNotifications(t))

	// ---- 3. T2 leaves the result (done) and re-enters -> notifies again -----
	sfSetTaskDone(t, sfScenarioTask2, true)
	sfFireHitListener(t, sfScenarioTask2)
	assert.False(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask2), "done task leaves the result")
	require.Equal(t, 1, sfCountHitNotifications(t), "leaving never notifies")

	sfSetTaskDone(t, sfScenarioTask2, false)
	sfFireHitListener(t, sfScenarioTask2)
	assert.True(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask2), "re-entry arms the edge again")
	assert.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2}, sfHitSequence(t), "leave/re-enter produces a second T2 hit")
	require.Equal(t, 2, sfCountHitNotifications(t))

	// Repeated re-entry event still dedupes against the persisted inside row.
	sfFireHitListener(t, sfScenarioTask2)
	sfRunHitSweep(t)
	assert.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2}, sfHitSequence(t))
	require.Equal(t, 2, sfCountHitNotifications(t))

	// ---- 4. T3 enters via project B (second project) -----------------------
	sfInsertScenarioTask(t, sfScenarioTask3, sfScenarioProjectB, sfScenarioTask3, 3, "New queue task in project B", false)
	sfFireHitListener(t, sfScenarioTask3)
	assert.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2, sfScenarioTask3}, sfHitSequence(t), "T3 in project B notifies")
	require.Equal(t, 3, sfCountHitNotifications(t))
	assert.True(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask3))

	// ---- 5. Edit filter conditions -> version 2 + recomputed baseline -------
	sfSetTaskPriority(t, sfScenarioTask1, 5) // T1 matches the stricter condition at baseline time
	editSession := db.NewSession()
	filter.Filters.Filter = "done = false && priority >= 5"
	require.NoError(t, filter.Update(editSession, &user.User{ID: sfScenarioOwnerID}))
	require.NoError(t, editSession.Commit())
	_ = editSession.Close()

	v2ID := sfCurrentVersionID(t, filterID)
	assert.NotEqual(t, v1ID, v2ID, "condition edit mints a new version")
	require.Equal(t, 3, sfCountHitNotifications(t), "new-version baseline must not replay current matches")
	assert.True(t, sfHitStateInside(t, subscription.ID, v2ID, sfScenarioTask1), "T1 is v2 baseline")
	assert.False(t, sfHitStateExistsInside(t, subscription.ID, v2ID, sfScenarioTask2), "T2 has no v2 state before it matches")

	// T2 did not match the v2 baseline (priority 2); raising its priority makes
	// it enter the new version -> one version-scoped notification.
	sfSetTaskPriority(t, sfScenarioTask2, 5)
	sfFireHitListener(t, sfScenarioTask2)
	assert.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2, sfScenarioTask3, sfScenarioTask2},
		sfHitSequence(t), "entry under the new version notifies once")
	require.Equal(t, 4, sfCountHitNotifications(t))
	assert.True(t, sfHitStateInside(t, subscription.ID, v2ID, sfScenarioTask2))
	sfFireHitListener(t, sfScenarioTask2)
	sfRunHitSweep(t)
	require.Equal(t, 4, sfCountHitNotifications(t), "v2 duplicate/restart stays deduped")

	// ---- 6. Edit back to the broad condition -> version 3 + baseline ---------
	editSession2 := db.NewSession()
	filter.Filters.Filter = "done = false"
	require.NoError(t, filter.Update(editSession2, &user.User{ID: sfScenarioOwnerID}))
	require.NoError(t, editSession2.Commit())
	_ = editSession2.Close()

	v3ID := sfCurrentVersionID(t, filterID)
	assert.NotEqual(t, v2ID, v3ID, "second condition edit mints version 3")
	require.Equal(t, 4, sfCountHitNotifications(t), "v3 baseline must not notify")
	for _, taskID := range []int64{sfScenarioTask1, sfScenarioTask2, sfScenarioTask3} {
		assert.True(t, sfHitStateInside(t, subscription.ID, v3ID, taskID), "T%d is v3 baseline", taskID)
	}

	// ---- 7. One revocation: subscriber loses read access to project B -------
	revokeSession := db.NewSession()
	projectUser := &ProjectUser{ProjectID: sfScenarioProjectB, Username: sfScenarioSubName}
	require.NoError(t, projectUser.Delete(revokeSession, &user.User{ID: sfScenarioOwnerID}))
	require.NoError(t, revokeSession.Commit())
	_ = revokeSession.Close()

	// Revocation closes the edge for T3 in every version without sending.
	require.Equal(t, 4, sfCountHitNotifications(t), "revocation itself never notifies")
	assert.False(t, sfHitStateInside(t, subscription.ID, v3ID, sfScenarioTask3), "T3 v3 edge closed by revocation")
	assert.False(t, sfHitStateInside(t, subscription.ID, v1ID, sfScenarioTask3), "T3 v1 edge closed by revocation")

	// Events and sweeps while revoked must not produce a T3 notification.
	sfFireHitListener(t, sfScenarioTask3)
	sfFireHitListener(t, sfScenarioTask2)
	sfRunHitSweep(t)
	sfFireHitListener(t, sfScenarioTask3)

	finalSequence := sfHitSequence(t)
	require.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2, sfScenarioTask3, sfScenarioTask2}, finalSequence,
		"notification sequence through the revocation checkpoint")
	require.Equal(t, 4, sfCountHitNotifications(t), "no notification while project B access is revoked")

	t.Logf("FILTER HIT SEQUENCE (through revocation): %s", formatSFSequence(finalSequence))

	// ---- 8. Access restored: subscription resumes, T3 re-enters --------------
	grantSession := db.NewSession()
	_, err = grantSession.Insert(&ProjectUser{
		UserID:     sfScenarioSubID,
		ProjectID:  sfScenarioProjectB,
		Permission: PermissionRead,
	})
	require.NoError(t, err)
	require.NoError(t, grantSession.Commit())
	_ = grantSession.Close()

	sfRunHitSweep(t)
	require.Equal(t, 5, sfCountHitNotifications(t), "restored access + re-entry notifies again")
	resumedSequence := sfHitSequence(t)
	require.Equal(t, []int64{sfScenarioTask2, sfScenarioTask2, sfScenarioTask3, sfScenarioTask2, sfScenarioTask3}, resumedSequence)

	// Another restart sweep and a duplicate event must not double-send the resume hit.
	sfRunHitSweep(t)
	sfFireHitListener(t, sfScenarioTask3)
	require.Equal(t, 5, sfCountHitNotifications(t))
	t.Logf("FILTER HIT SEQUENCE (after access restored): %s", formatSFSequence(resumedSequence))
}

func formatSFSequence(sequence []int64) string {
	names := map[int64]string{
		sfScenarioTask1: "T1(baseline)",
		sfScenarioTask2: "T2(A)",
		sfScenarioTask3: "T3(B)",
	}
	parts := make([]string, 0, len(sequence))
	for _, taskID := range sequence {
		parts = append(parts, fmt.Sprintf("%s#%d", names[taskID], taskID))
	}
	return " -> " + strings.Join(parts, " -> ")
}

// TestSavedFilterSubscriptionLifecycle covers the subscription service contract:
// idempotent subscribe, lookup, not-found error, idempotent unsubscribe and
// cascade deletion with the filter.
func TestSavedFilterSubscriptionLifecycle(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	sfCleanupHitTables(t)
	t.Cleanup(func() { sfCleanupHitTables(t) })

	setup := db.NewSession()
	defer setup.Close()
	filter := &SavedFilter{
		Title:   "Lifecycle filter",
		Filters: &TaskCollection{Filter: "done = false"},
	}
	require.NoError(t, filter.Create(setup, &user.User{ID: 1}))
	require.NoError(t, setup.Commit())
	filterID := filter.ID

	s := db.NewSession()
	defer s.Close()

	sub, err := SubscribeToSavedFilter(s, filterID, 2)
	require.NoError(t, err)
	assert.Equal(t, filterID, sub.FilterID)
	assert.Equal(t, int64(2), sub.UserID)

	// Subscribing again returns the same row and re-baselines without error.
	subAgain, err := SubscribeToSavedFilter(s, filterID, 2)
	require.NoError(t, err)
	assert.Equal(t, sub.ID, subAgain.ID)

	got, err := GetSavedFilterSubscription(s, filterID, 2)
	require.NoError(t, err)
	assert.Equal(t, sub.ID, got.ID)

	_, err = GetSavedFilterSubscription(s, filterID, 3)
	require.Error(t, err)
	assert.True(t, IsErrSavedFilterSubscriptionNotFound(err))

	version := &SavedFilterVersion{}
	hasVersion, err := s.Where("filter_id = ?", filterID).OrderBy("version DESC").Get(version)
	require.NoError(t, err)
	require.True(t, hasVersion)
	assert.Equal(t, int64(1), version.Version)

	subs, err := ListSavedFilterSubscriptions(s, filterID)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	assert.NotNil(t, subs[0].User, "subscriber user is loaded for the owner list")
	assert.Equal(t, int64(2), subs[0].User.ID)

	require.NoError(t, UnsubscribeFromSavedFilter(s, filterID, 2))
	_, err = GetSavedFilterSubscription(s, filterID, 2)
	assert.True(t, IsErrSavedFilterSubscriptionNotFound(err))
	// Unsubscribing again is a no-op.
	require.NoError(t, UnsubscribeFromSavedFilter(s, filterID, 2))
	require.NoError(t, s.Commit())

	// Re-subscribe and delete the filter: all hit data cascades.
	s2 := db.NewSession()
	sub2, err := SubscribeToSavedFilter(s2, filterID, 2)
	require.NoError(t, err)
	require.NoError(t, s2.Commit())
	_ = s2.Close()

	s3 := db.NewSession()
	require.NoError(t, DeleteSavedFilterHitData(s3, filterID))
	require.NoError(t, s3.Commit())
	_ = s3.Close()

	s4 := db.NewSession()
	defer s4.Close()
	subCount, err := s4.Where("filter_id = ?", filterID).Count(&SavedFilterSubscription{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), subCount)
	stateCount, err := s4.Where("subscription_id = ?", sub2.ID).Count(&SavedFilterHitState{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), stateCount)
	versionCount, err := s4.Where("filter_id = ?", filterID).Count(&SavedFilterVersion{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), versionCount)
}
