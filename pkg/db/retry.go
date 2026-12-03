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
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"code.vikunja.io/api/pkg/log"

	"github.com/mattn/go-sqlite3"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

// DefaultWriteTxMaxAttempts is the bounded total number of transaction attempts
// for a SQLite lock conflict: the initial attempt plus up to two recoveries.
const DefaultWriteTxMaxAttempts = 3

const (
	defaultWriteTxBaseBackoff = 10 * time.Millisecond
	defaultWriteTxMaxBackoff  = 250 * time.Millisecond
)

// LockConflictError is returned when every bounded attempt at a write
// transaction failed with a SQLite lock conflict. It is intentionally
// diagnosable: Attempts/MaxAttempts show the recovery budget that was spent
// and Unwrap reaches the driver error, whose extended code distinguishes a
// stale WAL snapshot (SQLITE_BUSY_SNAPSHOT, 517) from ordinary write-write
// contention (SQLITE_BUSY, 5) or shared-cache table locks (SQLITE_LOCKED, 6).
type LockConflictError struct {
	Attempts    int
	MaxAttempts int
	LastErr     error
}

func (e *LockConflictError) Error() string {
	return fmt.Sprintf(
		"sqlite write transaction could not recover from lock conflict after %d/%d attempts: %v",
		e.Attempts, e.MaxAttempts, e.LastErr,
	)
}

// Unwrap exposes the final driver error so errors.As can still reach
// sqlite3.Error and the error fingerprinting classifies the exact SQLite code.
func (e *LockConflictError) Unwrap() error {
	return e.LastErr
}

// IsSQLiteLockConflict reports whether err is a SQLite lock conflict for
// which re-running the transaction on a fresh snapshot is the correct
// recovery:
//
//   - SQLITE_BUSY (primary code 5), including SQLITE_BUSY_SNAPSHOT (extended
//     517): a read transaction promoted to a write after another connection
//     committed a newer WAL frame. The busy handler is not invoked for the
//     snapshot variant, so the configured busy_timeout cannot help; only a
//     new transaction with a fresh snapshot can.
//   - SQLITE_LOCKED (primary code 6): table-level locking used by shared-cache
//     SQLite databases.
//
// A typed sqlite3.Error is detected through wrapping; the message fallback
// keeps classification working for drivers or layers that flatten the typed
// error.
func IsSQLiteLockConflict(err error) bool {
	if err == nil {
		return false
	}

	var liteErr sqlite3.Error
	if errors.As(err, &liteErr) {
		return liteErr.Code == sqlite3.ErrBusy || liteErr.Code == sqlite3.ErrLocked
	}

	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") ||
		strings.Contains(message, "database table is locked")
}

// retryEnabledFor reports whether bounded lock recovery is active for the
// given database dialect. The stale-snapshot promotion failure is SQLite/WAL
// specific; MySQL and PostgreSQL already provide row-level locking and
// READ COMMITTED, so their transaction path must stay one-shot.
func retryEnabledFor(dbType schemas.DBType) bool {
	return dbType == schemas.SQLITE
}

// WriteTxOption configures the bounded write-transaction recovery.
type WriteTxOption func(*writeTxConfig)

type writeTxConfig struct {
	maxAttempts   int
	baseBackoff   time.Duration
	maxBackoff    time.Duration
	sleep         func(ctx context.Context, d time.Duration) error
	failedAttempt func(s *xorm.Session, attemptErr error)
}

func defaultWriteTxConfig() writeTxConfig {
	return writeTxConfig{
		maxAttempts: DefaultWriteTxMaxAttempts,
		baseBackoff: defaultWriteTxBaseBackoff,
		maxBackoff:  defaultWriteTxMaxBackoff,
		sleep:       defaultWriteTxSleep,
	}
}

// WithWriteTxMaxAttempts bounds the total number of transaction attempts
// (including the first). Values below 1 are clamped to 1.
func WithWriteTxMaxAttempts(attempts int) WriteTxOption {
	return func(c *writeTxConfig) {
		if attempts < 1 {
			attempts = 1
		}
		c.maxAttempts = attempts
	}
}

// WithWriteTxBackoff overrides the exponential backoff between retries.
func WithWriteTxBackoff(base, maxBackoff time.Duration) WriteTxOption {
	return func(c *writeTxConfig) {
		if base > 0 {
			c.baseBackoff = base
		}
		if maxBackoff > 0 {
			c.maxBackoff = maxBackoff
		}
	}
}

// WithWriteTxSleep replaces the backoff wait. Tests inject an immediate no-op
// sleep so controlled-timing tests stay deterministic and fast.
func WithWriteTxSleep(sleep func(ctx context.Context, d time.Duration) error) WriteTxOption {
	return func(c *writeTxConfig) {
		if sleep != nil {
			c.sleep = sleep
		}
	}
}

// WithFailedAttemptHook registers a callback invoked after a failed attempt's
// transaction has been rolled back and its session closed, with that session
// and the attempt error. Upper layers use it to discard per-session
// commit-pending state (e.g. events.DispatchOnCommit queues keyed by the
// session pointer) so a discarded attempt leaves no stale queue behind.
func WithFailedAttemptHook(fn func(s *xorm.Session, attemptErr error)) WriteTxOption {
	return func(c *writeTxConfig) {
		c.failedAttempt = fn
	}
}

func defaultWriteTxSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// backoffDelay returns the delay before the retry following failedAttempt
// (1-based). It grows exponentially from baseBackoff, capped at maxBackoff,
// with +/-25% jitter so concurrent failing requests do not retry in lockstep.
func backoffDelay(cfg writeTxConfig, failedAttempt int) time.Duration {
	shift := failedAttempt - 1
	if shift > 8 {
		shift = 8
	}
	delay := cfg.baseBackoff << shift
	if delay <= 0 || delay > cfg.maxBackoff {
		delay = cfg.maxBackoff
	}
	factor := 0.75 + rand.Float64()*0.5 //nolint:gosec // jitter only; not security-sensitive
	return time.Duration(float64(delay) * factor)
}

// WriteTx runs fn inside a write transaction and commits it.
//
// The contract that makes retry safe:
//
//   - fn contains only database operations against the supplied session and may
//     register commit-pending work (events.DispatchOnCommit / events.OnCommit)
//     keyed by that session. It must not perform non-transactional side
//     effects itself: those run after the returned session commits, via the
//     commit-pending queue, exactly once.
//   - On a SQLite lock conflict the attempt is rolled back and closed (nothing
//     from it is durable) and the whole fn runs again against a brand-new
//     session with a fresh WAL snapshot. Only lock conflicts are retried; any
//     other error is returned unchanged after a single attempt.
//   - The number of attempts is bounded. Exhaustion returns *LockConflictError
//     wrapping the final driver error.
//
// On success the committed session is returned open; the caller closes it and
// dispatches its commit-pending events/on-commit callbacks exactly once.
//
// On non-SQLite databases the transaction runs exactly once with no retry, so
// their behavior is unchanged.
func WriteTx(ctx context.Context, fn func(s *xorm.Session) error, opts ...WriteTxOption) (*xorm.Session, error) {
	if x == nil {
		return nil, errors.New("database engine is not initialized")
	}
	return writeTx(ctx, x, fn, opts...)
}

// writeTx is the engine-injectable core of WriteTx, used by tests that point
// the recovery path at a controlled temporary database.
func writeTx(ctx context.Context, engine *xorm.Engine, fn func(s *xorm.Session) error, opts ...WriteTxOption) (*xorm.Session, error) {
	cfg := defaultWriteTxConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	// Other dialects keep the historical one-shot transaction path.
	if !retryEnabledFor(engine.Dialect().URI().DBType) {
		return runWriteTxAttempt(engine, fn)
	}

	var lastLockErr error
	attemptsMade := 0

	for attempt := 1; attempt <= cfg.maxAttempts; attempt++ {
		attemptsMade = attempt
		session, attemptErr := runWriteTxAttempt(engine, fn)

		if attemptErr == nil {
			if attempt > 1 {
				log.Infof("SQLite write transaction recovered after %d attempts (last conflict: %v)", attempt, lastLockErr)
			}
			return session, nil
		}

		// The attempt's transaction has already been rolled back and the
		// session closed by runWriteTxAttempt. Let upper layers discard
		// per-session pending state.
		if cfg.failedAttempt != nil && session != nil {
			cfg.failedAttempt(session, attemptErr)
		}

		// A failure from Commit() has an ambiguous outcome: the commit may
		// have reached durable storage even though the driver returned an
		// error, so re-running the body could duplicate rows and side effects.
		// Only pre-commit failures (Begin or the transaction body) are
		// definitively uncommitted and eligible for recovery.
		var commitErr *writeTxCommitError
		if errors.As(attemptErr, &commitErr) {
			return nil, attemptErr
		}

		// Only conflicts that a fresh snapshot can resolve are retried, and
		// only while the bounded budget remains. Every other error — a
		// constraint violation, a domain rejection, a coding bug — propagates
		// immediately and unchanged.
		if !IsSQLiteLockConflict(attemptErr) {
			return nil, attemptErr
		}
		lastLockErr = attemptErr

		if attempt == cfg.maxAttempts {
			break
		}

		delay := backoffDelay(cfg, attempt)
		log.Warningf(
			"SQLite write transaction hit a lock conflict on attempt %d/%d: %v; retrying with a fresh snapshot after %s",
			attempt, cfg.maxAttempts, attemptErr, delay,
		)
		if err := cfg.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}

	return nil, &LockConflictError{
		Attempts:    attemptsMade,
		MaxAttempts: cfg.maxAttempts,
		LastErr:     lastLockErr,
	}
}

// writeTxCommitError marks a failure from the Commit() phase. Unlike failures
// from the body (which can only happen before commit), a commit error has an
// ambiguous durability outcome, so the recovery loop never retries it.
type writeTxCommitError struct {
	err error
}

func (e *writeTxCommitError) Error() string { return e.err.Error() }
func (e *writeTxCommitError) Unwrap() error { return e.err }

// runWriteTxAttempt executes one transaction attempt: begin, run fn, commit.
// Any failure rolls back and closes the session; the returned session is the
// failed one (already closed) so callers can use its pointer as a cleanup key.
// On success the committed session is returned open for the caller to close.
func runWriteTxAttempt(engine *xorm.Engine, fn func(s *xorm.Session) error) (*xorm.Session, error) {
	session, err := newTxSession(engine)
	if err != nil {
		return nil, err
	}

	if err := fn(session); err != nil {
		_ = session.Rollback()
		_ = session.Close()
		return session, err
	}

	if err := session.Commit(); err != nil {
		_ = session.Rollback()
		_ = session.Close()
		// Mark the phase so the retry loop treats the outcome as ambiguous.
		return session, &writeTxCommitError{err: err}
	}

	return session, nil
}

// newTxSession opens a begun transactional session on engine with the
// per-session memo cache attached.
func newTxSession(engine *xorm.Engine) (*xorm.Session, error) {
	session := engine.NewSession()
	attachSessionCache(session)
	if err := session.Begin(); err != nil {
		_ = session.Close()
		return nil, err
	}
	return session, nil
}
