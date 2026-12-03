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

package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/web"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

const handlerRetryEventName = "handler.retry.demo.event"

// handlerRetryHarness is the process-wide controlled two-connection WAL setup.
// The db engine is the global one db.WriteTx uses (DoCreate has no engine
// injection); it is created once in TestMain so -count repeats reuse it, and
// each test resets the demo row.
var handlerRetryHarness struct {
	engine   *xorm.Engine
	listener *sql.Conn
	dbPath   string
}

func TestMain(m *testing.M) {
	log.InitLogger()

	config.ResetForTests()
	dir, err := os.MkdirTemp("", "handler-retry-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not create temp dir: %v\n", err)
		os.Exit(1)
	}
	dbPath := filepath.Join(dir, "handler-retry.db")
	config.DatabaseType.Set("sqlite")
	config.DatabasePath.Set(dbPath)

	engine, err := db.CreateDBEngine()
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not create test db engine: %v\n", err)
		os.Exit(1)
	}
	if _, err := engine.Exec(`CREATE TABLE handler_retry_demo (
		id INTEGER PRIMARY KEY,
		state TEXT NOT NULL DEFAULT 'initial',
		listener_marker TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		fmt.Fprintf(os.Stderr, "could not create demo table: %v\n", err)
		os.Exit(1)
	}

	listenerDB, err := sql.Open("sqlite3", dbPath+"?_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not open listener db: %v\n", err)
		os.Exit(1)
	}
	listenerDB.SetMaxOpenConns(1)
	listener, err := listenerDB.Conn(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not open listener conn: %v\n", err)
		os.Exit(1)
	}

	handlerRetryHarness.engine = engine
	handlerRetryHarness.listener = listener
	handlerRetryHarness.dbPath = dbPath

	code := m.Run()

	_ = listener.Close()
	_ = listenerDB.Close()
	_ = engine.Close()
	_ = os.RemoveAll(dir)
	config.ResetForTests()
	os.Exit(code)
}

// resetHandlerRetryRow restores the single demo row before each test run.
func resetHandlerRetryRow(t *testing.T) {
	t.Helper()
	_, err := handlerRetryHarness.engine.Exec(`DELETE FROM handler_retry_demo`)
	require.NoError(t, err)
	_, err = handlerRetryHarness.engine.Exec(
		`INSERT INTO handler_retry_demo (id, state, listener_marker) VALUES (1, 'initial', '')`)
	require.NoError(t, err)
}

type handlerRetryEvent struct{}

func (handlerRetryEvent) Name() string { return handlerRetryEventName }

type handlerRetryAuth struct{ id int64 }

func (a *handlerRetryAuth) GetID() int64 { return a.id }

// handlerRetryObject is a CObject whose Create performs the controlled
// read-then-write interleaving against the real WAL SQLite database.
type handlerRetryObject struct {
	attempts         atomic.Int32
	sideEffectRuns   atomic.Int32
	firstWriteErr    atomic.Pointer[error]
	snapshotTaken    chan struct{}
	listenerReleased chan struct{}
}

func (o *handlerRetryObject) CanCreate(s *xorm.Session, _ web.Auth) (bool, error) {
	// Permission check read on the request transaction; it pins the snapshot.
	var row struct {
		ID int64 `xorm:"id"`
	}
	has, err := s.Table("handler_retry_demo").Where("id = ?", 1).Get(&row)
	if err != nil {
		return false, err
	}
	return has, nil
}

func (o *handlerRetryObject) Create(s *xorm.Session, _ web.Auth) error {
	attempt := o.attempts.Add(1)

	var row struct {
		State          string `xorm:"state"`
		ListenerMarker string `xorm:"listener_marker"`
	}
	if _, err := s.Table("handler_retry_demo").Where("id = ?", 1).Get(&row); err != nil {
		return err
	}

	// Every attempt registers commit-pending event + side effect, exactly like
	// real model code that queues events on the session before the transaction
	// commits. A failed attempt's queue must be discarded by the pipeline hook.
	events.DispatchOnCommit(s, handlerRetryEvent{})
	events.OnCommit(s, func() error {
		o.sideEffectRuns.Add(1)
		return nil
	})

	if attempt == 1 {
		close(o.snapshotTaken)
		select {
		case <-o.listenerReleased:
		case <-time.After(10 * time.Second):
			return errors.New("Create: timed out waiting for listener commit")
		}

		_, err := s.Exec(`UPDATE handler_retry_demo SET state = 'first-attempt' WHERE id = 1`)
		o.firstWriteErr.Store(&err)
		return err // SQLITE_BUSY_SNAPSHOT
	}

	if row.ListenerMarker != "listener-committed" {
		return fmt.Errorf("retry saw stale marker %q", row.ListenerMarker)
	}
	_, err := s.Exec(`UPDATE handler_retry_demo SET state = 'created' WHERE id = 1`)
	return err
}

// The remaining CObject methods are unused by DoCreate.
func (o *handlerRetryObject) CanRead(*xorm.Session, web.Auth) (bool, int, error) {
	return true, 0, nil
}
func (o *handlerRetryObject) CanUpdate(*xorm.Session, web.Auth) (bool, error) {
	return true, nil
}
func (o *handlerRetryObject) CanDelete(*xorm.Session, web.Auth) (bool, error) {
	return true, nil
}
func (o *handlerRetryObject) ReadOne(*xorm.Session, web.Auth) error { return nil }
func (o *handlerRetryObject) ReadAll(*xorm.Session, web.Auth, string, int, int) (any, int, int64, error) {
	return nil, 0, 0, nil
}
func (o *handlerRetryObject) Update(*xorm.Session, web.Auth) error { return nil }
func (o *handlerRetryObject) Delete(*xorm.Session, web.Auth) error { return nil }

// TestDoCreate_SQLiteStaleSnapshotRetryDispatchesOnce drives the real
// handler.DoCreate pipeline (permission check + model Create + commit +
// DispatchPending) through the controlled two-connection stale-snapshot
// interleaving. It verifies the request succeeds after one recovery and that
// the event and the OnCommit side effect are delivered exactly once despite
// the first attempt being rolled back.
func TestDoCreate_SQLiteStaleSnapshotRetryDispatchesOnce(t *testing.T) {
	events.Fake()
	events.ClearDispatchedEvents()
	t.Cleanup(events.Unfake)

	resetHandlerRetryRow(t)
	engine := handlerRetryHarness.engine
	listener := handlerRetryHarness.listener
	ctx := context.Background()

	obj := &handlerRetryObject{
		snapshotTaken:    make(chan struct{}),
		listenerReleased: make(chan struct{}),
	}

	orchestratorErr := make(chan error, 1)
	go func() {
		select {
		case <-obj.snapshotTaken:
		case <-time.After(10 * time.Second):
			orchestratorErr <- errors.New("orchestrator timed out waiting for snapshot")
			return
		}
		if _, err := listener.ExecContext(ctx, "BEGIN"); err != nil {
			orchestratorErr <- err
			close(obj.listenerReleased)
			return
		}
		if _, err := listener.ExecContext(ctx,
			`UPDATE handler_retry_demo SET listener_marker = 'listener-committed' WHERE id = 1`); err != nil {
			_, _ = listener.ExecContext(ctx, "ROLLBACK")
			orchestratorErr <- err
			close(obj.listenerReleased)
			return
		}
		if _, err := listener.ExecContext(ctx, "COMMIT"); err != nil {
			_, _ = listener.ExecContext(ctx, "ROLLBACK")
			orchestratorErr <- err
			close(obj.listenerReleased)
			return
		}
		orchestratorErr <- nil
		close(obj.listenerReleased)
	}()

	err := DoCreate(ctx, obj, &handlerRetryAuth{id: 1})
	require.NoError(t, err, "DoCreate must recover from the stale snapshot and commit")

	select {
	case orchErr := <-orchestratorErr:
		require.NoError(t, orchErr)
	case <-time.After(5 * time.Second):
		t.Fatal("listener orchestrator did not finish")
	}

	assert.Equal(t, int32(2), obj.attempts.Load(), "CanCreate+Create ran once per transaction attempt")
	assert.Equal(t, int32(1), obj.sideEffectRuns.Load(), "OnCommit side effect must run exactly once")
	assert.Equal(t, 1, events.CountDispatchedEvents(handlerRetryEventName),
		"the pending event must be dispatched exactly once, not once per attempt")

	firstErrPtr := obj.firstWriteErr.Load()
	require.NotNil(t, firstErrPtr)
	var liteErr sqlite3.Error
	require.ErrorAs(t, *firstErrPtr, &liteErr)
	assert.Equal(t, sqlite3.ErrBusySnapshot, liteErr.ExtendedCode)

	var row struct {
		State          string `xorm:"state"`
		ListenerMarker string `xorm:"listener_marker"`
	}
	has, err := engine.Table("handler_retry_demo").Where("id = ?", 1).Get(&row)
	require.NoError(t, err)
	require.True(t, has)
	assert.Equal(t, "created", row.State)
	assert.Equal(t, "listener-committed", row.ListenerMarker)
}
