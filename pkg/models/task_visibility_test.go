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
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

// freezeNow pins the delayed-visibility clock to *now until the test ends.
func freezeNow(t *testing.T, now *time.Time) {
	t.Helper()
	original := nowFunc
	nowFunc = func() time.Time { return *now }
	t.Cleanup(func() { nowFunc = original })
}

type delayedVisibilitySetup struct {
	project     *Project
	kanbanView  *ProjectView
	hiddenTask  *Task // start date in the future, crosses midnight
	visibleTask *Task // no start date
	legacyTask  *Task // future start date in a project without the rule
	owner       *user.User
	member      *user.User
	admin       *user.User
}

// Two members share the owner's project: one regular (write), one admin. The
// hidden task starts one hour after the frozen now, on the other side of
// midnight UTC, with its start date expressed in a +08:00 zone so the instant
// — not any local date — decides visibility.
func setupDelayedVisibilityProject(t *testing.T, s *xorm.Session, now time.Time) *delayedVisibilitySetup {
	t.Helper()

	owner := &user.User{ID: 1}
	member := &user.User{ID: 2}
	admin := &user.User{ID: 3}

	start := time.Date(2026, 6, 16, 8, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60)) // 2026-06-16 00:30 UTC

	project := &Project{Title: "delayed visibility project", HideTasksUntilStartDate: true}
	require.NoError(t, project.Create(s, owner))

	require.NoError(t, (&ProjectUser{ProjectID: project.ID, Username: "user2", Permission: PermissionWrite}).Create(s, owner))
	require.NoError(t, (&ProjectUser{ProjectID: project.ID, Username: "user3", Permission: PermissionAdmin}).Create(s, owner))

	legacyProject := &Project{Title: "legacy visibility project"}
	require.NoError(t, legacyProject.Create(s, owner))
	require.NoError(t, (&ProjectUser{ProjectID: legacyProject.ID, Username: "user2", Permission: PermissionWrite}).Create(s, owner))

	hiddenTask := &Task{Title: "cross-midnight delayed task", ProjectID: project.ID, StartDate: start}
	require.NoError(t, hiddenTask.Create(s, owner))
	visibleTask := &Task{Title: "always visible task", ProjectID: project.ID}
	require.NoError(t, visibleTask.Create(s, owner))
	legacyTask := &Task{Title: "legacy future task", ProjectID: legacyProject.ID, StartDate: start}
	require.NoError(t, legacyTask.Create(s, owner))

	for _, u := range []*user.User{owner, member, admin} {
		require.NoError(t, (&Subscription{EntityType: SubscriptionEntityProject, EntityID: project.ID}).Create(s, u))
	}

	views, err := getViewsForProject(s, project.ID)
	require.NoError(t, err)
	var kanbanView *ProjectView
	for _, v := range views {
		if v.ViewKind == ProjectViewKindKanban {
			kanbanView = v
		}
	}
	require.NotNil(t, kanbanView)

	return &delayedVisibilitySetup{
		project:     project,
		kanbanView:  kanbanView,
		hiddenTask:  hiddenTask,
		visibleTask: visibleTask,
		legacyTask:  legacyTask,
		owner:       owner,
		member:      member,
		admin:       admin,
	}
}

func taskIDsInCollection(t *testing.T, tc *TaskCollection, a *user.User, search string) []int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	result, _, _, err := tc.ReadAll(s, a, search, 1, 50)
	require.NoError(t, err)
	require.NoError(t, s.Commit())

	ids := []int64{}
	switch res := result.(type) {
	case []*Task:
		for _, task := range res {
			ids = append(ids, task.ID)
		}
	case []*Bucket:
		for _, bucket := range res {
			for _, task := range bucket.Tasks {
				ids = append(ids, task.ID)
			}
		}
	default:
		t.Fatalf("unexpected result type %T", result)
	}
	return ids
}

func subscriberIDs(t *testing.T, taskID int64) []int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	subs, err := GetSubscriptionsForEntity(s, SubscriptionEntityTask, taskID)
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	ids := []int64{}
	for _, sub := range subs {
		ids = append(ids, sub.UserID)
	}
	return ids
}

func TestTaskDelayedVisibility(t *testing.T) {
	// 2026-06-15 23:30 UTC — one hour before the hidden task starts (2026-06-16 00:30 UTC).
	now := time.Date(2026, 6, 15, 23, 30, 0, 0, time.UTC)
	freezeNow(t, &now)

	db.LoadAndAssertFixtures(t)
	var setup *delayedVisibilitySetup
	{
		s := db.NewSession()
		setup = setupDelayedVisibilityProject(t, s, now)
		require.NoError(t, s.Commit())
		s.Close()
	}

	listCollection := &TaskCollection{ProjectID: setup.project.ID}
	kanbanCollection := &TaskCollection{ProjectID: setup.project.ID, ProjectViewID: setup.kanbanView.ID}

	t.Run("list exit before start", func(t *testing.T) {
		memberIDs := taskIDsInCollection(t, listCollection, setup.member, "")
		assert.NotContains(t, memberIDs, setup.hiddenTask.ID)
		assert.Contains(t, memberIDs, setup.visibleTask.ID)

		for _, privileged := range []*user.User{setup.owner, setup.admin} {
			ids := taskIDsInCollection(t, listCollection, privileged, "")
			assert.Contains(t, ids, setup.hiddenTask.ID, "creator/admin see the task early")
		}
	})

	t.Run("search exit before start", func(t *testing.T) {
		assert.Empty(t, taskIDsInCollection(t, listCollection, setup.member, "cross-midnight"))
		assert.Contains(t, taskIDsInCollection(t, listCollection, setup.owner, "cross-midnight"), setup.hiddenTask.ID)
		assert.Contains(t, taskIDsInCollection(t, listCollection, setup.admin, "cross-midnight"), setup.hiddenTask.ID)
	})

	t.Run("kanban exit before start", func(t *testing.T) {
		assert.NotContains(t, taskIDsInCollection(t, kanbanCollection, setup.member, ""), setup.hiddenTask.ID)
		assert.Contains(t, taskIDsInCollection(t, kanbanCollection, setup.owner, ""), setup.hiddenTask.ID)
		assert.Contains(t, taskIDsInCollection(t, kanbanCollection, setup.admin, ""), setup.hiddenTask.ID)
	})

	t.Run("notification exit before start", func(t *testing.T) {
		ids := subscriberIDs(t, setup.hiddenTask.ID)
		assert.NotContains(t, ids, setup.member.ID)
		assert.Contains(t, ids, setup.owner.ID)
		assert.Contains(t, ids, setup.admin.ID)
	})

	t.Run("project without the rule keeps current visibility", func(t *testing.T) {
		legacyCollection := &TaskCollection{ProjectID: setup.legacyTask.ProjectID}
		assert.Contains(t, taskIDsInCollection(t, legacyCollection, setup.member, ""), setup.legacyTask.ID)
	})

	t.Run("all exits open at the start instant", func(t *testing.T) {
		// 2026-06-16 00:30 UTC exactly — the task's start instant, past midnight.
		now = time.Date(2026, 6, 16, 0, 30, 0, 0, time.UTC)
		defer func() { now = time.Date(2026, 6, 15, 23, 30, 0, 0, time.UTC) }()

		assert.Contains(t, taskIDsInCollection(t, listCollection, setup.member, ""), setup.hiddenTask.ID)
		assert.Contains(t, taskIDsInCollection(t, listCollection, setup.member, "cross-midnight"), setup.hiddenTask.ID)
		assert.Contains(t, taskIDsInCollection(t, kanbanCollection, setup.member, ""), setup.hiddenTask.ID)
		assert.Contains(t, subscriberIDs(t, setup.hiddenTask.ID), setup.member.ID)
	})

	t.Run("permission revocation hides the task again", func(t *testing.T) {
		// Granting admin lifts the delay; revoking it hides the task immediately.
		s := db.NewSession()
		_, err := s.Table("users_projects").
			Where("project_id = ? AND user_id = ?", setup.project.ID, setup.member.ID).
			Update(map[string]any{"permission": int(PermissionAdmin)})
		require.NoError(t, err)
		require.NoError(t, s.Commit())
		s.Close()

		assert.Contains(t, taskIDsInCollection(t, listCollection, setup.member, ""), setup.hiddenTask.ID)
		assert.Contains(t, subscriberIDs(t, setup.hiddenTask.ID), setup.member.ID)

		s = db.NewSession()
		_, err = s.Table("users_projects").
			Where("project_id = ? AND user_id = ?", setup.project.ID, setup.member.ID).
			Update(map[string]any{"permission": int(PermissionWrite)})
		require.NoError(t, err)
		require.NoError(t, s.Commit())
		s.Close()

		assert.NotContains(t, taskIDsInCollection(t, listCollection, setup.member, ""), setup.hiddenTask.ID)
		assert.NotContains(t, subscriberIDs(t, setup.hiddenTask.ID), setup.member.ID)
	})
}
