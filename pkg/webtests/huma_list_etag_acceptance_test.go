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
	"strconv"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listETagID(v int64) string { return strconv.FormatInt(v, 10) }

// These tests pin the list-ETag contract for GET /api/v2/projects,
// /api/v2/labels and /api/v2/users:
//
//   - every list response carries an ETag bound to the caller's visible result
//     set and to the pagination/filter parameters;
//   - a matching If-None-Match yields a body-less 304 (repeatable);
//   - pages and filters produce distinct validators and a stale validator is
//     rejected with a full 200;
//   - ETags are per-user namespaced: another user's ETag never yields a 304;
//   - project membership add/update/remove invalidates the affected user's
//     label-list validator and the fresh list reflects the visibility change.
//
// Helper names carry the listETagAcceptance prefix so they cannot collide
// with helpers in other test files of the same package.

// listETagAcceptanceConditional dispatches a GET with an optional
// If-None-Match header against the shared Echo stack.
func listETagAcceptanceConditional(t *testing.T, e *echo.Echo, path, token, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, strings.NewReader(""))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

// listETagAcceptanceFirstGet performs a plain authenticated GET and returns
// the recorder plus the parsed paginated envelope.
func listETagAcceptanceFirstGet(t *testing.T, e *echo.Echo, path, token string) (*httptest.ResponseRecorder, paginationEnvelope) {
	t.Helper()
	rec := humaRequest(t, e, http.MethodGet, path, "", token, "")
	require.Equal(t, http.StatusOK, rec.Code, "GET %s failed: %s", path, rec.Body.String())
	return rec, paginationEnvelopeFrom(t, rec.Body.Bytes())
}

// TestHumaListETag_AllEndpointsReturn304 covers the basic conditional
// contract on all three list endpoints, including repeated conditional
// requests and the ETag echoed on the 304 itself.
func TestHumaListETag_AllEndpointsReturn304(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token := humaTokenFor(t, &testuser1)

	endpoints := []string{
		"/api/v2/projects",
		"/api/v2/labels",
		"/api/v2/users?q=user1",
	}

	for _, path := range endpoints {
		t.Run(path, func(t *testing.T) {
			rec, _ := listETagAcceptanceFirstGet(t, e, path, token)
			etag := rec.Header().Get("ETag")
			require.NotEmpty(t, etag, "list response must carry an ETag")
			assert.True(t, strings.HasPrefix(etag, `"`) && strings.HasSuffix(etag, `"`),
				"ETag must be a quoted validator, got %q", etag)

			// First conditional revalidation matches -> 304, no body, and the
			// 304 carries the same validator.
			notModified := listETagAcceptanceConditional(t, e, path, token, etag)
			require.Equal(t, http.StatusNotModified, notModified.Code,
				"matching If-None-Match must yield 304; body: %s", notModified.Body.String())
			assert.Empty(t, notModified.Body.Bytes(), "a 304 must not carry a body")
			assert.Equal(t, etag, notModified.Header().Get("ETag"),
				"the 304 should repeat the current ETag")

			// Conditional requests are repeatable while the state is unchanged.
			again := listETagAcceptanceConditional(t, e, path, token, etag)
			assert.Equal(t, http.StatusNotModified, again.Code, "repeat conditional request must stay 304")
			assert.Empty(t, again.Body.Bytes())
		})
	}
}

// TestHumaListETag_PaginationAndFiltersParticipate proves that page and
// filter parameters are part of the validator: distinct queries mint distinct
// ETags, and presenting one query's ETag to another query refetches (200).
func TestHumaListETag_PaginationAndFiltersParticipate(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token := humaTokenFor(t, &testuser1)

	page1Path := "/api/v2/labels?per_page=2&page=1"
	page2Path := "/api/v2/labels?per_page=2&page=2"
	page3Path := "/api/v2/labels?per_page=3&page=1"
	emptyFilterPath := "/api/v2/labels?q=list-etag-no-such-label-zzz"

	rec1, env1 := listETagAcceptanceFirstGet(t, e, page1Path, token)
	require.Len(t, env1.Items, 2)
	etagPage1 := rec1.Header().Get("ETag")

	rec2, env2 := listETagAcceptanceFirstGet(t, e, page2Path, token)
	require.Len(t, env2.Items, 2)
	etagPage2 := rec2.Header().Get("ETag")
	assert.NotEqual(t, etagPage1, etagPage2, "different pages must have different ETags")

	// Same query is stable.
	rec1Again, _ := listETagAcceptanceFirstGet(t, e, page1Path, token)
	assert.Equal(t, etagPage1, rec1Again.Header().Get("ETag"),
		"identical repeated list requests must mint the same ETag")

	// Different page size on the same page is a different representation.
	rec3, env3 := listETagAcceptanceFirstGet(t, e, page3Path, token)
	require.Len(t, env3.Items, 3)
	assert.NotEqual(t, etagPage1, rec3.Header().Get("ETag"), "per_page must participate in the ETag")

	// The page-1 validator must not validate the page-2 request.
	crossPage := listETagAcceptanceConditional(t, e, page2Path, token, etagPage1)
	assert.Equal(t, http.StatusOK, crossPage.Code,
		"another page's ETag must not produce a 304; body: %s", crossPage.Body.String())

	// The matching page-2 validator still yields 304.
	page2304 := listETagAcceptanceConditional(t, e, page2Path, token, etagPage2)
	assert.Equal(t, http.StatusNotModified, page2304.Code)
	assert.Empty(t, page2304.Body.Bytes())

	// A filter changes the result set and the ETag.
	recEmpty, envEmpty := listETagAcceptanceFirstGet(t, e, emptyFilterPath, token)
	assert.EqualValues(t, 0, envEmpty.Total)
	etagEmpty := recEmpty.Header().Get("ETag")
	assert.NotEqual(t, etagPage1, etagEmpty, "a filter must participate in the ETag")

	empty304 := listETagAcceptanceConditional(t, e, emptyFilterPath, token, etagEmpty)
	assert.Equal(t, http.StatusNotModified, empty304.Code)

	filterWithPage1ETag := listETagAcceptanceConditional(t, e, emptyFilterPath, token, etagPage1)
	assert.Equal(t, http.StatusOK, filterWithPage1ETag.Code,
		"an ETag from an unfiltered page must not validate a filtered query")
}

// TestHumaListETag_TwoUsersAreNamespaced verifies the security property:
// ETags are bound to the requesting principal, so user B presenting user A's
// ETag must always get a fresh 200 with B's own list — never a 304 that
// would let A's validator stand in for B's visible state.
func TestHumaListETag_TwoUsersAreNamespaced(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token1 := humaTokenFor(t, &testuser1)
	token2 := humaTokenFor(t, &testuser2)

	t.Run("labels", func(t *testing.T) {
		rec1, env1 := listETagAcceptanceFirstGet(t, e, "/api/v2/labels?per_page=50", token1)
		rec2, env2 := listETagAcceptanceFirstGet(t, e, "/api/v2/labels?per_page=50", token2)
		etag1, etag2 := rec1.Header().Get("ETag"), rec2.Header().Get("ETag")
		require.NotEmpty(t, etag1)
		require.NotEmpty(t, etag2)
		assert.NotEqual(t, etag1, etag2, "different callers must get different list ETags")

		// Each user's own validator still revalidates to 304.
		assert.Equal(t, http.StatusNotModified,
			listETagAcceptanceConditional(t, e, "/api/v2/labels?per_page=50", token1, etag1).Code)
		assert.Equal(t, http.StatusNotModified,
			listETagAcceptanceConditional(t, e, "/api/v2/labels?per_page=50", token2, etag2).Code)

		// Cross-user ETag echoes must refetch, and the body must be the
		// requesting user's own list (byte-semantically equal to a fresh GET).
		crossAs2 := listETagAcceptanceConditional(t, e, "/api/v2/labels?per_page=50", token2, etag1)
		require.Equal(t, http.StatusOK, crossAs2.Code, "user2 must not get a 304 with user1's ETag")
		assert.JSONEq(t, rec2.Body.String(), crossAs2.Body.String(),
			"cross-user conditional response must be user2's own label list")

		crossAs1 := listETagAcceptanceConditional(t, e, "/api/v2/labels?per_page=50", token1, etag2)
		require.Equal(t, http.StatusOK, crossAs1.Code, "user1 must not get a 304 with user2's ETag")
		assert.JSONEq(t, rec1.Body.String(), crossAs1.Body.String(),
			"cross-user conditional response must be user1's own label list")

		// Sanity: the two seeded callers really do see different sets.
		idSet := func(env paginationEnvelope) map[int64]bool {
			ids := map[int64]bool{}
			for _, raw := range env.Items {
				var item struct {
					ID int64 `json:"id"`
				}
				_ = json.Unmarshal(raw, &item)
				ids[item.ID] = true
			}
			return ids
		}
		assert.NotEqual(t, idSet(env1), idSet(env2), "fixture users should have distinct visible label sets")
	})

	for _, path := range []string{"/api/v2/projects", "/api/v2/users?q=user1"} {
		t.Run(path, func(t *testing.T) {
			rec1, _ := listETagAcceptanceFirstGet(t, e, path, token1)
			rec2, _ := listETagAcceptanceFirstGet(t, e, path, token2)
			etag1, etag2 := rec1.Header().Get("ETag"), rec2.Header().Get("ETag")
			assert.NotEqual(t, etag1, etag2, "ETags must be per-caller even for identical result bodies")

			cross := listETagAcceptanceConditional(t, e, path, token2, etag1)
			assert.Equal(t, http.StatusOK, cross.Code,
				"another user's ETag must not yield 304 on %s", path)
			assert.JSONEq(t, rec2.Body.String(), cross.Body.String())

			assert.Equal(t, http.StatusNotModified,
				listETagAcceptanceConditional(t, e, path, token2, etag2).Code)
		})
	}
}

// TestHumaListETag_MembershipChangeInvalidatesLabels is the end-to-end
// acceptance scenario: a label attached to a task in a fresh project is
// invisible to user2 until user1 adds user2 as a project member; the cached
// label-list ETag must then be invalidated, the fresh list must contain the
// label, and subsequent conditional requests return 304. A permission update
// and a membership removal must also move the validator and update the list.
func TestHumaListETag_MembershipChangeInvalidatesLabels(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	token1 := humaTokenFor(t, &testuser1) // project owner / admin
	token2 := humaTokenFor(t, &testuser2) // the member whose visibility changes

	// --- Build the private project + label + task with an attached label. ---
	projRec := humaRequest(t, e, http.MethodPost, "/api/v2/projects",
		`{"title":"ETag Membership Acceptance Project"}`, token1, "")
	require.Equal(t, http.StatusCreated, projRec.Code, "create project: %s", projRec.Body.String())
	var project struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(projRec.Body.Bytes(), &project))
	require.NotZero(t, project.ID)

	labelRec := humaRequest(t, e, http.MethodPost, "/api/v2/labels",
		`{"title":"ETag Membership Acceptance Label","hex_color":"aabbcc"}`, token1, "")
	require.Equal(t, http.StatusCreated, labelRec.Code, "create label: %s", labelRec.Body.String())
	var label struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(labelRec.Body.Bytes(), &label))
	require.NotZero(t, label.ID)

	taskRec := humaRequest(t, e, http.MethodPost, "/api/v2/projects/"+listETagID(project.ID)+"/tasks",
		`{"title":"ETag Membership Acceptance Task"}`, token1, "")
	require.Equal(t, http.StatusCreated, taskRec.Code, "create task: %s", taskRec.Body.String())
	var task struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(taskRec.Body.Bytes(), &task))
	require.NotZero(t, task.ID)

	attachRec := humaRequest(t, e, http.MethodPost,
		"/api/v2/tasks/"+listETagID(task.ID)+"/labels",
		`{"label_id":`+listETagID(label.ID)+`}`, token1, "")
	require.Equal(t, http.StatusCreated, attachRec.Code, "attach label to task: %s", attachRec.Body.String())

	labelsPath := "/api/v2/labels?per_page=50"
	labelVisible := func(rec *httptest.ResponseRecorder, labelID int64) bool {
		var env paginationEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		for _, raw := range env.Items {
			var item struct {
				ID int64 `json:"id"`
			}
			if json.Unmarshal(raw, &item) == nil && item.ID == labelID {
				return true
			}
		}
		return false
	}

	// --- Before the share, user2's list is stable and excludes the label. ---
	before, _ := listETagAcceptanceFirstGet(t, e, labelsPath, token2)
	etagBefore := before.Header().Get("ETag")
	require.NotEmpty(t, etagBefore)
	assert.False(t, labelVisible(before, label.ID),
		"user2 must not see a label attached to a task in a project they cannot access; body: %s", before.Body.String())

	stable := listETagAcceptanceConditional(t, e, labelsPath, token2, etagBefore)
	require.Equal(t, http.StatusNotModified, stable.Code, "unchanged list must revalidate to 304")

	// --- Add user2 as a read member of the project. ---
	shareRec := humaRequest(t, e, http.MethodPost,
		"/api/v2/projects/"+listETagID(project.ID)+"/users",
		`{"username":"user2","permission":0}`, token1, "")
	require.Equal(t, http.StatusCreated, shareRec.Code, "share project with user2: %s", shareRec.Body.String())

	// The old validator must be rejected: 200 with the now-visible label.
	afterAdd := listETagAcceptanceConditional(t, e, labelsPath, token2, etagBefore)
	require.Equal(t, http.StatusOK, afterAdd.Code,
		"membership addition must invalidate the cached label ETag; body: %s", afterAdd.Body.String())
	assert.True(t, labelVisible(afterAdd, label.ID),
		"after being granted project access user2 must see the label via the task; body: %s", afterAdd.Body.String())
	etagAfterAdd := afterAdd.Header().Get("ETag")
	require.NotEmpty(t, etagAfterAdd)
	assert.NotEqual(t, etagBefore, etagAfterAdd, "membership change must mint a new ETag")

	// The new validator is immediately usable and repeatable.
	assert.Equal(t, http.StatusNotModified,
		listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterAdd).Code)
	assert.Equal(t, http.StatusNotModified,
		listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterAdd).Code)

	// --- Update the membership permission (read -> write): the validator must
	// move even though the label-list body itself carries no permission. ---
	updateRec := humaRequest(t, e, http.MethodPut,
		"/api/v2/projects/"+listETagID(project.ID)+"/users/user2",
		`{"permission":1}`, token1, "")
	require.Equal(t, http.StatusOK, updateRec.Code, "update share permission: %s", updateRec.Body.String())
	afterUpdate := listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterAdd)
	require.Equal(t, http.StatusOK, afterUpdate.Code,
		"membership permission update must invalidate the label-list ETag; body: %s", afterUpdate.Body.String())
	assert.True(t, labelVisible(afterUpdate, label.ID))
	etagAfterUpdate := afterUpdate.Header().Get("ETag")
	assert.NotEqual(t, etagAfterAdd, etagAfterUpdate, "permission change must change the ETag")
	assert.Equal(t, http.StatusNotModified,
		listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterUpdate).Code)

	// --- Remove the membership: the label disappears and the old validator
	// is rejected again. ---
	removeRec := humaRequest(t, e, http.MethodDelete,
		"/api/v2/projects/"+listETagID(project.ID)+"/users/user2", "", token1, "")
	require.Equal(t, http.StatusNoContent, removeRec.Code, "remove share: %s", removeRec.Body.String())
	afterRemove := listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterUpdate)
	require.Equal(t, http.StatusOK, afterRemove.Code,
		"membership removal must invalidate the label-list ETag; body: %s", afterRemove.Body.String())
	assert.False(t, labelVisible(afterRemove, label.ID),
		"after access is revoked user2 must no longer see the label; body: %s", afterRemove.Body.String())
	etagAfterRemove := afterRemove.Header().Get("ETag")
	assert.NotEqual(t, etagAfterUpdate, etagAfterRemove)
	assert.Equal(t, http.StatusNotModified,
		listETagAcceptanceConditional(t, e, labelsPath, token2, etagAfterRemove).Code)
}
