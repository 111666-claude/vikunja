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
	"net/url"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type taskSyncPageResponse struct {
	Changes []struct {
		Seq    int64  `json:"seq"`
		TaskID int64  `json:"task_id"`
		Type   string `json:"type"`
		Task   *struct {
			ID    int64  `json:"id"`
			Title string `json:"title"`
		} `json:"task"`
	} `json:"changes"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

// TestHumaTaskSync drives the incremental sync cursor of
// GET /api/v2/projects/{id}/sync through create, rename and delete, checking
// the page sequence, cursor stability on retry and the permission/expiry
// failures. Project 1 is owned by testuser1; testuser13 has no access.
func TestHumaTaskSync(t *testing.T) {
	user1 := func(t *testing.T) string { return humaTokenFor(t, &testuser1) }
	stranger := func(t *testing.T) string { return humaTokenFor(t, &testuser13) }

	e, err := setupTestEnv()
	require.NoError(t, err)

	syncURL := func(projectID int64, cursor string) string {
		u := fmt.Sprintf("/api/v2/projects/%d/sync", projectID)
		if cursor != "" {
			u += "?cursor=" + url.QueryEscape(cursor)
		}
		return u
	}
	getPage := func(projectID int64, cursor string) (taskSyncPageResponse, string) {
		rec := humaRequest(t, e, http.MethodGet, syncURL(projectID, cursor), "", user1(t), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var page taskSyncPageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
		return page, rec.Body.String()
	}

	// A fresh client gets an empty page and a cursor at the current head.
	head, _ := getPage(1, "")
	require.Empty(t, head.Changes)
	require.False(t, head.HasMore)
	require.NotEmpty(t, head.NextCursor)

	// Create a task; the head cursor from before now serves exactly that create.
	rec := humaRequest(t, e, http.MethodPost, "/api/v2/projects/1/tasks", `{"title":"sync me"}`, user1(t), "")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	page, raw := getPage(1, head.NextCursor)
	require.Len(t, page.Changes, 1)
	require.Equal(t, "created", page.Changes[0].Type)
	require.Equal(t, created.ID, page.Changes[0].TaskID)
	require.NotNil(t, page.Changes[0].Task)
	require.Equal(t, "sync me", page.Changes[0].Task.Title)
	require.False(t, page.HasMore)

	// Retrying the same cursor returns the identical page.
	_, retryRaw := getPage(1, head.NextCursor)
	require.Equal(t, raw, retryRaw)

	// Rename, then delete: one updated and one deleted entry, in order.
	rec = humaRequest(t, e, http.MethodPut, fmt.Sprintf("/api/v2/tasks/%d", created.ID), `{"title":"renamed"}`, user1(t), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	updated, _ := getPage(1, page.NextCursor)
	require.Len(t, updated.Changes, 1)
	require.Equal(t, "updated", updated.Changes[0].Type)
	require.NotNil(t, updated.Changes[0].Task)
	require.Equal(t, "renamed", updated.Changes[0].Task.Title)

	rec = humaRequest(t, e, http.MethodDelete, fmt.Sprintf("/api/v2/tasks/%d", created.ID), "", user1(t), "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	deleted, _ := getPage(1, updated.NextCursor)
	require.Len(t, deleted.Changes, 1)
	require.Equal(t, "deleted", deleted.Changes[0].Type)
	require.Equal(t, created.ID, deleted.Changes[0].TaskID)
	require.Nil(t, deleted.Changes[0].Task)
	require.Greater(t, deleted.Changes[0].Seq, updated.Changes[0].Seq)

	t.Run("garbage cursor is a 400", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, syncURL(1, "garbage"), "", user1(t), "")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), fmt.Sprintf("%d", models.ErrCodeTaskSyncCursorInvalid))
	})

	t.Run("cursor from another project is a 400", func(t *testing.T) {
		// Project 3 is shared read-only with testuser1, so the permission
		// check passes and only the cursor binding rejects the request.
		rec := humaRequest(t, e, http.MethodGet, syncURL(3, head.NextCursor), "", user1(t), "")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), fmt.Sprintf("%d", models.ErrCodeTaskSyncCursorInvalid))
	})

	t.Run("no access is a 403", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, syncURL(1, ""), "", stranger(t), "")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("permission revocation invalidates the cursor", func(t *testing.T) {
		// Fresh head cursor, then share the project with user2 and revoke it
		// again — every cursor issued before the revocation is dead.
		page, _ := getPage(1, "")

		s := db.NewSession()
		require.NoError(t, (&models.ProjectUser{ProjectID: 1, Username: "user2", Permission: models.PermissionRead}).Create(s, &testuser1))
		require.NoError(t, s.Commit())
		s.Close()

		s = db.NewSession()
		require.NoError(t, (&models.ProjectUser{ProjectID: 1, Username: "user2"}).Delete(s, &testuser1))
		require.NoError(t, s.Commit())
		s.Close()

		rec := humaRequest(t, e, http.MethodGet, syncURL(1, page.NextCursor), "", user1(t), "")
		require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), fmt.Sprintf("%d", models.ErrCodeTaskSyncCursorInvalidated))

		// A fresh cursor works again.
		after, _ := getPage(1, "")
		require.Empty(t, after.Changes)
	})
}
