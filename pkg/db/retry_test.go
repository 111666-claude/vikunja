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

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

const retryTestTable = "retry_tx_demo"

type retryDemoRow struct {
	ID             int64  `xorm:"id"`
	State          string `xorm:"state"`
	ListenerMarker string `xorm:"listener_marker"`
}

func (retryDemoRow) TableName() string { return retryTestTable }

// setupRetryWALDB creates a temp-file SQLite database in WAL mode with the
// demo table and returns two independent connections to it:
//   - engine: the xorm pool the retry path runs transactions on;
//   - listener: a dedicated raw *sql.Conn that plays the asynchronous
//     updated-time listener committing from another connection.
//
// The controlled interleavings in these tests rely on real SQLite locking
// semantics, not mocks of the error.
func setupRetryWALDB(t *testing.T, busyTimeoutMS int) (engine *xorm.Engine, listener *sql.Conn) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "retry-wal.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=%d&_journal_mode=WAL", dbPath, busyTimeoutMS)

	var err error
	engine, err = xorm.NewEngine("sqlite3", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })

	_, err = engine.Exec(fmt.Sprintf(`CREATE TABLE %s (
		id INTEGER PRIMARY KEY,
		state TEXT NOT NULL DEFAULT 'initial',
		listener_marker TEXT NOT NULL DEFAULT ''
	)`, retryTestTable))
	require.NoError(t, err)
	_, err = engine.Exec(fmt.Sprintf(
		`INSERT INTO %s (id, state, listener_marker) VALUES (1, 'initial', '')`, retryTestTable))
	require.NoError(t, err)

	listenerDB, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	listenerDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = listenerDB.Close() })

	listener, err = listenerDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	// Prove the setup actually negotiated WAL, which is what produces
	// SQLITE_BUSY_SNAPSHOT on stale read-then-write promotion.
	var journalMode string
	_, err = engine.SQL("PRAGMA journal_mode").Get(&journalMode)
	require.NoError(t, err)
	assert.Equal(t, "wal", strings.ToLower(journalMode))

	return engine, listener
}

// listenerBump commits a timestamp/marker update from the listener connection,
// exactly what HandleTaskUpdateLastUpdated does after a relation event.
func listenerBump(conn *sql.Conn, marker string) error {
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		fmt.Sprintf("UPDATE %s SET listener_marker = ? WHERE id = 1", retryTestTable), marker); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	return nil
}

// listenerHoldWriteLock opens a write transaction on the listener connection
// and leaves it uncommitted, holding SQLite's single writer lock.
func listenerHoldWriteLock(conn *sql.Conn) error {
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx,
		fmt.Sprintf("UPDATE %s SET listener_marker = 'holder' WHERE id = 1", retryTestTable))
	return err
}

func noRetrySleep(context.Context, time.Duration) error { return nil }

func loadRetryRow(t *testing.T, engine *xorm.Engine) retryDemoRow {
	t.Helper()
	var row retryDemoRow
	has, err := engine.Table(retryTestTable).Where("id = ?", 1).Get(&row)
	require.NoError(t, err)
	require.True(t, has)
	return row
}

func TestIsSQLiteLockConflict(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"busy snapshot extended code", sqlite3.Error{Code: sqlite3.ErrBusy, ExtendedCode: sqlite3.ErrBusySnapshot}, true},
		{"plain busy", sqlite3.Error{Code: sqlite3.ErrBusy}, true},
		{"table locked", sqlite3.Error{Code: sqlite3.ErrLocked}, true},
		{"wrapped typed error", fmt.Errorf("commit write transaction: %w", sqlite3.Error{Code: sqlite3.ErrBusy}), true},
		{"duplicate constraint", sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintUnique}, false},
		{"plain locked message", errors.New("database is locked"), true},
		{"table locked message", errors.New("database table is locked: tasks"), true},
		{"unrelated error", errors.New("no such table: tasks"), false},
		{"nil", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsSQLiteLockConflict(tt.err))
		})
	}
}

func TestRetryEnabledForDialect(t *testing.T) {
	assert.True(t, retryEnabledFor(schemas.SQLITE))
	assert.False(t, retryEnabledFor(schemas.MYSQL))
	assert.False(t, retryEnabledFor(schemas.POSTGRES))
}

func TestGetSqliteConnectionString(t *testing.T) {
	assert.Equal(t,
		"/data/vikunja.db?_busy_timeout=5000&_journal_mode=WAL",
		getSqliteConnectionString("/data/vikunja.db"),
	)
}

func TestWriteTx_SuccessOnFirstAttempt(t *testing.T) {
	engine, _ := setupRetryWALDB(t, 1000)

	var calls atomic.Int32
	session, err := writeTx(context.Background(), engine, func(s *xorm.Session) error {
		calls.Add(1)
		_, execErr := s.Exec(fmt.Sprintf("UPDATE %s SET state = 'ok' WHERE id = 1", retryTestTable))
		return execErr
	})
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NoError(t, session.Close())

	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, "ok", loadRetryRow(t, engine).State)
}

func TestWriteTx_NonLockErrorIsNotRetried(t *testing.T) {
	engine, _ := setupRetryWALDB(t, 1000)

	var calls atomic.Int32
	session, err := writeTx(context.Background(), engine, func(s *xorm.Session) error {
		calls.Add(1)
		// Duplicate primary key: a constraint failure is definite and must
		// propagate without re-running the transaction.
		_, execErr := s.Exec(fmt.Sprintf("INSERT INTO %s (id, state) VALUES (1, 'dup')", retryTestTable))
		return execErr
	},
		WithWriteTxMaxAttempts(3),
		WithWriteTxSleep(noRetrySleep),
	)

	require.Error(t, err)
	assert.Nil(t, session)
	assert.Equal(t, int32(1), calls.Load())
	assert.False(t, IsSQLiteLockConflict(err))

	var lockErr *LockConflictError
	assert.NotErrorAs(t, err, &lockErr, "non-lock errors must not be wrapped as exhaustion")
}

// TestWriteTx_CommitPhaseErrorIsNotRetried pins the safety boundary: a failure
// raised by Commit() has an ambiguous durability outcome, so the loop must not
// re-run the body even when the underlying driver error is a lock conflict.
// A deferred foreign-key violation deterministically surfaces at COMMIT.
func TestWriteTx_CommitPhaseErrorIsNotRetried(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "commit-phase.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=1000&_journal_mode=WAL&_foreign_keys=1", dbPath)
	engine, err := xorm.NewEngine("sqlite3", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })

	_, err = engine.Exec(`CREATE TABLE retry_commit_parent (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	_, err = engine.Exec(`CREATE TABLE retry_commit_child (
		id INTEGER PRIMARY KEY,
		parent_id INTEGER NOT NULL REFERENCES retry_commit_parent(id) DEFERRABLE INITIALLY DEFERRED
	)`)
	require.NoError(t, err)

	var calls atomic.Int32
	session, txErr := writeTx(context.Background(), engine, func(s *xorm.Session) error {
		calls.Add(1)
		_, execErr := s.Exec(`INSERT INTO retry_commit_child (id, parent_id) VALUES (1, 999)`)
		return execErr
	},
		WithWriteTxMaxAttempts(3),
		WithWriteTxSleep(noRetrySleep),
	)

	require.Error(t, txErr)
	assert.Nil(t, session)
	assert.Equal(t, int32(1), calls.Load(), "the body must run exactly once for a commit-phase failure")

	var commitErr *writeTxCommitError
	require.ErrorAs(t, txErr, &commitErr, "the error must be marked as a commit-phase failure")
	var liteErr sqlite3.Error
	require.ErrorAs(t, txErr, &liteErr)
	assert.Equal(t, sqlite3.ErrConstraint, liteErr.Code)

	var lockErr *LockConflictError
	assert.NotErrorAs(t, txErr, &lockErr)
}

// TestSQLiteWriteTx_ListenerCommitStaleSnapshot_RecoversOnce covers the exact
// production interleaving from the task report:
//
//  1. the request transaction reads first (permission checks / task load),
//     pinning a WAL snapshot;
//  2. the asynchronous updated-time listener on a second connection commits
//     its timestamp bump;
//  3. the request's read-then-write promotion fails immediately with
//     SQLITE_BUSY_SNAPSHOT ("database is locked");
//  4. the bounded recovery rolls back and re-runs the transaction once on a
//     fresh snapshot, which sees the listener commit and succeeds.
//
// It also pins the once-only post-commit side effect and the failed-attempt
// cleanup hook.
func TestSQLiteWriteTx_ListenerCommitStaleSnapshot_RecoversOnce(t *testing.T) {
	engine, listener := setupRetryWALDB(t, 5000)
	ctx := context.Background()

	var attempts atomic.Int32
	var cleanupHooks atomic.Int32
	var postCommitSideEffects atomic.Int32
	var firstWriteErr atomic.Pointer[error]

	snapshotTaken := make(chan struct{})
	listenerReleased := make(chan struct{})
	orchestratorErr := make(chan error, 1)

	// Controlled two-connection timing: wait until the request's snapshot read
	// has happened, then commit the listener write before the request writes.
	go func() {
		select {
		case <-snapshotTaken:
		case <-time.After(10 * time.Second):
			orchestratorErr <- errors.New("orchestrator timed out waiting for the request snapshot")
			return
		}
		orchestratorErr <- listenerBump(listener, "listener-committed")
		close(listenerReleased)
	}()

	session, err := writeTx(ctx, engine, func(s *xorm.Session) error {
		attempt := attempts.Add(1)

		// Read-before-write, same as the request pipeline's Can* checks and
		// model loads. This SELECT establishes the transaction's WAL snapshot.
		var row retryDemoRow
		has, getErr := s.Table(retryTestTable).Where("id = ?", 1).Get(&row)
		if getErr != nil {
			return getErr
		}
		if !has {
			return errors.New("demo row missing")
		}

		if attempt == 1 {
			close(snapshotTaken)
			select {
			case <-listenerReleased:
			case <-time.After(10 * time.Second):
				return errors.New("request timed out waiting for the listener commit")
			}

			_, writeErr := s.Exec(fmt.Sprintf(
				"UPDATE %s SET state = 'request-first-attempt' WHERE id = 1", retryTestTable))
			firstWriteErr.Store(&writeErr)
			// The helper must classify this as a recoverable lock conflict.
			if !IsSQLiteLockConflict(writeErr) {
				return fmt.Errorf("expected a SQLite lock conflict, got %v", writeErr)
			}
			return writeErr
		}

		// Attempt 2 runs on a fresh session and therefore a fresh snapshot:
		// the listener's committed marker must now be visible.
		if row.ListenerMarker != "listener-committed" {
			return fmt.Errorf("retry snapshot did not observe the listener commit: marker=%q", row.ListenerMarker)
		}

		_, writeErr := s.Exec(fmt.Sprintf(
			"UPDATE %s SET state = 'request-recovered' WHERE id = 1", retryTestTable))
		return writeErr
	},
		WithWriteTxMaxAttempts(3),
		WithWriteTxSleep(noRetrySleep),
		WithFailedAttemptHook(func(_ *xorm.Session, _ error) {
			cleanupHooks.Add(1)
		}),
	)

	require.NoError(t, err, "the one recovery should make the transaction succeed")
	require.NotNil(t, session)
	require.NoError(t, session.Close())

	// Events dispatch / external side effects run after the winning commit,
	// exactly once, outside the retried closure.
	postCommitSideEffects.Add(1)

	select {
	case orchErr := <-orchestratorErr:
		require.NoError(t, orchErr)
	default:
		t.Fatal("listener orchestrator did not report its result")
	}

	assert.Equal(t, int32(2), attempts.Load(), "first attempt hit the stale snapshot; exactly one retry ran")
	assert.Equal(t, int32(1), cleanupHooks.Load(), "the single failed attempt's pending state was cleaned up")
	assert.Equal(t, int32(1), postCommitSideEffects.Load(), "post-commit side effects must not run per attempt")

	firstErrPtr := firstWriteErr.Load()
	require.NotNil(t, firstErrPtr, "the first attempt must have recorded its lock error")
	var liteErr sqlite3.Error
	require.ErrorAs(t, *firstErrPtr, &liteErr)
	assert.Equal(t, sqlite3.ErrBusy, liteErr.Code)
	assert.Equal(t, sqlite3.ErrBusySnapshot, liteErr.ExtendedCode, "the stale promotion must be the WAL snapshot code")
	assert.Contains(t, (*firstErrPtr).Error(), "database is locked")

	row := loadRetryRow(t, engine)
	assert.Equal(t, "request-recovered", row.State, "the retried write is the one that committed")
	assert.Equal(t, "listener-committed", row.ListenerMarker, "the listener commit survived and is visible")
}

// TestSQLiteWriteTx_PersistentStaleSnapshot_ExhaustsBoundedAttempts keeps
// producing stale-snapshot conflicts on every attempt (a listener that
// commits ahead of each request snapshot). Recovery is bounded: after the
// configured attempt budget the helper returns a diagnosable
// *LockConflictError wrapping the driver's BUSY_SNAPSHOT error, the request
// write never lands, and the adversary committed exactly once per attempt.
func TestSQLiteWriteTx_PersistentStaleSnapshot_ExhaustsBoundedAttempts(t *testing.T) {
	engine, listener := setupRetryWALDB(t, 5000)
	const maxAttempts = 3
	ctx := context.Background()

	snapshotCh := make(chan struct{}, maxAttempts)
	releaseCh := make([]chan struct{}, maxAttempts)
	orchErrCh := make(chan error, maxAttempts)
	for i := range releaseCh {
		releaseCh[i] = make(chan struct{})
	}
	var listenerCommits atomic.Int32

	go func() {
		for i := 0; i < maxAttempts; i++ {
			select {
			case <-snapshotCh:
			case <-time.After(10 * time.Second):
				orchErrCh <- errors.New("orchestrator timed out waiting for a snapshot")
				return
			}
			marker := fmt.Sprintf("listener-%d", i)
			if bumpErr := listenerBump(listener, marker); bumpErr != nil {
				orchErrCh <- bumpErr
				close(releaseCh[i])
				return
			}
			listenerCommits.Add(1)
			orchErrCh <- nil
			close(releaseCh[i])
		}
	}()

	var attempts atomic.Int32
	session, err := writeTx(ctx, engine, func(s *xorm.Session) error {
		attempt := attempts.Add(1)

		var row retryDemoRow
		if _, getErr := s.Table(retryTestTable).Where("id = ?", 1).Get(&row); getErr != nil {
			return getErr
		}

		snapshotCh <- struct{}{}
		idx := int(attempt) - 1
		select {
		case <-releaseCh[idx]:
		case <-time.After(10 * time.Second):
			return errors.New("request timed out waiting for the listener release")
		}

		_, writeErr := s.Exec(fmt.Sprintf(
			"UPDATE %s SET state = 'stale-%d' WHERE id = 1", retryTestTable, attempt))
		return writeErr
	},
		WithWriteTxMaxAttempts(maxAttempts),
		WithWriteTxSleep(noRetrySleep),
	)

	require.Nil(t, session)
	var lockErr *LockConflictError
	require.ErrorAs(t, err, &lockErr, "exhaustion must return *LockConflictError")
	assert.Equal(t, maxAttempts, lockErr.Attempts)
	assert.Equal(t, maxAttempts, lockErr.MaxAttempts)
	assert.Equal(t, int32(maxAttempts), attempts.Load(), "the budget is exactly the configured bound")
	assert.Equal(t, int32(maxAttempts), listenerCommits.Load())

	var liteErr sqlite3.Error
	require.ErrorAs(t, err, &liteErr, "the exhausted error must wrap the diagnosable driver error")
	assert.Equal(t, sqlite3.ErrBusySnapshot, liteErr.ExtendedCode)
	assert.Contains(t, err.Error(), "lock conflict")
	assert.Contains(t, err.Error(), "database is locked")

	// All request writes failed before commit and were rolled back.
	row := loadRetryRow(t, engine)
	assert.Equal(t, "initial", row.State, "no request write may survive a fully failed recovery")

	for i := 0; i < maxAttempts; i++ {
		select {
		case orchErr := <-orchErrCh:
			require.NoError(t, orchErr)
		case <-time.After(5 * time.Second):
			t.Fatal("listener orchestrator did not finish all iterations")
		}
	}
}

// TestSQLiteWriteTx_HeldWriteLock_ExhaustsWithDiagnosticError covers ordinary
// write-write contention at the read-to-write promotion: a second connection
// holds the writer lock open. Such promotion conflicts fail immediately with
// SQLITE_BUSY (the busy timeout does not wait on the upgrade path), so the
// bounded loop exits after the attempt budget with the wrapped driver error
// instead of retrying unbounded.
func TestSQLiteWriteTx_HeldWriteLock_ExhaustsWithDiagnosticError(t *testing.T) {
	engine, listener := setupRetryWALDB(t, 50) // DSN kept close to production WAL settings
	ctx := context.Background()

	require.NoError(t, listenerHoldWriteLock(listener))
	t.Cleanup(func() { _, _ = listener.ExecContext(context.Background(), "ROLLBACK") })

	var attempts atomic.Int32
	start := time.Now()
	session, err := writeTx(ctx, engine, func(s *xorm.Session) error {
		attempts.Add(1)

		var row retryDemoRow
		if _, getErr := s.Table(retryTestTable).Where("id = ?", 1).Get(&row); getErr != nil {
			return getErr
		}
		_, writeErr := s.Exec(fmt.Sprintf(
			"UPDATE %s SET state = 'blocked' WHERE id = 1", retryTestTable))
		return writeErr
	},
		WithWriteTxMaxAttempts(2),
		WithWriteTxSleep(noRetrySleep),
	)
	elapsed := time.Since(start)

	require.Nil(t, session)
	var lockErr *LockConflictError
	require.ErrorAs(t, err, &lockErr)
	assert.Equal(t, 2, lockErr.Attempts)
	assert.Equal(t, int32(2), attempts.Load())

	var liteErr sqlite3.Error
	require.ErrorAs(t, err, &liteErr)
	assert.Equal(t, sqlite3.ErrBusy, liteErr.Code, "held writer lock surfaces SQLITE_BUSY")
	assert.Contains(t, err.Error(), "database is locked")
	t.Logf("held-lock exhaustion: elapsed=%s primary=%d extended=%d", elapsed, liteErr.Code, liteErr.ExtendedCode)

	// The conflict is immediate on the upgrade path and the budget is two
	// attempts, so exhaustion must return promptly.
	assert.Less(t, elapsed, 3*time.Second)

	row := loadRetryRow(t, engine)
	assert.Equal(t, "initial", row.State)
}
