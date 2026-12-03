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
	"net/http"
	"strconv"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHumaTaskUpdate_BucketID drives bucket moves through the regular task
// update endpoint (PUT /api/v2/tasks/{task}) and asserts the same manual-view
// membership behavior as the dedicated bucket move endpoint.
//
// Fixtures (project 1, view 4): bucket 1 default, bucket 2 limit 3 (full),
// bucket 3 done. Task 1 starts in bucket 1.
func TestHumaTaskUpdate_BucketID(t *testing.T) {

	t.Run("moves the task into another bucket of the same view", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		// A fresh, empty and unlimited bucket on view 4 so the limit can't interfere.
		s := db.NewSession()
		bucket := &models.Bucket{Title: "http target", ProjectViewID: 4, ProjectID: 1, CreatedByID: 1}
		_, err = s.Insert(bucket)
		require.NoError(t, err)
		require.NoError(t, s.Commit())
		require.NoError(t, s.Close())

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"bucket_id":`+strconv.FormatInt(bucket.ID, 10)+`}`, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"bucket_id":`+strconv.FormatInt(bucket.ID, 10))

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id":         1,
			"project_view_id": 4,
			"bucket_id":       bucket.ID,
		}, false)

		session := db.NewSession()
		defer session.Close()
		mappings := []*models.TaskBucket{}
		require.NoError(t, session.Where("task_id = ? AND project_view_id = ?", 1, 4).Find(&mappings))
		require.Len(t, mappings, 1)
	})

	t.Run("full bucket is rejected with 412 and the mapping stays", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"bucket_id":2}`, token, "")
		require.Equal(t, http.StatusPreconditionFailed, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":`+strconv.FormatInt(models.ErrCodeBucketLimitExceeded, 10))

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertMissing(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "bucket_id": 2,
		})
	})

	t.Run("bucket of another project is rejected with 403 and the mapping stays", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		// Bucket 4 belongs to view 8 of project 2; task 1 has no mapping there.
		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"bucket_id":4}`, token, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
		db.AssertMissing(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "bucket_id": 4,
		})
	})

	t.Run("moving into the done bucket marks the task done", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"bucket_id":3}`, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"done":true`)
		assert.Contains(t, rec.Body.String(), `"bucket_id":3`)

		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 1, "done": true,
		}, false)
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "bucket_id": 3,
		}, false)
	})

	t.Run("no write access is forbidden", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser15)

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"bucket_id":3}`, token, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
	})

	t.Run("an update without bucket_id leaves the mapping untouched", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/1",
			`{"title":"renamed over http"}`, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		db.AssertExists(t, "tasks", map[string]interface{}{
			"id": 1, "title": "renamed over http",
		}, false)
		db.AssertExists(t, "task_buckets", map[string]interface{}{
			"task_id": 1, "project_view_id": 4, "bucket_id": 1,
		}, false)
	})
}
