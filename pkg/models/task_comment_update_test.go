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
	"strings"
	"sync"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func taskCommentUpdateCount(t *testing.T, comment string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Where("comment = ?", comment).Count(&TaskComment{})
	require.NoError(t, err)
	return count
}

func TestTaskCommentUpdate_Execute(t *testing.T) {
	u := &user.User{ID: 1}

	t.Run("valid completion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		done := true
		op := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "reviewed, looks good",
			Update:         TaskCommentUpdateFields{Done: &done},
			IdempotencyKey: "valid-completion",
		}
		result, err := op.Execute(u)
		require.NoError(t, err)
		require.NotNil(t, result.Comment)
		assert.NotZero(t, result.Comment.ID)
		assert.False(t, result.Replayed)
		require.NotNil(t, result.Task)
		assert.True(t, result.Task.Done)
		assert.False(t, result.Task.DoneAt.IsZero(), "done_at must be set when marking done")

		db.AssertExists(t, "task_comments", map[string]interface{}{
			"id":        result.Comment.ID,
			"task_id":   1,
			"comment":   "reviewed, looks good",
			"author_id": 1,
		}, false)
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 1, "done": true}, false)
		db.AssertExists(t, "task_comment_update_receipts", map[string]interface{}{
			"user_id":         1,
			"idempotency_key": "valid-completion",
			"task_id":         1,
			"comment_id":      result.Comment.ID,
		}, false)
	})

	t.Run("valid label replace", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		labelIDs := []int64{1, 2}
		op := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "relabeled",
			Update:         TaskCommentUpdateFields{LabelIDs: &labelIDs},
			IdempotencyKey: "valid-labels",
		}
		result, err := op.Execute(u)
		require.NoError(t, err)
		require.NotNil(t, result.Task)
		gotLabels := make([]int64, 0, len(result.Task.Labels))
		for _, l := range result.Task.Labels {
			gotLabels = append(gotLabels, l.ID)
		}
		assert.ElementsMatch(t, []int64{1, 2}, gotLabels)

		db.AssertExists(t, "label_tasks", map[string]interface{}{"task_id": 1, "label_id": 1}, false)
		db.AssertExists(t, "label_tasks", map[string]interface{}{"task_id": 1, "label_id": 2}, false)
		// task 1 starts with label 4 attached; the replace must remove it
		db.AssertMissing(t, "label_tasks", map[string]interface{}{"task_id": 1, "label_id": 4})
	})

	t.Run("replay returns the stored receipt", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		done := true
		newOp := func() *TaskCommentUpdate {
			return &TaskCommentUpdate{
				TaskID:         1,
				Comment:        "run once only",
				Update:         TaskCommentUpdateFields{Done: &done},
				IdempotencyKey: "replay-me",
			}
		}
		first, err := newOp().Execute(u)
		require.NoError(t, err)
		require.False(t, first.Replayed)

		second, err := newOp().Execute(u)
		require.NoError(t, err)
		assert.True(t, second.Replayed)
		assert.Equal(t, first.Comment.ID, second.Comment.ID)
		assert.True(t, second.Task.Done)

		assert.Equal(t, int64(1), taskCommentUpdateCount(t, "run once only"),
			"a replay must not create a second comment")
	})

	t.Run("same key with a different body conflicts", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		op := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "first body",
			IdempotencyKey: "conflicting-key",
		}
		_, err := op.Execute(u)
		require.NoError(t, err)

		other := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "different body",
			IdempotencyKey: "conflicting-key",
		}
		_, err = other.Execute(u)
		require.ErrorIs(t, err, ErrTaskCommentUpdateKeyConflict{IdempotencyKey: "conflicting-key"})
		assert.Equal(t, int64(1), taskCommentUpdateCount(t, "first body"))
		assert.Equal(t, int64(0), taskCommentUpdateCount(t, "different body"))
	})

	t.Run("same key is scoped per user", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		// user 13 owns project 20, which holds task 34
		otherUser := &user.User{ID: 13}
		op := &TaskCommentUpdate{
			TaskID:         34,
			Comment:        "someone else's key",
			IdempotencyKey: "shared-key-value",
		}
		result, err := op.Execute(otherUser)
		require.NoError(t, err)
		assert.False(t, result.Replayed)

		// the same key value is free for another user
		own := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "my own key",
			IdempotencyKey: "shared-key-value",
		}
		ownResult, err := own.Execute(u)
		require.NoError(t, err)
		assert.False(t, ownResult.Replayed)
	})

	t.Run("inaccessible label rolls everything back", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		done := true
		// label 3 belongs to user 2 and is invisible to user 1
		labelIDs := []int64{3}
		op := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "must not survive",
			Update:         TaskCommentUpdateFields{Done: &done, LabelIDs: &labelIDs},
			IdempotencyKey: "bad-label",
		}
		_, err := op.Execute(u)
		require.ErrorIs(t, err, ErrUserHasNoAccessToLabel{LabelID: 3, UserID: 1})

		assert.Equal(t, int64(0), taskCommentUpdateCount(t, "must not survive"),
			"a failed update must not leave its comment behind")
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 1, "done": false}, false)
		db.AssertMissing(t, "task_comment_update_receipts", map[string]interface{}{
			"idempotency_key": "bad-label",
		})
	})

	t.Run("nonexistent label rolls everything back", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		labelIDs := []int64{9999}
		op := &TaskCommentUpdate{
			TaskID:         1,
			Comment:        "must not survive either",
			Update:         TaskCommentUpdateFields{LabelIDs: &labelIDs},
			IdempotencyKey: "missing-label",
		}
		_, err := op.Execute(u)
		require.ErrorIs(t, err, ErrLabelDoesNotExist{LabelID: 9999})

		assert.Equal(t, int64(0), taskCommentUpdateCount(t, "must not survive either"))
		db.AssertMissing(t, "task_comment_update_receipts", map[string]interface{}{
			"idempotency_key": "missing-label",
		})
	})

	t.Run("forbidden user writes nothing", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		done := true
		// task 34 lives in project 20, private to user 13
		op := &TaskCommentUpdate{
			TaskID:         34,
			Comment:        "should never land",
			Update:         TaskCommentUpdateFields{Done: &done},
			IdempotencyKey: "forbidden",
		}
		_, err := op.Execute(u)
		require.ErrorIs(t, err, ErrGenericForbidden{})

		assert.Equal(t, int64(0), taskCommentUpdateCount(t, "should never land"))
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 34, "done": false}, false)
		db.AssertMissing(t, "task_comment_update_receipts", map[string]interface{}{
			"idempotency_key": "forbidden",
		})
	})

	t.Run("missing idempotency key is rejected", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		op := &TaskCommentUpdate{TaskID: 1, Comment: "no key"}
		_, err := op.Execute(u)
		require.ErrorIs(t, err, ErrTaskCommentUpdateKeyRequired{})
		assert.Equal(t, int64(0), taskCommentUpdateCount(t, "no key"))
	})

	t.Run("empty comment is rejected", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		op := &TaskCommentUpdate{TaskID: 1, IdempotencyKey: "empty-comment"}
		err := func() error {
			_, err := op.Execute(u)
			return err
		}()
		require.Error(t, err)
		assert.ErrorAs(t, err, &ValidationHTTPError{})
	})

	t.Run("concurrent same-key retries create exactly one comment", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		done := true
		const workers = 8

		results := make([]*TaskCommentUpdateResult, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				// A client retries transient failures with the same key; the
				// idempotency guarantee is what makes that safe. The backoff
				// works around the shared-cache in-memory test engine, which
				// fails lock upgrades immediately instead of waiting.
				for attempt := 0; attempt < 100; attempt++ {
					op := &TaskCommentUpdate{
						TaskID:         1,
						Comment:        "concurrent comment",
						Update:         TaskCommentUpdateFields{Done: &done},
						IdempotencyKey: "concurrent-key",
					}
					res, err := op.Execute(u)
					if err != nil && (IsErrTaskCommentUpdateKeyInFlight(err) ||
						strings.Contains(err.Error(), "locked")) {
						time.Sleep(time.Duration(1+attempt%10) * time.Millisecond)
						continue
					}
					results[i], errs[i] = res, err
					return
				}
				errs[i] = fmt.Errorf("exhausted retries")
			}(i)
		}
		wg.Wait()

		fresh := 0
		var commentID int64
		for i := 0; i < workers; i++ {
			require.NoError(t, errs[i], "worker %d", i)
			require.NotNil(t, results[i], "worker %d", i)
			if !results[i].Replayed {
				fresh++
			}
			if commentID == 0 {
				commentID = results[i].Comment.ID
			}
			assert.Equal(t, commentID, results[i].Comment.ID,
				"every worker must observe the same comment")
			assert.True(t, results[i].Task.Done)
		}
		assert.Equal(t, 1, fresh, "exactly one worker may perform the writes")
		assert.Equal(t, int64(1), taskCommentUpdateCount(t, "concurrent comment"))
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 1, "done": true}, false)
	})
}
