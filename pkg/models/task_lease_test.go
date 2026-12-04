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
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"
	"code.vikunja.io/api/pkg/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixture topology used here:
//   - task 1 lives in project 1, owned by user 1.
//   - task 32 lives in project 3, which user 1 has read-only access to
//     (users_projects id 1, permission 0). User 2 has the same read access.
//   - user 15 can neither read project 1 nor project 3.
func newLeaseTestUser(id int64) *user.User {
	return &user.User{ID: id, Username: "lease-tester", Issuer: "local"}
}

func TestTaskLease_Permissions(t *testing.T) {
	t.Run("owner can read and write", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		l := &TaskLease{TaskID: 1}
		canRead, _, err := l.CanRead(s, newLeaseTestUser(1))
		require.NoError(t, err)
		assert.True(t, canRead)
		canWrite, err := l.CanWrite(s, newLeaseTestUser(1))
		require.NoError(t, err)
		assert.True(t, canWrite)
	})

	t.Run("read-only user can read but not write", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		l := &TaskLease{TaskID: 32}
		canRead, _, err := l.CanRead(s, newLeaseTestUser(1))
		require.NoError(t, err)
		assert.True(t, canRead)
		canWrite, err := l.CanWrite(s, newLeaseTestUser(1))
		require.NoError(t, err)
		assert.False(t, canWrite)
	})

	t.Run("user without access is denied both", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		l := &TaskLease{TaskID: 1}
		canRead, _, err := l.CanRead(s, newLeaseTestUser(15))
		require.NoError(t, err)
		assert.False(t, canRead)
		canWrite, err := l.CanWrite(s, newLeaseTestUser(15))
		require.NoError(t, err)
		assert.False(t, canWrite)
	})

	t.Run("nonexistent task fails the check", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		l := &TaskLease{TaskID: 999999}
		_, _, err := l.CanRead(s, newLeaseTestUser(1))
		assert.True(t, IsErrTaskDoesNotExist(err))
		_, err = l.CanWrite(s, newLeaseTestUser(1))
		assert.True(t, IsErrTaskDoesNotExist(err))
	})
}

func TestTaskLease_Lifecycle(t *testing.T) {
	owner := newLeaseTestUser(1)
	other := newLeaseTestUser(2) // no access to project 1

	t.Run("acquire returns token and expiry", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		view, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NotEmpty(t, view.Token, "token must be returned to the holder")
		assert.Equal(t, int64(1), view.TaskID)
		assert.Equal(t, owner.ID, view.LeasedByID)
		assert.False(t, view.ExpiresAt.IsZero())
		assert.WithinDuration(t, utils.Now().Add(time.Minute), view.ExpiresAt, time.Second)
		require.NoError(t, s.Commit())
	})

	t.Run("read never exposes the token", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		view, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NotEmpty(t, view.Token)
		require.NoError(t, s.Commit())

		readSession := db.NewReadSession()
		defer readSession.Close()
		readView, err := GetTaskLeaseView(readSession, 1, owner)
		require.NoError(t, err)
		assert.Empty(t, readView.Token, "the lease token must never be returned by a read")
		assert.Equal(t, view.LeasedByID, readView.LeasedByID)
		assert.Equal(t, view.ExpiresAt, readView.ExpiresAt)
	})

	t.Run("second acquire conflicts with expiry details", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		first, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		loser := db.NewSession()
		defer loser.Close()
		_, err = AcquireTaskLease(loser, 1, time.Minute, owner)
		require.Error(t, err)
		conflict, ok := err.(ErrTaskLeaseHeld)
		require.True(t, ok, "expected ErrTaskLeaseHeld, got %T: %v", err, err)
		assert.Equal(t, int64(1), conflict.TaskID)
		assert.Equal(t, owner.ID, conflict.LeasedByID)
		assert.Equal(t, first.ExpiresAt, conflict.ExpiresAt)
		assert.Equal(t, 409, conflict.HTTPError().HTTPCode)
		require.NoError(t, loser.Rollback())
	})

	t.Run("renew extends the expiry for the token holder", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		view, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		renewSession := db.NewSession()
		defer renewSession.Close()
		renewed, err := RenewTaskLease(renewSession, 1, view.Token, 10*time.Minute, owner)
		require.NoError(t, err)
		assert.Equal(t, view.Token, renewed.Token)
		assert.True(t, renewed.ExpiresAt.After(view.ExpiresAt))
		require.NoError(t, renewSession.Commit())
	})

	t.Run("renew with a foreign token is a token mismatch", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		_, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		renewSession := db.NewSession()
		defer renewSession.Close()
		_, err = RenewTaskLease(renewSession, 1, "not-the-real-token", time.Minute, owner)
		mismatch, ok := err.(ErrTaskLeaseTokenMismatch)
		require.True(t, ok, "expected ErrTaskLeaseTokenMismatch, got %T: %v", err, err)
		assert.Equal(t, int64(1), mismatch.TaskID)
		assert.Equal(t, 409, mismatch.HTTPError().HTTPCode)
		require.NoError(t, renewSession.Rollback())
	})

	t.Run("release with a foreign token leaves the lease intact", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		view, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		releaseSession := db.NewSession()
		defer releaseSession.Close()
		err = ReleaseTaskLease(releaseSession, 1, "wrong-token", owner)
		require.Error(t, err)
		assert.True(t, IsErrTaskLeaseTokenMismatch(err))
		require.NoError(t, releaseSession.Rollback())

		readSession := db.NewReadSession()
		defer readSession.Close()
		stillThere, err := GetTaskLeaseView(readSession, 1, owner)
		require.NoError(t, err)
		assert.Equal(t, view.LeasedByID, stillThere.LeasedByID)
	})

	t.Run("holder can release and then reclaim", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		view, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		releaseSession := db.NewSession()
		defer releaseSession.Close()
		require.NoError(t, ReleaseTaskLease(releaseSession, 1, view.Token, owner))
		require.NoError(t, releaseSession.Commit())

		readSession := db.NewReadSession()
		defer readSession.Close()
		_, err = GetTaskLeaseView(readSession, 1, owner)
		assert.True(t, IsErrTaskLeaseDoesNotExist(err))

		claimSession := db.NewSession()
		defer claimSession.Close()
		again, err := AcquireTaskLease(claimSession, 1, time.Minute, owner)
		require.NoError(t, err)
		assert.NotEmpty(t, again.Token)
		assert.NotEqual(t, view.Token, again.Token, "a reclaimed lease gets a fresh token")
		require.NoError(t, claimSession.Commit())
	})

	t.Run("read on a task without a lease is not found", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewReadSession()
		defer s.Close()
		_, err := GetTaskLeaseView(s, 1, owner)
		require.Error(t, err)
		assert.True(t, IsErrTaskLeaseDoesNotExist(err))
		notFound, ok := err.(ErrTaskLeaseDoesNotExist)
		require.True(t, ok)
		assert.Equal(t, 404, notFound.HTTPError().HTTPCode)
	})

	t.Run("read denies a user without task access", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		_, err := AcquireTaskLease(s, 1, time.Minute, owner)
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		readSession := db.NewReadSession()
		defer readSession.Close()
		_, err = GetTaskLeaseView(readSession, 1, newLeaseTestUser(15))
		_, ok := err.(ErrGenericForbidden)
		assert.True(t, ok, "expected ErrGenericForbidden, got %T: %v", err, err)
	})

	t.Run("link shares cannot hold leases", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		share := &LinkSharing{ID: 1, ProjectID: 1, Permission: PermissionWrite}
		_, err := AcquireTaskLease(s, 1, time.Minute, share)
		require.Error(t, err)
		assert.True(t, user.IsErrMustNotBeLinkShare(err))
		require.NoError(t, s.Rollback())
	})

	t.Run("unrelated user cannot claim", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		_, err := AcquireTaskLease(s, 1, time.Minute, other)
		_, ok := err.(ErrGenericForbidden)
		assert.True(t, ok, "expected ErrGenericForbidden, got %T: %v", err, err)
		require.NoError(t, s.Rollback())
	})
}

func TestTaskLease_DurationValidation(t *testing.T) {
	owner := newLeaseTestUser(1)

	t.Run("zero duration applies the default", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		view, err := AcquireTaskLease(s, 1, 0, owner)
		require.NoError(t, err)
		assert.WithinDuration(t, utils.Now().Add(DefaultTaskLeaseDuration), view.ExpiresAt, time.Second)
		require.NoError(t, s.Commit())
	})

	t.Run("duration below the minimum is rejected", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		_, err := AcquireTaskLease(s, 1, MinTaskLeaseDuration-time.Second, owner)
		var ve ValidationHTTPError
		require.ErrorAs(t, err, &ve)
		require.NoError(t, s.Rollback())
	})

	t.Run("duration above the maximum is rejected", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		_, err := AcquireTaskLease(s, 1, MaxTaskLeaseDuration+time.Second, owner)
		var ve ValidationHTTPError
		require.ErrorAs(t, err, &ve)
		require.NoError(t, s.Rollback())
	})
}

// TestTaskLease_Expiry drives the controllable clock: once the clock passes
// expires_at, renew/release report the lease as gone and a fresh claim wins.
func TestTaskLease_Expiry(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	owner := newLeaseTestUser(1)

	current := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	restore := utils.SetNowFuncForTests(func() time.Time { return current })
	defer restore()

	s := db.NewSession()
	defer s.Close()

	view, err := AcquireTaskLease(s, 1, time.Minute, owner)
	require.NoError(t, err)
	require.NoError(t, s.Commit())

	// Still active at 30 seconds: renew works.
	current = current.Add(30 * time.Second)
	renewSession := db.NewSession()
	defer renewSession.Close()
	renewed, err := RenewTaskLease(renewSession, 1, view.Token, time.Minute, owner)
	require.NoError(t, err)
	require.NoError(t, renewSession.Commit())

	// Jump past the renewed expiry.
	current = current.Add(2 * time.Minute)

	t.Run("expired lease reads as absent", func(t *testing.T) {
		readSession := db.NewReadSession()
		defer readSession.Close()
		_, err := GetTaskLeaseView(readSession, 1, owner)
		assert.True(t, IsErrTaskLeaseDoesNotExist(err))
	})

	t.Run("expired lease cannot be renewed", func(t *testing.T) {
		expiredSession := db.NewSession()
		defer expiredSession.Close()
		_, err := RenewTaskLease(expiredSession, 1, renewed.Token, time.Minute, owner)
		assert.True(t, IsErrTaskLeaseDoesNotExist(err))
		require.NoError(t, expiredSession.Rollback())
	})

	t.Run("expired lease cannot be released with the old token", func(t *testing.T) {
		expiredSession := db.NewSession()
		defer expiredSession.Close()
		err := ReleaseTaskLease(expiredSession, 1, renewed.Token, owner)
		assert.True(t, IsErrTaskLeaseDoesNotExist(err))
		require.NoError(t, expiredSession.Rollback())
	})

	t.Run("task can be claimed again after expiry", func(t *testing.T) {
		claimSession := db.NewSession()
		defer claimSession.Close()
		reclaimed, err := AcquireTaskLease(claimSession, 1, time.Minute, owner)
		require.NoError(t, err)
		assert.NotEqual(t, renewed.Token, reclaimed.Token)
		assert.Equal(t, owner.ID, reclaimed.LeasedByID)
		require.NoError(t, claimSession.Commit())

		db.AssertExists(t, "task_leases", map[string]interface{}{"task_id": 1}, false)
	})
}

// TestTaskLease_ConcurrentClaim runs two sessions in parallel against the same
// task. Every production dialect enforces the unique key, so exactly one
// claimant must win while the other receives the identifiable conflict.
//
// The test engine is SQLite's shared in-memory cache, whose table-level lock
// can surface "database table is locked" (SQLITE_LOCKED, which _busy_timeout
// does not retry — unlike the WAL file engine production uses). A losing
// claimant therefore retries the whole claim on that specific, transient
// error; every other failure still fails the test immediately.
func TestTaskLease_ConcurrentClaim(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	owner := newLeaseTestUser(1)

	type claimResult struct {
		view *TaskLeaseView
		err  error
	}
	start := make(chan struct{})
	results := make(chan claimResult, 2)
	var wg sync.WaitGroup

	claimWithLockRetry := func() (*TaskLeaseView, error) {
		for attempt := 0; ; attempt++ {
			s := db.NewSession()
			view, err := AcquireTaskLease(s, 1, time.Minute, owner)
			if err == nil {
				if commitErr := s.Commit(); commitErr != nil {
					_ = s.Close()
					return nil, commitErr
				}
				_ = s.Close()
				return view, nil
			}
			_ = s.Rollback()
			_ = s.Close()

			// Only the shared-cache test engine's transient table lock is retried.
			if db.IsSQLiteLockError(err) && attempt < 50 {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return nil, err
		}
	}

	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			view, err := claimWithLockRetry()
			results <- claimResult{view: view, err: err}
		}()
	}

	close(start)
	wg.Wait()
	close(results)

	var winners, conflicts int
	var conflictErr ErrTaskLeaseHeld
	for r := range results {
		switch {
		case r.err == nil:
			winners++
			require.NotEmpty(t, r.view.Token)
		case IsErrTaskLeaseHeld(r.err):
			conflicts++
			conflictErr = r.err.(ErrTaskLeaseHeld)
		default:
			t.Fatalf("unexpected claim error: %v", r.err)
		}
	}
	assert.Equal(t, 1, winners, "exactly one claimant must win the lease")
	assert.Equal(t, 1, conflicts, "exactly one claimant must receive a conflict")
	assert.Equal(t, int64(1), conflictErr.TaskID)
	assert.Equal(t, owner.ID, conflictErr.LeasedByID)
	assert.False(t, conflictErr.ExpiresAt.IsZero())

	db.AssertExists(t, "task_leases", map[string]interface{}{"task_id": 1}, false)
}
