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
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/user"
	"code.vikunja.io/api/pkg/web"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

var (
	continuationTestUser1 = &user.User{ID: 1}
	continuationTestUser2 = &user.User{ID: 2}
)

// setContinuationClock freezes the feature clock at now and returns an advance
// function. All continuation timestamps (triggered_at, due base, retry
// backoff) read this clock.
func setContinuationClock(t *testing.T, now time.Time) func(time.Duration) {
	t.Helper()
	cur := now
	old := continuationNow
	continuationNow = func() time.Time { return cur }
	t.Cleanup(func() { continuationNow = old })
	return func(d time.Duration) { cur = cur.Add(d) }
}

func mustCreateContinuationRule(t *testing.T, taskID int64, title string, offsetSeconds int64) *TaskContinuationRule {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	r := &TaskContinuationRule{
		TaskID:           taskID,
		SuccessorTitle:   title,
		DueOffsetSeconds: offsetSeconds,
	}
	require.NoError(t, CreateContinuationRule(s, continuationTestUser1, r))
	require.NoError(t, s.Commit())
	return r
}

// completeTaskViaModel loads the stored task, marks it done through the real
// Update pipeline and flushes the post-commit OnCommit callbacks — the same
// sequence the HTTP handler runs after committing.
func completeTaskViaModel(t *testing.T, taskID int64, a web.Auth) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	stored, err := GetTaskByIDSimple(s, taskID)
	require.NoError(t, err)
	task := &stored
	task.Done = true
	require.NoError(t, task.Update(s, a))
	require.NoError(t, s.Commit())
	events.DispatchPending(context.Background(), s)
}

func continuationRunsForRule(t *testing.T, ruleID int64) []*TaskContinuationRun {
	t.Helper()
	s := db.NewReadSession()
	defer s.Close()
	runs := []*TaskContinuationRun{}
	require.NoError(t, s.Where("rule_id = ?", ruleID).OrderBy("id ASC").Find(&runs))
	return runs
}

func continuationTaskByID(t *testing.T, id int64) *Task {
	t.Helper()
	s := db.NewReadSession()
	defer s.Close()
	task, err := GetTaskSimple(s, &Task{ID: id})
	require.NoError(t, err)
	return &task
}

func countContinuationTasksByTitle(t *testing.T, projectID int64, title string) int64 {
	t.Helper()
	s := db.NewReadSession()
	defer s.Close()
	count, err := s.Table("tasks").
		Where("project_id = ? AND title = ? AND deleted_at IS NULL", projectID, title).
		Count()
	require.NoError(t, err)
	return count
}

func assertTimeNear(t *testing.T, expected, actual time.Time, msg string) {
	t.Helper()
	delta := actual.Sub(expected)
	if delta < 0 {
		delta = -delta
	}
	assert.LessOrEqual(t, delta, time.Second, "%s: expected %s, got %s (delta %s)", msg, expected, actual, delta)
}

// withFailingContinuationCreator installs a successor creator that always
// fails and counts calls; the original is restored on cleanup.
func withFailingContinuationCreator(t *testing.T) *int32 {
	t.Helper()
	var calls int32
	old := continuationSuccessorCreator
	continuationSuccessorCreator = func(_ *xorm.Session, _ *TaskContinuationRun, _ *TaskContinuationRule, _ web.Auth) (*Task, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("injected successor creation failure")
	}
	t.Cleanup(func() { continuationSuccessorCreator = old })
	return &calls
}

// TestTaskContinuation_FixedClockCreatesSuccessor verifies the headline
// household flow: completing "\u667e\u8863" with a +3 day rule creates a traceable
// "\u6d17\u8863" task due exactly three days after the fixed completion instant.
func TestTaskContinuation_FixedClockCreatesSuccessor(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.June, 15, 10, 0, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	rule := mustCreateContinuationRule(t, 1, "\u6d17\u8863", 3*24*60*60)
	events.ClearDispatchedEvents()

	completeTaskViaModel(t, 1, continuationTestUser1)

	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1, "exactly one run must be recorded")
	run := runs[0]
	assert.Equal(t, continuationCompletionKeyOnce, run.CompletionKey)
	assert.Equal(t, continuationRunStatusSucceeded, run.Status)
	assert.Equal(t, continuationTestUser1.ID, run.TriggeredByID)
	assert.NotZero(t, run.SuccessorTaskID)
	assertTimeNear(t, fixed, run.TriggeredAt, "triggered_at")
	assertTimeNear(t, fixed.Add(3*24*time.Hour), run.DueAt, "run due_at")

	successor := continuationTaskByID(t, run.SuccessorTaskID)
	assert.Equal(t, "\u6d17\u8863", successor.Title)
	assert.Equal(t, int64(1), successor.ProjectID)
	assert.False(t, successor.Done)
	assert.Equal(t, continuationTestUser1.ID, successor.CreatedByID)
	assertTimeNear(t, fixed.Add(3*24*time.Hour), successor.DueDate, "successor due_date")

	// Traceability: the source precedes the generated next round and the
	// inverse follows row was created.
	db.AssertExists(t, "task_relations", map[string]interface{}{
		"task_id":       1,
		"other_task_id": run.SuccessorTaskID,
		"relation_kind": RelationKindPreceeds,
	}, false)
	db.AssertExists(t, "task_relations", map[string]interface{}{
		"task_id":       run.SuccessorTaskID,
		"other_task_id": 1,
		"relation_kind": RelationKindFollows,
	}, false)

	assert.EqualValues(t, 1, countContinuationTasksByTitle(t, 1, "\u6d17\u8863"))
}

// TestTaskContinuation_ReplayAndDuplicateExecutionDoNotDuplicate covers event
// replay and repeated executor calls: the ledger claim and unique key make
// every re-drive a no-op once the run succeeded.
func TestTaskContinuation_ReplayAndDuplicateExecutionDoNotDuplicate(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.July, 1, 8, 30, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	rule := mustCreateContinuationRule(t, 3, "replay-\u6d17\u8863", 24*60*60)
	completeTaskViaModel(t, 3, continuationTestUser1)

	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	runID := runs[0].ID
	successorID := runs[0].SuccessorTaskID
	require.NotZero(t, successorID)

	// Replay the execution (redelivered event / retry endpoint hit again).
	require.NoError(t, ExecuteContinuationRun(runID, continuationTestUser1))
	require.NoError(t, ExecuteContinuationRun(runID, continuationTestUser1))

	// Replay the trigger recording itself with the same stored occurrence.
	s := db.NewSession()
	old := &Task{ID: 3}
	require.NoError(t, recordTaskContinuationTrigger(s, continuationTestUser1, old, continuationNow()))
	require.NoError(t, s.Commit())
	s.Close()

	runs = continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1, "replayed trigger must collapse on the unique key")
	assert.Equal(t, successorID, runs[0].SuccessorTaskID)
	assert.EqualValues(t, 1, countContinuationTasksByTitle(t, 1, "replay-\u6d17\u8863"))
}

// TestTaskContinuation_FailureStaysRetryable verifies that a successor
// creation failure leaves the run failed (never marked executed), the rule is
// untouched, and a later retry creates exactly one successor with the frozen
// due time.
func TestTaskContinuation_FailureStaysRetryable(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.August, 10, 12, 0, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	rule := mustCreateContinuationRule(t, 4, "retry-\u6d17\u8863", 3*24*60*60)
	failingCalls := withFailingContinuationCreator(t)

	completeTaskViaModel(t, 4, continuationTestUser1)

	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	run := runs[0]
	assert.Equal(t, continuationRunStatusFailed, run.Status, "failed creation must not mark the run succeeded")
	assert.Equal(t, 1, run.Attempts)
	assert.Equal(t, int64(0), run.SuccessorTaskID)
	assert.Contains(t, run.LastError, "injected successor creation failure")
	assertTimeNear(t, fixed.Add(10*time.Second), run.NextRetryAt, "first backoff")
	assert.EqualValues(t, 1, atomic.LoadInt32(failingCalls))
	assert.EqualValues(t, 0, countContinuationTasksByTitle(t, 1, "retry-\u6d17\u8863"))

	// The rule must still exist with its configured values — the failure must
	// not have disabled or consumed it.
	s := db.NewReadSession()
	storedRule, err := GetContinuationRuleByTaskID(s, 4)
	s.Close()
	require.NoError(t, err)
	assert.Equal(t, rule.ID, storedRule.ID)
	assert.Equal(t, "retry-\u6d17\u8863", storedRule.SuccessorTitle)
	assert.Equal(t, int64(3*24*60*60), storedRule.DueOffsetSeconds)

	// Recovery: restore the real creator and retry the failed run.
	continuationSuccessorCreator = createContinuationSuccessorTask
	require.NoError(t, ExecuteContinuationRun(run.ID, continuationTestUser1))

	runs = continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	run = runs[0]
	assert.Equal(t, continuationRunStatusSucceeded, run.Status)
	assert.Equal(t, 2, run.Attempts)
	assert.NotZero(t, run.SuccessorTaskID)

	successor := continuationTaskByID(t, run.SuccessorTaskID)
	assert.Equal(t, "retry-\u6d17\u8863", successor.Title)
	assertTimeNear(t, fixed.Add(3*24*time.Hour), successor.DueDate, "retried successor keeps the frozen due time")

	// A further retry after success is a no-op and must not create a second task.
	require.NoError(t, ExecuteContinuationRun(run.ID, continuationTestUser1))
	assert.EqualValues(t, 1, countContinuationTasksByTitle(t, 1, "retry-\u6d17\u8863"))
	assert.EqualValues(t, 1, atomic.LoadInt32(failingCalls), "the failing seam must not be called during the successful retry")
}

// TestTaskContinuation_SweepRetriesDueFailedRun exercises the cron sweep with
// a fixed clock: a failed run whose backoff has elapsed is picked up and succeeds.
func TestTaskContinuation_SweepRetriesDueFailedRun(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.September, 1, 9, 0, 0, 0, time.UTC)
	advance := setContinuationClock(t, fixed)

	rule := mustCreateContinuationRule(t, 5, "sweep-\u6d17\u8863", 0)
	withFailingContinuationCreator(t)

	completeTaskViaModel(t, 5, continuationTestUser1)
	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	require.Equal(t, continuationRunStatusFailed, runs[0].Status)

	// The test cleanup restores the seam; restore it explicitly for the sweep.
	continuationSuccessorCreator = createContinuationSuccessorTask

	// Before the backoff elapses the sweep must skip the run.
	ProcessDueContinuationRunsAt(fixed.Add(5 * time.Second))
	runs = continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	assert.Equal(t, continuationRunStatusFailed, runs[0].Status, "run is not due yet")

	// Advance past the 10s backoff and run the sweep.
	advance(11 * time.Second)
	ProcessDueContinuationRunsAt(continuationNow())

	runs = continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	assert.Equal(t, continuationRunStatusSucceeded, runs[0].Status)
	assert.NotZero(t, runs[0].SuccessorTaskID)
	assert.EqualValues(t, 1, countContinuationTasksByTitle(t, 1, "sweep-\u6d17\u8863"))
}

// TestTaskContinuation_RuleDeletionBehavior verifies that deleting a rule
// cancels outstanding runs while preserving succeeded history and the created
// successor tasks.
func TestTaskContinuation_RuleDeletionBehavior(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.October, 1, 9, 0, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	// A pending run for a rule that gets deleted is canceled.
	pendingRule := mustCreateContinuationRule(t, 6, "pending-chain", 3*24*60*60)
	s := db.NewSession()
	pendingRun := &TaskContinuationRun{
		RuleID:        pendingRule.ID,
		SourceTaskID:  6,
		ProjectID:     1,
		CompletionKey: continuationCompletionKeyOnce,
		Status:        continuationRunStatusPending,
		TriggeredByID: continuationTestUser1.ID,
		TriggeredAt:   fixed,
		DueAt:         fixed.Add(3 * 24 * time.Hour),
		NextRetryAt:   fixed,
	}
	_, err := s.Insert(pendingRun)
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	s.Close()

	ds := db.NewSession()
	require.NoError(t, DeleteContinuationRuleForTask(ds, 6))
	require.NoError(t, ds.Commit())
	ds.Close()

	rs := db.NewReadSession()
	_, err = GetContinuationRuleByTaskID(rs, 6)
	rs.Close()
	require.True(t, IsErrTaskContinuationRuleDoesNotExist(err), "rule row must be hard-deleted")
	runs := continuationRunsForRule(t, pendingRule.ID)
	// The rule row is gone but the ledger row remains for audit and is canceled.
	require.Len(t, runs, 1)
	assert.Equal(t, continuationRunStatusCanceled, runs[0].Status)

	// A rule with a succeeded run can be deleted; the successor stays.
	doneRule := mustCreateContinuationRule(t, 7, "done-chain", 24*60*60)
	completeTaskViaModel(t, 7, continuationTestUser1)
	runs = continuationRunsForRule(t, doneRule.ID)
	require.Len(t, runs, 1)
	require.Equal(t, continuationRunStatusSucceeded, runs[0].Status)
	successorID := runs[0].SuccessorTaskID

	ds = db.NewSession()
	require.NoError(t, DeleteContinuationRuleForTask(ds, 7))
	require.NoError(t, ds.Commit())
	ds.Close()

	successor := continuationTaskByID(t, successorID)
	assert.Equal(t, "done-chain", successor.Title, "already created successor is not removed by rule deletion")
}

// TestTaskContinuation_PermissionChangeDeniesAndRetrySucceeds verifies the
// explicit permission behavior: execution re-checks project write access with
// the acting user; a revoked/absent grant fails the run without marking it
// executed, and granting access lets a retry create the successor.
func TestTaskContinuation_PermissionChangeDeniesAndRetrySucceeds(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.November, 1, 9, 0, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	s := db.NewSession()
	project := &Project{ID: 920001, OwnerID: 1, Title: "Continuation Permission Project", Identifier: "CONT-PERM-920001"}
	insertTestProject(t, s, project)
	source := &Task{ID: 920001, ProjectID: 920001, Title: "perm source", Index: 1, CreatedByID: 1}
	_, err := s.Insert(source)
	require.NoError(t, err)
	rule := &TaskContinuationRule{
		TaskID:           920001,
		ProjectID:        920001,
		SuccessorTitle:   "perm successor",
		DueOffsetSeconds: 3 * 24 * 60 * 60,
		CreatedByID:      1,
	}
	_, err = s.Insert(rule)
	require.NoError(t, err)
	run := &TaskContinuationRun{
		RuleID:        rule.ID,
		SourceTaskID:  920001,
		ProjectID:     920001,
		CompletionKey: continuationCompletionKeyOnce,
		Status:        continuationRunStatusPending,
		TriggeredByID: continuationTestUser2.ID, // user2 has no access to this project
		TriggeredAt:   fixed,
		DueAt:         fixed.Add(3 * 24 * time.Hour),
		NextRetryAt:   fixed,
	}
	_, err = s.Insert(run)
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	s.Close()

	// Automatic-style execution with no caller uses the stored completer (user2),
	// who lacks write access → denied, run stays failed and retryable.
	err = ExecuteContinuationRun(run.ID, nil)
	require.ErrorIs(t, err, ErrGenericForbidden{})
	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	assert.Equal(t, continuationRunStatusFailed, runs[0].Status)
	assert.Equal(t, int64(0), runs[0].SuccessorTaskID)
	assert.EqualValues(t, 0, countContinuationTasksByTitle(t, 920001, "perm successor"))

	// Grant user2 write access (the permission change).
	gs := db.NewSession()
	_, err = gs.Insert(&ProjectUser{UserID: 2, ProjectID: 920001, Permission: PermissionWrite})
	require.NoError(t, err)
	require.NoError(t, gs.Commit())
	gs.Close()

	require.NoError(t, ExecuteContinuationRun(run.ID, nil))
	runs = continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1)
	assert.Equal(t, continuationRunStatusSucceeded, runs[0].Status)
	assert.NotZero(t, runs[0].SuccessorTaskID)
	successor := continuationTaskByID(t, runs[0].SuccessorTaskID)
	assert.Equal(t, "perm successor", successor.Title)
	assertTimeNear(t, fixed.Add(3*24*time.Hour), successor.DueDate, "permission-retry successor due")
}

// TestTaskContinuation_RecurringTaskCreatesOneSuccessorPerCompletion verifies
// the explicit recurring behavior: every completion iteration records its own
// run (occ-1, occ-2, ...) and creates one successor with the offset relative to
// that completion.
func TestTaskContinuation_RecurringTaskCreatesOneSuccessorPerCompletion(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.December, 1, 7, 0, 0, 0, time.UTC)
	advance := setContinuationClock(t, fixed)

	s := db.NewSession()
	source := &Task{
		Title:       "\u667e\u8863(\u5468\u671f)",
		ProjectID:   1,
		RepeatAfter: 24 * 60 * 60,
		RepeatMode:  TaskRepeatModeDefault,
	}
	require.NoError(t, source.Create(s, continuationTestUser1))
	require.NoError(t, s.Commit())
	s.Close()

	rule := mustCreateContinuationRule(t, source.ID, "\u6d17\u8863(\u5468\u671f)", 3*24*60*60)

	completeTaskViaModel(t, source.ID, continuationTestUser1)
	advance(time.Hour)
	completeTaskViaModel(t, source.ID, continuationTestUser1)

	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 2, "each recurring completion must produce its own run")
	assert.Equal(t, "occ-1", runs[0].CompletionKey)
	assert.Equal(t, "occ-2", runs[1].CompletionKey)
	require.Equal(t, continuationRunStatusSucceeded, runs[0].Status)
	require.Equal(t, continuationRunStatusSucceeded, runs[1].Status)
	assert.NotEqual(t, runs[0].SuccessorTaskID, runs[1].SuccessorTaskID)

	successor1 := continuationTaskByID(t, runs[0].SuccessorTaskID)
	successor2 := continuationTaskByID(t, runs[1].SuccessorTaskID)
	assert.Equal(t, "\u6d17\u8863(\u5468\u671f)", successor1.Title)
	assert.Equal(t, "\u6d17\u8863(\u5468\u671f)", successor2.Title)
	assertTimeNear(t, fixed.Add(3*24*time.Hour), successor1.DueDate, "first iteration due")
	assertTimeNear(t, fixed.Add(time.Hour).Add(3*24*time.Hour), successor2.DueDate, "second iteration due")
	assert.EqualValues(t, 2, countContinuationTasksByTitle(t, 1, "\u6d17\u8863(\u5468\u671f)"))

	for _, run := range runs {
		db.AssertExists(t, "task_relations", map[string]interface{}{
			"task_id":       source.ID,
			"other_task_id": run.SuccessorTaskID,
			"relation_kind": RelationKindPreceeds,
		}, false)
	}
}

// TestTaskContinuation_NoRuleKeepsLegacyFlow verifies tasks without a rule
// behave exactly as before: completion succeeds, no ledger rows, no generated
// tasks.
func TestTaskContinuation_NoRuleKeepsLegacyFlow(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	setContinuationClock(t, time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC))

	completeTaskViaModel(t, 1, continuationTestUser1)

	task := continuationTaskByID(t, 1)
	assert.True(t, task.Done, "the task itself is still completed")

	s := db.NewReadSession()
	var ruleCount int64
	ruleCount, err := s.Table("task_continuation_rules").Count()
	require.NoError(t, err)
	var runCount int64
	runCount, err = s.Table("task_continuation_runs").Count()
	require.NoError(t, err)
	s.Close()
	assert.EqualValues(t, 0, ruleCount)
	assert.EqualValues(t, 0, runCount)
}

// TestTaskContinuation_RuleValidation covers the model-level input rules.
func TestTaskContinuation_RuleValidation(t *testing.T) {
	db.LoadAndAssertFixtures(t)

	s := db.NewSession()
	defer s.Close()

	emptyTitle := &TaskContinuationRule{TaskID: 1, SuccessorTitle: "   ", DueOffsetSeconds: 0}
	err := CreateContinuationRule(s, continuationTestUser1, emptyTitle)
	require.Error(t, err)

	badOffset := &TaskContinuationRule{TaskID: 1, SuccessorTitle: "ok", DueOffsetSeconds: MaxContinuationDueOffsetSeconds + 1}
	err = CreateContinuationRule(s, continuationTestUser1, badOffset)
	var offsetErr ErrInvalidContinuationDueOffset
	require.ErrorAs(t, err, &offsetErr)

	// A valid rule for task 1 is rejected as a duplicate on a second create.
	valid := &TaskContinuationRule{TaskID: 1, SuccessorTitle: "first", DueOffsetSeconds: 3600}
	require.NoError(t, CreateContinuationRule(s, continuationTestUser1, valid))
	require.NoError(t, s.Commit())

	dup := &TaskContinuationRule{TaskID: 1, SuccessorTitle: "second", DueOffsetSeconds: 3600}
	ds := db.NewSession()
	defer ds.Close()
	err = CreateContinuationRule(ds, continuationTestUser1, dup)
	require.ErrorAs(t, err, &ErrTaskContinuationRuleAlreadyExists{})
}

// isTransientSQLiteLockError reports the shared-cache SQLite lock errors that
// the in-memory test engine returns when two writers race. Production SQLite
// uses a file DB with busy_timeout and MySQL/Postgres use row locks; the test
// clients retry these transient errors like a real client would.
func isTransientSQLiteLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

// completeOnceInNewSession runs one full completion attempt in a fresh
// transaction and flushes post-commit callbacks.
func completeOnceInNewSession(t *testing.T, taskID int64, a web.Auth) error {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	stored, err := GetTaskByIDSimple(s, taskID)
	if err != nil {
		_ = s.Rollback()
		return err
	}
	task := &stored
	task.Done = true
	if err := task.Update(s, a); err != nil {
		_ = s.Rollback()
		return err
	}
	if err := s.Commit(); err != nil {
		return err
	}
	events.DispatchPending(context.Background(), s)
	return nil
}

// TestTaskContinuation_ConcurrentCompletionsOneSuccessor is the model-layer
// dual-client race: two sessions complete the same rule-bearing task
// simultaneously; the unique (rule_id, completion_key) guard plus the
// not-done→done transition guarantee exactly one run and one successor.
// Transient SQLite shared-cache lock errors are retried by the clients, as a
// real dual-client setup would; the HTTP-level dual-client acceptance lives in
// pkg/webtests.
func TestTaskContinuation_ConcurrentCompletionsOneSuccessor(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	fixed := time.Date(2026, time.December, 3, 7, 0, 0, 0, time.UTC)
	setContinuationClock(t, fixed)

	rule := mustCreateContinuationRule(t, 8, "concurrent-\u6d17\u8863", 3*24*60*60)

	const clients = 2
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var err error
			for attempt := 0; attempt < 50; attempt++ {
				err = completeOnceInNewSession(t, 8, continuationTestUser1)
				if err == nil || !isTransientSQLiteLockError(err) {
					break
				}
				time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			}
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		require.NoErrorf(t, err, "concurrent client %d failed after retries", i)
	}

	runs := continuationRunsForRule(t, rule.ID)
	require.Len(t, runs, 1, "concurrent completions must record exactly one occurrence")
	assert.Equal(t, continuationRunStatusSucceeded, runs[0].Status)
	assert.NotZero(t, runs[0].SuccessorTaskID)
	assert.EqualValues(t, 1, countContinuationTasksByTitle(t, 1, "concurrent-\u6d17\u8863"))
}
