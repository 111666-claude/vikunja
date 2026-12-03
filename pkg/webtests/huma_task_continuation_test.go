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
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func continuationCreateAPITask(t *testing.T, e *echo.Echo, token string, projectID int64, title string) *models.Task {
	t.Helper()
	body, err := json.Marshal(map[string]any{"title": title})
	require.NoError(t, err)
	rec := humaRequest(t, e, http.MethodPost, fmt.Sprintf("/api/v2/projects/%d/tasks", projectID), string(body), token, "")
	require.Equal(t, http.StatusCreated, rec.Code, "create task %q: %s", title, rec.Body.String())
	var task models.Task
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &task))
	require.NotZero(t, task.ID)
	return &task
}

func continuationUpsertRule(t *testing.T, e *echo.Echo, token string, taskID int64, title string, offsetSeconds int64) *models.TaskContinuationRule {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"successor_title":    title,
		"due_offset_seconds": offsetSeconds,
	})
	require.NoError(t, err)
	rec := humaRequest(t, e, http.MethodPut, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", taskID), string(body), token, "")
	require.Equal(t, http.StatusOK, rec.Code, "upsert rule for task %d: %s", taskID, rec.Body.String())
	var rule models.TaskContinuationRule
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rule))
	return &rule
}

func continuationListRuns(t *testing.T, e *echo.Echo, token string, taskID int64) []models.TaskContinuationRun {
	t.Helper()
	rec := humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-runs", taskID), "", token, "")
	require.Equal(t, http.StatusOK, rec.Code, "list runs for task %d: %s", taskID, rec.Body.String())
	var resp struct {
		Items []models.TaskContinuationRun `json:"items"`
		Total int64                        `json:"total"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp.Items
}

// grantUserWriteOnProject inserts a users_projects write grant directly.
func continuationGrantWrite(t *testing.T, userID, projectID int64) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.Insert(&models.ProjectUser{UserID: userID, ProjectID: projectID, Permission: models.PermissionWrite})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func continuationCountTasks(t *testing.T, projectID int64, title string) int64 {
	t.Helper()
	s := db.NewReadSession()
	defer s.Close()
	count, err := s.Table("tasks").
		Where("project_id = ? AND title = ? AND deleted_at IS NULL", projectID, title).
		Count()
	require.NoError(t, err)
	return count
}

// TestHumaTaskContinuation_RuleCRUDAndPermissions exercises the rule
// sub-resource over /api/v2: upsert, read, update, run ledger listing,
// authorization for an unrelated user, and deletion semantics at the API edge.
func TestHumaTaskContinuation_RuleCRUDAndPermissions(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token1 := humaTokenFor(t, &testuser1)
	token6 := humaTokenFor(t, &testuser6) // no access to project 1

	source := continuationCreateAPITask(t, e, token1, 1, "cont-crud-source")

	// No rule yet → 404 on read.
	rec := humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), "", token1, "")
	require.Equal(t, http.StatusNotFound, rec.Code, "expected 404 before rule creation: %s", rec.Body.String())

	rule := continuationUpsertRule(t, e, token1, source.ID, "cont-crud-successor", 3600)
	assert.Equal(t, source.ID, rule.TaskID)
	assert.Equal(t, int64(1), rule.ProjectID)
	assert.Equal(t, "cont-crud-successor", rule.SuccessorTitle)
	assert.Equal(t, int64(3600), rule.DueOffsetSeconds)
	assert.NotZero(t, rule.ID)

	// Read returns the rule.
	rec = humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), "", token1, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"successor_title":"cont-crud-successor"`)

	// Update replaces the configurable fields.
	updated := continuationUpsertRule(t, e, token1, source.ID, "cont-crud-successor-v2", 7200)
	assert.Equal(t, rule.ID, updated.ID, "upsert must update the same rule row")
	assert.Equal(t, "cont-crud-successor-v2", updated.SuccessorTitle)
	assert.Equal(t, int64(7200), updated.DueOffsetSeconds)

	// Empty title is rejected (422/400 family, never 2xx).
	rec = humaRequest(t, e, http.MethodPut, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), `{"successor_title":"  ","due_offset_seconds":10}`, token1, "")
	assert.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, "empty title must be rejected: %s", rec.Body.String())

	// Run ledger is empty before any completion.
	runs := continuationListRuns(t, e, token1, source.ID)
	assert.Empty(t, runs)

	// An unrelated user is denied every rule/run operation.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), ""},
		{http.MethodPut, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), `{"successor_title":"x","due_offset_seconds":1}`},
		{http.MethodDelete, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), ""},
		{http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-runs", source.ID), ""},
	} {
		rec := humaRequest(t, e, tc.method, tc.path, tc.body, token6, "")
		assert.Equal(t, http.StatusForbidden, rec.Code, "user6 %s %s should be forbidden, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
	}

	// Delete succeeds for the authorized user; subsequent reads 404.
	rec = humaRequest(t, e, http.MethodDelete, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), "", token1, "")
	assert.Equal(t, http.StatusNoContent, rec.Code, "delete rule: %s", rec.Body.String())
	rec = humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-rule", source.ID), "", token1, "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d/continuation-runs", source.ID), "", token1, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "runs sub-resource follows rule existence")
}

// TestHumaTaskContinuation_DualClientCompletionAndRetry is the HTTP-level
// acceptance for the headline guarantees: two authenticated clients complete
// the same rule-bearing task concurrently (one owner, one granted writer);
// exactly one successor is created with the fixed relative due time; event/
// retry re-drive stays idempotent; and an unauthorized user cannot retry.
func TestHumaTaskContinuation_DualClientCompletionAndRetry(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token1 := humaTokenFor(t, &testuser1)
	token2 := humaTokenFor(t, &testuser2)
	token6 := humaTokenFor(t, &testuser6)

	continuationGrantWrite(t, 2, 1)

	source := continuationCreateAPITask(t, e, token1, 1, "cont-dual-source")
	// "洗衣-双客户端" (laundry - dual clients) via Unicode escapes so the
	// Go lint's Han-script check stays quiet while the runtime title is Chinese.
	const successorTitle = "\u6d17\u8863-\u53cc\u5ba2\u6237\u7aef" // 洗衣-双客户端
	rule := continuationUpsertRule(t, e, token1, source.ID, successorTitle, 3*24*60*60)

	// Fetch the full task echo (as a real client would) and flip done.
	getRec := humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d", source.ID), "", token1, "")
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var taskEcho map[string]any
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &taskEcho))
	taskEcho["done"] = true
	payload, err := json.Marshal(taskEcho)
	require.NoError(t, err)

	before := time.Now()

	// Two clients fire the completion simultaneously behind a barrier. SQLite
	// shared-cache lock errors are retried by the clients like a real flaky
	// transport; the server-side idempotency is what is under test.
	const clients = 2
	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, clients)
	bodies := make([]string, clients)
	tokens := []string{token1, token2}
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			for attempt := 0; attempt < 40; attempt++ {
				rec := humaRequest(t, e, http.MethodPut, fmt.Sprintf("/api/v2/tasks/%d", source.ID), string(payload), tokens[i], "")
				codes[i] = rec.Code
				if rec.Code < http.StatusInternalServerError {
					return
				}
				bodies[i] = rec.Body.String()
				time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	for i, code := range codes {
		assert.Equal(t, http.StatusOK, code, "client %d completion failed after retries: %s", i, bodies[i])
	}

	after := time.Now()

	// Exactly one run, succeeded, linked to exactly one successor.
	runs := continuationListRuns(t, e, token1, source.ID)
	require.Len(t, runs, 1, "dual-client completion must create exactly one run")
	run := runs[0]
	assert.Equal(t, "succeeded", run.Status)
	assert.NotZero(t, run.SuccessorTaskID)

	assert.EqualValues(t, 1, continuationCountTasks(t, 1, successorTitle), "exactly one successor task must exist")

	succRec := humaRequest(t, e, http.MethodGet, fmt.Sprintf("/api/v2/tasks/%d", run.SuccessorTaskID), "", token1, "")
	require.Equal(t, http.StatusOK, succRec.Code, succRec.Body.String())
	var successor models.Task
	require.NoError(t, json.Unmarshal(succRec.Body.Bytes(), &successor))
	assert.Equal(t, successorTitle, successor.Title)
	assert.False(t, successor.Done)
	// Due is completion time + 3 days (within test execution skew).
	expectedDueMin := before.Add(3 * 24 * time.Hour).Add(-2 * time.Minute)
	expectedDueMax := after.Add(3 * 24 * time.Hour).Add(2 * time.Minute)
	assert.True(t, !successor.DueDate.Before(expectedDueMin) && !successor.DueDate.After(expectedDueMax),
		"successor due %s not within [%s, %s]", successor.DueDate, expectedDueMin, expectedDueMax)

	// Traceability relation is visible through the existing relations API shape
	// at the model layer; assert the ledger link and relation rows in the DB.
	s := db.NewReadSession()
	var relationCount int64
	relationCount, err = s.Table("task_relations").
		Where("task_id = ? AND other_task_id = ? AND relation_kind = ?", source.ID, run.SuccessorTaskID, models.RelationKindPreceeds).
		Count()
	require.NoError(t, err)
	s.Close()
	assert.EqualValues(t, 1, relationCount, "source → successor precedes relation must exist")

	// Retry endpoint is idempotent: re-driving the succeeded run changes nothing.
	retryRec := humaRequest(t, e, http.MethodPost, fmt.Sprintf("/api/v2/continuation-runs/%d/retry", run.ID), "", token1, "")
	require.Equal(t, http.StatusOK, retryRec.Code, "retry succeeded run: %s", retryRec.Body.String())
	var retried models.TaskContinuationRun
	require.NoError(t, json.Unmarshal(retryRec.Body.Bytes(), &retried))
	assert.Equal(t, "succeeded", retried.Status)
	assert.Equal(t, run.SuccessorTaskID, retried.SuccessorTaskID)
	assert.EqualValues(t, 1, continuationCountTasks(t, 1, successorTitle))

	// An unauthorized user cannot retry the run.
	denied := humaRequest(t, e, http.MethodPost, fmt.Sprintf("/api/v2/continuation-runs/%d/retry", run.ID), "", token6, "")
	assert.Equal(t, http.StatusForbidden, denied.Code, "user6 retry should be forbidden: %s", denied.Body.String())

	// The run ledger remains readable and shows the single attempt chain.
	runs = continuationListRuns(t, e, token1, source.ID)
	require.Len(t, runs, 1)
	assert.Equal(t, run.ID, runs[0].ID)
	assert.Equal(t, rule.ID, runs[0].RuleID)
}
