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
	"strconv"
	"sync"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leaseResponse is the wire shape of a successful claim/renewal.
type leaseResponse struct {
	Token      string    `json:"token"`
	TaskID     int64     `json:"task_id"`
	LeasedByID int64     `json:"leased_by_id"`
	Leased     time.Time `json:"leased"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// grantWriteOnProject3 promotes both users 1 and 2 from their fixture
// read-only access to project 3 to write, so the two concurrent HTTP clients
// can each hold the lease. Mirrors the in-model helper in
// task_write_race_test.go.
func grantWriteOnProject3(t *testing.T) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.In("user_id", 1, 2).Where("project_id = ?", 3).
		Cols("permission").Update(&models.ProjectUser{Permission: models.PermissionWrite})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func leasePath(taskID int64, action ...string) string {
	p := "/api/v2/tasks/" + strconv.FormatInt(taskID, 10) + "/lease"
	if len(action) > 0 {
		p += "/" + action[0]
	}
	return p
}

// TestHumaTaskLease drives the full HTTP surface with the controllable clock
// and two concurrent clients, mirroring how distributed automation workers use
// the API. Task 32 lives in project 3, where users 1 and 2 start read-only.
func TestHumaTaskLease(t *testing.T) {
	const taskID int64 = 32

	t.Run("acquire, read without token, renew and release", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		token := humaTokenFor(t, &testuser1)

		// Acquire
		rec := humaRequest(t, e, http.MethodPost, leasePath(taskID),
			`{"duration_seconds": 60}`, token, "")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var claimed leaseResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &claimed))
		require.NotEmpty(t, claimed.Token)
		assert.Equal(t, taskID, claimed.TaskID)
		assert.Equal(t, testuser1.ID, claimed.LeasedByID)
		assert.WithinDuration(t, time.Now().Add(time.Minute), claimed.ExpiresAt, 2*time.Second)

		// Read must not include the token.
		rec = humaRequest(t, e, http.MethodGet, leasePath(taskID), "", token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var viewed leaseResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &viewed))
		assert.Empty(t, viewed.Token, "the token must never be returned by a read")
		assert.Equal(t, claimed.LeasedByID, viewed.LeasedByID)
		assert.Equal(t, claimed.ExpiresAt, viewed.ExpiresAt)

		// Renew with the token.
		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID, "renew"),
			`{"token":"`+claimed.Token+`","duration_seconds": 600}`, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var renewed leaseResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &renewed))
		assert.Equal(t, claimed.Token, renewed.Token)
		assert.True(t, renewed.ExpiresAt.After(claimed.ExpiresAt))

		// Release.
		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID, "release"),
			`{"token":"`+claimed.Token+`"}`, token, "")
		require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

		// The lease is gone: read returns 404 with the domain code.
		rec = humaRequest(t, e, http.MethodGet, leasePath(taskID), "", token, "")
		require.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":`+strconv.Itoa(models.ErrCodeTaskLeaseDoesNotExist))
	})

	t.Run("concurrent clients: exactly one wins, the other gets a 409 with expiry", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		user1Token := humaTokenFor(t, &testuser1)
		user2Token := humaTokenFor(t, &testuser2)

		type httpResult struct {
			status int
			body   string
		}
		// The shared in-memory SQLite test engine can answer a racing write with
		// a table-lock 500 that the WAL engine used in production never emits.
		// Retry only that transient status so the assertion still measures the
		// unique-key race, which is what actually guarantees cross-instance safety.
		claim := func(authToken string) httpResult {
			for attempt := 0; ; attempt++ {
				rec := humaRequest(t, e, http.MethodPost, leasePath(taskID),
					`{"duration_seconds": 120}`, authToken, "")
				if rec.Code != http.StatusInternalServerError || attempt >= 50 {
					return httpResult{status: rec.Code, body: rec.Body.String()}
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		start := make(chan struct{})
		results := make(chan httpResult, 2)
		var wg sync.WaitGroup
		for _, tok := range []string{user1Token, user2Token} {
			wg.Add(1)
			go func(authToken string) {
				defer wg.Done()
				<-start
				results <- claim(authToken)
			}(tok)
		}
		close(start)
		wg.Wait()
		close(results)

		var created, conflict int
		var conflictBody string
		for r := range results {
			switch r.status {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflict++
				conflictBody = r.body
			default:
				t.Fatalf("unexpected status %d body: %s", r.status, r.body)
			}
		}
		assert.Equal(t, 1, created, "exactly one client must acquire the lease")
		assert.Equal(t, 1, conflict, "exactly one client must receive a conflict")
		assert.Contains(t, conflictBody, `"code":`+strconv.Itoa(models.ErrCodeTaskLeaseHeld))
		// The identifiable conflict carries the holder and the retry deadline.
		assert.Contains(t, conflictBody, `"expires_at":`)
		assert.Contains(t, conflictBody, `"leased_by_id":`)
	})

	t.Run("wrong token is a 409 mismatch with the current expiry", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPost, leasePath(taskID), `{}`, token, "")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID, "renew"),
			`{"token":"definitely-not-the-token"}`, token, "")
		require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":`+strconv.Itoa(models.ErrCodeTaskLeaseTokenMismatch))
		assert.Contains(t, rec.Body.String(), `"expires_at":`)

		// A wrong-token release must not end the lease.
		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID, "release"),
			`{"token":"definitely-not-the-token"}`, token, "")
		require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodGet, leasePath(taskID), "", token, "")
		require.Equal(t, http.StatusOK, rec.Code, "the lease must still be active; body: %s", rec.Body.String())
	})

	t.Run("expired lease is reclaimable and cannot be renewed with the old token", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		token := humaTokenFor(t, &testuser1)

		current := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		restore := utils.SetNowFuncForTests(func() time.Time { return current })
		defer restore()

		rec := humaRequest(t, e, http.MethodPost, leasePath(taskID),
			`{"duration_seconds": 60}`, token, "")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var first leaseResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &first))

		// Advance the controllable clock past expiry.
		current = current.Add(2 * time.Minute)

		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID, "renew"),
			`{"token":"`+first.Token+`"}`, token, "")
		require.Equal(t, http.StatusNotFound, rec.Code, "renewing an expired lease must be 404; body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodGet, leasePath(taskID), "", token, "")
		require.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())

		// Another writer can now claim the task.
		user2Token := humaTokenFor(t, &testuser2)
		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID),
			`{"duration_seconds": 60}`, user2Token, "")
		require.Equal(t, http.StatusCreated, rec.Code, "the task must be reclaimable after expiry; body: %s", rec.Body.String())
		var second leaseResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &second))
		assert.NotEqual(t, first.Token, second.Token)
		assert.Equal(t, testuser2.ID, second.LeasedByID)
	})

	t.Run("read-only user can read the lease but not acquire", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)

		// User 1 stays read-only on project 3. Promote only user 2 so they can
		// seed a lease through the model; user 1's HTTP assertions then prove
		// read-vs-write permission separation.
		seedGrant := db.NewSession()
		_, err = seedGrant.Where("user_id = ? AND project_id = ?", 2, 3).
			Cols("permission").Update(&models.ProjectUser{Permission: models.PermissionWrite})
		require.NoError(t, err)
		require.NoError(t, seedGrant.Commit())
		_ = seedGrant.Close()

		// User 1 is read-only and must not be able to acquire.
		denied := db.NewSession()
		_, err = models.AcquireTaskLease(denied, taskID, time.Minute, &testuser1)
		require.Error(t, err, "a read-only user must not be able to acquire")
		_ = denied.Rollback()
		_ = denied.Close()

		seedSession := db.NewSession()
		defer seedSession.Close()
		view, err := models.AcquireTaskLease(seedSession, taskID, time.Minute, &testuser2)
		require.NoError(t, err)
		require.NotEmpty(t, view.Token)
		require.NoError(t, seedSession.Commit())

		// Read-only user 1 can read the lease metadata (read permission suffices).
		rec := humaRequest(t, e, http.MethodGet, leasePath(taskID), "", humaTokenFor(t, &testuser1), "")
		require.Equal(t, http.StatusOK, rec.Code, "read access must allow reading the lease; body: %s", rec.Body.String())

		// But claiming is a write operation: user 1 is read-only → 403.
		rec = humaRequest(t, e, http.MethodPost, leasePath(taskID), `{}`, humaTokenFor(t, &testuser1), "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("user without any access is forbidden on every lease route", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		// Task 1 belongs to project 1, which user 15 cannot access.
		const privateTask int64 = 1
		foreignToken := humaTokenFor(t, &testuser15)

		rec := humaRequest(t, e, http.MethodPost, leasePath(privateTask), `{}`, foreignToken, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodGet, leasePath(privateTask), "", foreignToken, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodPost, leasePath(privateTask, "renew"),
			`{"token":"x"}`, foreignToken, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

		rec = humaRequest(t, e, http.MethodPost, leasePath(privateTask, "release"),
			`{"token":"x"}`, foreignToken, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("a lease does not block an ordinary task update", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPost, leasePath(taskID), `{}`, token, "")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		// A normal PUT on the task still succeeds while the lease is held — the
		// lease is advisory coordination, not a write lock.
		rec = humaRequest(t, e, http.MethodPut, "/api/v2/tasks/"+strconv.FormatInt(taskID, 10),
			`{"title":"task #32","project_id":3}`, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "ordinary task update must be unaffected; body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"title":"task #32"`)
	})

	t.Run("schema-level duration validation rejects out-of-range values", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		grantWriteOnProject3(t)
		token := humaTokenFor(t, &testuser1)

		rec := humaRequest(t, e, http.MethodPost, leasePath(taskID),
			`{"duration_seconds": 5}`, token, "")
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "duration_seconds")
	})
}
