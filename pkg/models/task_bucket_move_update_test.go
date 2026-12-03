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
	"sync"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

// TestTaskUpdate_BucketMove covers the requirement that a regular task update
// carrying bucket_id follows the exact same manual-view membership rules as
// the dedicated TaskBucket move endpoint: legal same-view moves keep the
// single existing mapping, cross-view/full-bucket/no-write requests are
// rejected with everything unchanged, and legacy clients without bucket_id
// plus the done-bucket automation keep their old behavior.
func TestTaskUpdate_BucketMove(t *testing.T) {
	u := &user.User{ID: 1}

	// assertSingleMapping asserts the task has exactly one mapping in the view
	// and that it points at the expected bucket.
	assertSingleMapping := func(t *testing.T, taskID, viewID, expectedBucketID int64) {
		t.Helper()
		s := db.NewSession()
		defer s.Close()
		mappings := []*TaskBucket{}
		err := s.Where("task_id = ? AND project_view_id = ?", taskID, viewID).Find(&mappings)
		require.NoError(t, err)
		require.Len(t, mappings, 1)
		assert.Equal(t, expectedBucketID, mappings[0].BucketID)
	}

	// newEmptyBucket creates an unlimited bucket in the given view with no
	// tasks in it, so same-view move tests never collide with the fixtures'
	// pre-filled buckets (bucket 2 is already at its limit of 3).
	newEmptyBucket := func(t *testing.T, s *xorm.Session, viewID int64) *Bucket {
		t.Helper()
		b := &Bucket{
			Title:         "move target",
			ProjectViewID: viewID,
			ProjectID:     1,
			CreatedByID:   u.ID,
			Limit:         0,
		}
		// xorm writes the generated autoincrement id onto the bean; the
		// returned int64 is the affected-row count, not the id.
		_, err := s.Insert(b)
		require.NoError(t, err)
		require.NotZero(t, b.ID)
		return b
	}

	t.Run("same-view move through a regular task update keeps one mapping", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		target := newEmptyBucket(t, s, 4) // view 4 is the fixture kanban view of project 1

		// Task 1 starts in bucket 1 of view 4 (manual kanban, project 1).
		task := &Task{ID: 1, BucketID: target.ID}
		require.NoError(t, task.Update(s, u))
		require.NoError(t, s.Commit())

		// The response echoes the bucket the task actually landed in.
		assert.Equal(t, target.ID, task.BucketID)

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id":         1,
			"project_view_id": 4,
			"bucket_id":       target.ID,
		}, false)

		// Still exactly one mapping for (task 1, view 4).
		assertSingleMapping(t, 1, 4, target.ID)
	})

	t.Run("moving into the done bucket marks the task done and syncs other views", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// A second manual kanban view on project 1. Creating it auto-generates
		// To-Do/Doing/Done buckets and seeds every existing project task into
		// its default bucket, so task 1 is already a member of both views.
		secondView := &ProjectView{
			Title:                   "Second Kanban",
			ProjectID:               1,
			ViewKind:                ProjectViewKindKanban,
			BucketConfigurationMode: BucketConfigurationModeManual,
		}
		require.NoError(t, secondView.Create(s, u))
		require.NotZero(t, secondView.DoneBucketID)

		task := &Task{ID: 1, BucketID: 3} // bucket 3 is view 4's done bucket
		require.NoError(t, task.Update(s, u))
		require.NoError(t, s.Commit())

		assert.True(t, task.Done)
		assert.Equal(t, int64(3), task.BucketID)

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 3,
		}, false)
		// The done automation still fans out into the second view's done bucket.
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": secondView.ID, "bucket_id": secondView.DoneBucketID,
		}, false)
		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 1, "done": true,
		}, false)
	})

	t.Run("cross-view bucket id is rejected and leaves the old mapping", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		secondView := &ProjectView{
			Title:                   "Second Kanban",
			ProjectID:               1,
			ViewKind:                ProjectViewKindKanban,
			BucketConfigurationMode: BucketConfigurationModeManual,
		}
		require.NoError(t, secondView.Create(s, u))

		// View creation seeds task 1 into the new view's default bucket.
		// Remove that membership so the task is not a member of the second
		// view: targeting one of its buckets must then be rejected.
		deleted, err := s.Where("task_id = ? AND project_view_id = ?", 1, secondView.ID).
			Delete(&TaskBucket{})
		require.NoError(t, err)
		require.Equal(t, int64(1), deleted)

		target := newEmptyBucket(t, s, secondView.ID)

		task := &Task{ID: 1, BucketID: target.ID, Title: "renamed during rejected move"}
		err = task.Update(s, u)
		require.ErrorIs(t, err, ErrGenericForbidden{})
		require.NoError(t, s.Rollback())

		// Old mapping untouched, no mapping created in the second view.
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertMissing(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": secondView.ID,
		})
		db.AssertMissing(t, "tasks", map[string]interface{}{
			"id": 1, "title": "renamed during rejected move",
		})
	})

	t.Run("a bucket in another project is rejected", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Bucket 4 belongs to view 8 of project 2; task 1 lives in project 1
		// and has no mapping in view 8, so the membership check fails closed.
		task := &Task{ID: 1, BucketID: 4}
		err := task.Update(s, u)
		require.ErrorIs(t, err, ErrGenericForbidden{})
		require.NoError(t, s.Rollback())

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertMissing(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "bucket_id": 4,
		})
	})

	t.Run("a full bucket is rejected and leaves the old mapping", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Bucket 2 on view 4 has limit 3 and already holds tasks 3, 4, 5.
		task := &Task{ID: 1, BucketID: 2}
		err := task.Update(s, u)
		require.Error(t, err)
		assert.True(t, IsErrBucketLimitExceeded(err))
		require.NoError(t, s.Rollback())

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertMissing(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "bucket_id": 2,
		})
	})

	t.Run("a read-only user cannot move the task", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		target := newEmptyBucket(t, s, 4)

		// User 15 has no access to project 1 (see project fixtures).
		reader := &user.User{ID: 15}
		task := &Task{ID: 1, BucketID: target.ID}
		err := task.Update(s, reader)
		require.ErrorIs(t, err, ErrGenericForbidden{})
		require.NoError(t, s.Rollback())

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
	})

	t.Run("legacy update without bucket_id does not touch the mapping", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Old clients only send scalar task fields, no bucket_id.
		task := &Task{ID: 1, Title: "renamed only"}
		require.NoError(t, task.Update(s, u))
		require.NoError(t, s.Commit())

		assert.Equal(t, int64(0), task.BucketID) // nothing requested, nothing echoed
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 1, "title": "renamed only",
		}, false)
	})

	t.Run("moving out of the done bucket through a full update un-marks the task done", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Task 2 is done and sits in view 4's done bucket (3). A full task
		// update targeting the default bucket must behave exactly like the
		// dedicated move endpoint and reopen the task.
		task := &Task{ID: 2, BucketID: 1}
		require.NoError(t, task.Update(s, u))
		require.NoError(t, s.Commit())

		assert.False(t, task.Done)
		assert.Equal(t, int64(1), task.BucketID)
		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 2, "done": false,
		}, false)
		assertSingleMapping(t, 2, 4, 1)
	})

	t.Run("partial bucket move out of the done bucket reopens the task", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Only bucket_id is provided; the stored done=true must not block the
		// move, and the move itself un-marks the task.
		updated, err := updateTasks(s, u, &Task{BucketID: 1}, []int64{2}, []string{"bucket_id"})
		require.NoError(t, err)
		require.Len(t, updated, 1)
		require.NoError(t, s.Commit())

		assert.False(t, updated[0].Done)
		assert.Equal(t, int64(1), updated[0].BucketID)
		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 2, "done": false,
		}, false)
		assertSingleMapping(t, 2, 4, 1)
	})

	t.Run("partial update with bucket_id moves the task and nothing else", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		target := newEmptyBucket(t, s, 4)

		updated, err := updateTasks(s, u, &Task{BucketID: target.ID}, []int64{1}, []string{"bucket_id"})
		require.NoError(t, err)
		require.Len(t, updated, 1)
		require.NoError(t, s.Commit())

		assert.Equal(t, target.ID, updated[0].BucketID)
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": target.ID,
		}, false)
		assertSingleMapping(t, 1, 4, target.ID)
	})
}

// TestTaskUpdate_BucketMove_ConcurrentDuplicate verifies that concurrent
// updates moving the same task into the same bucket cannot produce duplicate
// task_buckets rows: the task row lock serializes them and the upsert keeps
// the single (task_id, project_view_id) mapping.
func TestTaskUpdate_BucketMove_ConcurrentDuplicate(t *testing.T) {
	if db.Type() == schemas.SQLITE {
		t.Skip("SQLite has no row locks; concurrency is covered on MySQL/Postgres")
	}

	db.LoadAndAssertFixtures(t)
	u := &user.User{ID: 1}

	setup := db.NewSession()
	target := &Bucket{
		Title:         "concurrent target",
		ProjectViewID: 4,
		ProjectID:     1,
		CreatedByID:   u.ID,
	}
	_, err := setup.Insert(target)
	require.NoError(t, err)
	require.NotZero(t, target.ID)
	require.NoError(t, setup.Commit())
	require.NoError(t, setup.Close())

	const goroutines = 8
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			s := db.NewSession()
			defer s.Close()
			err := (&Task{ID: 1, BucketID: target.ID}).Update(s, u)
			if err == nil {
				err = s.Commit()
			} else {
				_ = s.Rollback()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	db.AssertExists(t, "task_buckets", map[string]interface{}{
		"task_id": 1, "project_view_id": 4, "bucket_id": target.ID,
	}, false)

	s := db.NewSession()
	defer s.Close()
	mappings := []*TaskBucket{}
	err = s.Where("task_id = ? AND project_view_id = ?", 1, 4).Find(&mappings)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	assert.Equal(t, target.ID, mappings[0].BucketID)
}
