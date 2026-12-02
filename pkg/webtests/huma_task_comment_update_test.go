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

package webtests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type commentUpdateResponse struct {
	Comment struct {
		ID      int64  `json:"id"`
		Comment string `json:"comment"`
	} `json:"comment"`
	Task struct {
		ID   int64 `json:"id"`
		Done bool  `json:"done"`
	} `json:"task"`
	Replayed bool `json:"replayed"`
}

// commentUpdateRequest issues POST /api/v2/tasks/{task}/comment-update with
// the given idempotency key ("" omits the header).
func commentUpdateRequest(t *testing.T, e *echo.Echo, taskID, key, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/tasks/"+taskID+"/comment-update", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func parseCommentUpdateResponse(t *testing.T, rec *httptest.ResponseRecorder) *commentUpdateResponse {
	t.Helper()
	var resp commentUpdateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "body: %s", rec.Body.String())
	return &resp
}

func parseProblem(t *testing.T, rec *httptest.ResponseRecorder) *v2ProblemJSON {
	t.Helper()
	var p v2ProblemJSON
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p), "error body: %s", rec.Body.String())
	return &p
}

func countComments(t *testing.T, comment string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Where("comment = ?", comment).Count(&models.TaskComment{})
	require.NoError(t, err)
	return count
}

// TestTaskCommentUpdate_V2 covers the atomic comment-and-update action:
// one transaction creates the comment and applies the limited task update,
// and the idempotency key makes retries safe.
//
// Permission topology for testuser1 (see pkg/db/fixtures):
//   - task 1 (project 1): owned by user1 → write.
//   - task 34 (project 20): private to user13 → no access.
//
// Labels: #1, #2 own; #3 (user2's) is invisible to user1.
func TestTaskCommentUpdate_V2(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token := humaTokenFor(t, &testuser1)

	t.Run("Valid completion", func(t *testing.T) {
		rec := commentUpdateRequest(t, e, "1", "v2-valid", `{"comment":"evidence: reviewed","update":{"done":true}}`, token)
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		resp := parseCommentUpdateResponse(t, rec)
		assert.NotZero(t, resp.Comment.ID)
		assert.False(t, resp.Replayed)
		assert.True(t, resp.Task.Done)

		db.AssertExists(t, "task_comments", map[string]interface{}{
			"id": resp.Comment.ID, "task_id": 1, "comment": "evidence: reviewed", "author_id": 1,
		}, false)
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 1, "done": true}, false)
		db.AssertExists(t, "task_comment_update_receipts", map[string]interface{}{
			"user_id": 1, "idempotency_key": "v2-valid", "comment_id": resp.Comment.ID,
		}, false)
	})

	t.Run("Replay returns the stored receipt", func(t *testing.T) {
		body := `{"comment":"run once via api","update":{"done":true}}`
		first := commentUpdateRequest(t, e, "1", "v2-replay", body, token)
		require.Equal(t, http.StatusCreated, first.Code, "body: %s", first.Body.String())
		firstResp := parseCommentUpdateResponse(t, first)
		require.False(t, firstResp.Replayed)

		second := commentUpdateRequest(t, e, "1", "v2-replay", body, token)
		require.Equal(t, http.StatusCreated, second.Code, "body: %s", second.Body.String())
		secondResp := parseCommentUpdateResponse(t, second)
		assert.True(t, secondResp.Replayed)
		assert.Equal(t, firstResp.Comment.ID, secondResp.Comment.ID)
		assert.True(t, secondResp.Task.Done)

		assert.Equal(t, int64(1), countComments(t, "run once via api"),
			"a retry must not create a second comment")
	})

	t.Run("Same key with a different body conflicts", func(t *testing.T) {
		rec := commentUpdateRequest(t, e, "1", "v2-conflict", `{"comment":"first body"}`, token)
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		rec = commentUpdateRequest(t, e, "1", "v2-conflict", `{"comment":"other body"}`, token)
		assert.Equal(t, http.StatusConflict, rec.Code)
		p := parseProblem(t, rec)
		assert.Equal(t, models.ErrCodeTaskCommentUpdateKeyConflict, p.Code)
		assert.Equal(t, int64(0), countComments(t, "other body"))
	})

	t.Run("Inaccessible label rolls everything back", func(t *testing.T) {
		// task 3 (project 1) is writable by user1 and not done; label 3 belongs
		// to user 2 and is invisible to user1.
		rec := commentUpdateRequest(t, e, "3", "v2-bad-label",
			`{"comment":"must not survive","update":{"done":true,"label_ids":[3]}}`, token)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		p := parseProblem(t, rec)
		assert.Equal(t, models.ErrCodeUserHasNoAccessToLabel, p.Code)

		assert.Equal(t, int64(0), countComments(t, "must not survive"),
			"a failed update must not leave its comment behind")
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 3, "done": false}, false)
		db.AssertMissing(t, "task_comment_update_receipts", map[string]interface{}{
			"idempotency_key": "v2-bad-label",
		})
	})

	t.Run("Nonexistent label rolls everything back", func(t *testing.T) {
		rec := commentUpdateRequest(t, e, "4", "v2-missing-label",
			`{"comment":"must not survive either","update":{"done":true,"label_ids":[9999]}}`, token)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		p := parseProblem(t, rec)
		assert.Equal(t, models.ErrCodeLabelDoesNotExist, p.Code)
		assert.Equal(t, int64(0), countComments(t, "must not survive either"))
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 4, "done": false}, false)
	})

	t.Run("Forbidden task writes nothing", func(t *testing.T) {
		rec := commentUpdateRequest(t, e, "34", "v2-forbidden",
			`{"comment":"should never land","update":{"done":true}}`, token)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, int64(0), countComments(t, "should never land"))
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 34, "done": false}, false)
	})

	t.Run("Missing idempotency key is rejected", func(t *testing.T) {
		rec := commentUpdateRequest(t, e, "1", "", `{"comment":"no key"}`, token)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, int64(0), countComments(t, "no key"))
	})

	t.Run("Concurrent same-key retries create exactly one comment", func(t *testing.T) {
		const workers = 8
		body := `{"comment":"concurrent api comment","update":{"done":true}}`

		codes := make([]int, workers)
		bodies := make([][]byte, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				// A client retries transient failures (in-flight conflict,
				// locked test database) with the same key; the idempotency
				// guarantee is what makes that safe.
				for attempt := 0; attempt < 100; attempt++ {
					rec := commentUpdateRequest(t, e, "1", "v2-concurrent", body, token)
					if rec.Code == http.StatusConflict || rec.Code >= 500 {
						time.Sleep(time.Duration(1+attempt%10) * time.Millisecond)
						continue
					}
					codes[i] = rec.Code
					bodies[i] = rec.Body.Bytes()
					return
				}
			}(i)
		}
		wg.Wait()

		fresh := 0
		var commentID int64
		for i := 0; i < workers; i++ {
			require.Equal(t, http.StatusCreated, codes[i], "worker %d", i)
			var resp commentUpdateResponse
			require.NoError(t, json.Unmarshal(bodies[i], &resp), "worker %d", i)
			if !resp.Replayed {
				fresh++
			}
			if commentID == 0 {
				commentID = resp.Comment.ID
			}
			assert.Equal(t, commentID, resp.Comment.ID,
				"every worker must observe the same comment")
			assert.True(t, resp.Task.Done)
		}
		assert.Equal(t, 1, fresh, "exactly one worker may perform the writes")
		assert.Equal(t, int64(1), countComments(t, "concurrent api comment"))
		db.AssertExists(t, "tasks", map[string]interface{}{"id": 1, "done": true}, false)
	})
}
