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
	"strings"
	"sync"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The sync log tables have no fixtures, so rows written by other tests of
// this package would leak into these tests. Each test starts from empty
// tables and uses freshly created projects, which no other test touches.
func truncateTaskSyncTables(t *testing.T) {
	t.Helper()
	_, err := x.Exec("DELETE FROM task_sync_events")
	require.NoError(t, err)
	_, err = x.Exec("DELETE FROM project_sync_states")
	require.NoError(t, err)
}

func createTaskSyncTestProject(t *testing.T, title string) *Project {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	p := &Project{Title: title}
	require.NoError(t, p.Create(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	return p
}

func createTaskCommitted(t *testing.T, projectID int64, title string) *Task {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	task := &Task{Title: title, ProjectID: projectID}
	require.NoError(t, task.Create(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	return task
}

func syncFromSeq(t *testing.T, projectID, seq int64) string {
	t.Helper()
	return encodeTaskSyncCursor(taskSyncCursor{ProjectID: projectID, Seq: seq, Epoch: 0})
}

func getSyncPage(t *testing.T, projectID int64, cursor string, limit int) *TaskSyncPage {
	t.Helper()
	s := db.NewReadSession()
	defer s.Close()
	page, err := GetTaskSyncChanges(s, &user.User{ID: 1}, projectID, cursor, limit)
	require.NoError(t, err)
	return page
}

// syncAll follows the cursor chain from seq 0 and returns every change.
func syncAll(t *testing.T, projectID int64, limit int) []*TaskSyncChange {
	t.Helper()
	all := []*TaskSyncChange{}
	cursor := syncFromSeq(t, projectID, 0)
	for {
		page := getSyncPage(t, projectID, cursor, limit)
		all = append(all, page.Changes...)
		cursor = page.NextCursor
		if !page.HasMore {
			return all
		}
	}
}

func requireContiguousSeqs(t *testing.T, changes []*TaskSyncChange) {
	t.Helper()
	for i, ch := range changes {
		require.Equal(t, int64(i+1), ch.Seq, "seq of change %d (task %d, %s)", i, ch.TaskID, ch.Type)
	}
}

func TestTaskSync_CreateRenameDeleteSequence(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync sequence")

	task1 := createTaskCommitted(t, project.ID, "first")
	task2 := createTaskCommitted(t, project.ID, "second")

	// Rename task1
	s := db.NewSession()
	require.NoError(t, (&Task{ID: task1.ID, Title: "renamed"}).Update(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	// Delete task2
	s = db.NewSession()
	require.NoError(t, (&Task{ID: task2.ID}).Delete(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	// A fresh client without cursor gets an empty page at the current head.
	head := getSyncPage(t, project.ID, "", 10)
	require.Empty(t, head.Changes)
	require.False(t, head.HasMore)
	require.NotEmpty(t, head.NextCursor)

	// Page 1 from the beginning: 3 of the 4 changes.
	page1 := getSyncPage(t, project.ID, syncFromSeq(t, project.ID, 0), 3)
	require.Len(t, page1.Changes, 3)
	require.True(t, page1.HasMore)

	require.Equal(t, TaskSyncChangeCreated, page1.Changes[0].Type)
	require.Equal(t, task1.ID, page1.Changes[0].TaskID)
	require.NotNil(t, page1.Changes[0].Task)
	require.Equal(t, TaskSyncChangeCreated, page1.Changes[1].Type)
	require.Equal(t, task2.ID, page1.Changes[1].TaskID)
	require.Equal(t, TaskSyncChangeUpdated, page1.Changes[2].Type)
	require.Equal(t, task1.ID, page1.Changes[2].TaskID)
	// The task payload reflects the current state, not the state at seq time.
	require.Equal(t, "renamed", page1.Changes[2].Task.Title)

	// Retrying the same cursor returns the identical page.
	retry := getSyncPage(t, project.ID, syncFromSeq(t, project.ID, 0), 3)
	require.Equal(t, page1, retry)

	// Page 2: the tombstone.
	page2 := getSyncPage(t, project.ID, page1.NextCursor, 3)
	require.Len(t, page2.Changes, 1)
	require.False(t, page2.HasMore)
	require.Equal(t, TaskSyncChangeDeleted, page2.Changes[0].Type)
	require.Equal(t, task2.ID, page2.Changes[0].TaskID)
	require.Nil(t, page2.Changes[0].Task)

	requireContiguousSeqs(t, append(page1.Changes, page2.Changes...))

	// The head cursor from before the changes now serves all of them.
	fromHead := getSyncPage(t, project.ID, head.NextCursor, 10)
	require.Empty(t, fromHead.Changes)
	require.False(t, fromHead.HasMore)

	// Applying the stream to an empty client state yields the live task set.
	live := map[int64]bool{}
	for _, ch := range syncAll(t, project.ID, 2) {
		if ch.Type == TaskSyncChangeDeleted {
			delete(live, ch.TaskID)
		} else {
			live[ch.TaskID] = true
		}
	}
	require.Equal(t, map[int64]bool{task1.ID: true}, live)
}

func TestTaskSync_MoveToAnotherProject(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	projectA := createTaskSyncTestProject(t, "sync source")
	projectB := createTaskSyncTestProject(t, "sync target")

	task := createTaskCommitted(t, projectA.ID, "moving")

	s := db.NewSession()
	require.NoError(t, (&Task{ID: task.ID, ProjectID: projectB.ID}).Update(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	changesA := syncAll(t, projectA.ID, 10)
	require.Len(t, changesA, 2)
	require.Equal(t, TaskSyncChangeCreated, changesA[0].Type)
	require.Equal(t, TaskSyncChangeDeleted, changesA[1].Type)
	require.Equal(t, task.ID, changesA[1].TaskID)
	require.Nil(t, changesA[1].Task)
	requireContiguousSeqs(t, changesA)

	changesB := syncAll(t, projectB.ID, 10)
	require.Len(t, changesB, 1)
	require.Equal(t, TaskSyncChangeCreated, changesB[0].Type)
	require.Equal(t, task.ID, changesB[0].TaskID)
	require.NotNil(t, changesB[0].Task)
	require.Equal(t, projectB.ID, changesB[0].Task.ProjectID)
	requireContiguousSeqs(t, changesB)
}

func TestTaskSync_DeleteRestoreSequence(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync restore")
	task := createTaskCommitted(t, project.ID, "doomed")

	s := db.NewSession()
	require.NoError(t, (&Task{ID: task.ID}).Delete(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	s = db.NewSession()
	require.NoError(t, (&Task{ID: task.ID, ProjectID: project.ID}).Restore(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	changes := syncAll(t, project.ID, 10)
	require.Len(t, changes, 3)
	require.Equal(t, TaskSyncChangeCreated, changes[0].Type)
	require.Equal(t, TaskSyncChangeDeleted, changes[1].Type)
	require.Equal(t, TaskSyncChangeCreated, changes[2].Type)
	requireContiguousSeqs(t, changes)
}

func TestTaskSync_CursorFromOtherProjectRejected(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	projectA := createTaskSyncTestProject(t, "sync a")
	projectB := createTaskSyncTestProject(t, "sync b")
	createTaskCommitted(t, projectA.ID, "in a")

	cursorA := getSyncPage(t, projectA.ID, "", 10).NextCursor

	s := db.NewReadSession()
	defer s.Close()
	_, err := GetTaskSyncChanges(s, &user.User{ID: 1}, projectB.ID, cursorA, 10)
	require.Error(t, err)
	require.True(t, IsErrTaskSyncCursorInvalid(err))
}

func TestTaskSync_TamperedCursorRejected(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync tamper")
	cursor := getSyncPage(t, project.ID, "", 10).NextCursor

	tampered := cursor[:len(cursor)-2]
	if strings.HasSuffix(tampered, "A") {
		tampered += "B"
	} else {
		tampered += "A"
	}

	s := db.NewReadSession()
	defer s.Close()
	for _, bad := range []string{tampered, "not-a-cursor", cursor + "extra", ".", ""} {
		if bad == "" {
			continue // empty means "head cursor", tested elsewhere
		}
		_, err := GetTaskSyncChanges(s, &user.User{ID: 1}, project.ID, bad, 10)
		require.Error(t, err, "cursor %q", bad)
		require.True(t, IsErrTaskSyncCursorInvalid(err), "cursor %q: %v", bad, err)
	}
}

func TestTaskSync_PermissionRevocationInvalidatesCursor(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync revoke")
	createTaskCommitted(t, project.ID, "before revoke")
	cursor := getSyncPage(t, project.ID, "", 10).NextCursor

	// Share the project with user 2, then revoke it again.
	s := db.NewSession()
	require.NoError(t, (&ProjectUser{ProjectID: project.ID, Username: "user2", Permission: PermissionRead}).Create(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	s = db.NewSession()
	require.NoError(t, (&ProjectUser{ProjectID: project.ID, Username: "user2"}).Delete(s, &user.User{ID: 1}))
	require.NoError(t, s.Commit())
	s.Close()

	// The cursor issued before the revocation no longer validates, even for
	// the owner who kept their access.
	s = db.NewReadSession()
	defer s.Close()
	_, err := GetTaskSyncChanges(s, &user.User{ID: 1}, project.ID, cursor, 10)
	require.Error(t, err)
	require.True(t, IsErrTaskSyncCursorInvalidated(err), "got %v", err)

	// A fresh head cursor works again.
	page := getSyncPage(t, project.ID, "", 10)
	require.Empty(t, page.Changes)
}

func TestTaskSync_ExpiredCursorRequiresFullRebuild(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync expiry")
	createTaskCommitted(t, project.ID, "old")
	cursor := getSyncPage(t, project.ID, "", 10).NextCursor // seq 1
	createTaskCommitted(t, project.ID, "newer")

	// Prune everything, then the cursor behind the pruned entries is expired.
	pruneTaskSyncEvents(time.Now().Add(TaskSyncLogRetention))

	s := db.NewReadSession()
	defer s.Close()
	_, err := GetTaskSyncChanges(s, &user.User{ID: 1}, project.ID, cursor, 10)
	require.Error(t, err)
	require.True(t, IsErrTaskSyncCursorExpired(err), "got %v", err)

	// A cursor at the head is not expired.
	page := getSyncPage(t, project.ID, "", 10)
	require.Empty(t, page.Changes)
}

func TestTaskSync_ForbiddenWithoutAccess(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	// Project 2 is owned by user 3; user 1 has no access.
	s := db.NewReadSession()
	defer s.Close()
	_, err := GetTaskSyncChanges(s, &user.User{ID: 1}, 2, "", 10)
	require.Error(t, err)
	require.True(t, IsErrGenericForbidden(err), "got %v", err)
}

func TestTaskSync_ConcurrentWrites(t *testing.T) {
	truncateTaskSyncTables(t)
	db.LoadAndAssertFixtures(t)

	project := createTaskSyncTestProject(t, "sync concurrent")

	const workers = 6
	const tasksPerWorker = 4

	// The in-memory shared-cache sqlite of the test suite cannot serialize
	// concurrent writers (SQLITE_LOCKED without busy_timeout), so locked
	// transactions are retried; anything else is a real failure.
	createWithRetry := func(title string) error {
		for range 50 {
			s := db.NewSession()
			err := (&Task{Title: title, ProjectID: project.ID}).Create(s, &user.User{ID: 1})
			if err == nil {
				err = s.Commit()
			}
			s.Close()
			if err == nil {
				return nil
			}
			if strings.Contains(err.Error(), "locked") {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			return err
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range tasksPerWorker {
				if err := createWithRetry("concurrent"); err != nil {
					errs[w] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	// The log holds exactly one created entry per committed task, with a
	// contiguous commit-ordered sequence and no duplicates.
	changes := syncAll(t, project.ID, 7)
	require.Len(t, changes, workers*tasksPerWorker)
	requireContiguousSeqs(t, changes)

	seen := map[int64]bool{}
	for _, ch := range changes {
		require.Equal(t, TaskSyncChangeCreated, ch.Type)
		require.False(t, seen[ch.TaskID], "task %d logged twice", ch.TaskID)
		seen[ch.TaskID] = true
	}

	// The synced set equals the live task set of the project.
	s := db.NewReadSession()
	defer s.Close()
	live := []int64{}
	require.NoError(t, s.Table(&Task{}).Where("project_id = ?", project.ID).Cols("id").Find(&live))
	require.Len(t, live, workers*tasksPerWorker)
	for _, id := range live {
		require.True(t, seen[id], "task %d missing from sync log", id)
	}
}

func TestTaskSyncCursor_Roundtrip(t *testing.T) {
	db.LoadAndAssertFixtures(t)

	c := taskSyncCursor{ProjectID: 42, Seq: 1337, Epoch: 3}
	decoded, err := decodeTaskSyncCursor(encodeTaskSyncCursor(c))
	require.NoError(t, err)
	assert.Equal(t, c, decoded)
}
