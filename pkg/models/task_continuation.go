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
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"code.vikunja.io/api/pkg/cron"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/user"
	"code.vikunja.io/api/pkg/web"

	"xorm.io/xorm"
)

// Task continuation rules implement the household chore loop: when a task
// carrying a rule is completed, a new successor task with a configured title
// and a relative due time is created in the same project.
//
// Reliability model:
//
//   - The completion transaction records a TaskContinuationRun ledger row with
//     a unique (rule_id, completion_key). The unique key is the hard guard
//     against concurrent completion, duplicate requests and event replay:
//     the same completion occurrence can only ever be recorded once.
//   - The successor is created after the completion commits by
//     ExecuteContinuationRun. Execution is claim-based and the successor insert
//     plus the run's success marking happen in one transaction, so a retry
//     after any failure never produces a second successor.
//   - A failed creation leaves the run in "failed" (never "succeeded"), so the
//     rule is never mistaken for executed. The hourly/minute sweep and the
//     manual retry endpoint both re-drive due runs.

const (
	// MaxContinuationDueOffsetSeconds caps the relative due offset at ten
	// years, matching MaxTaskRepeatAfterSeconds.
	MaxContinuationDueOffsetSeconds int64 = 10 * 365 * 24 * 3600

	continuationCompletionKeyOnce = "once"

	continuationRunStatusPending   = "pending"
	continuationRunStatusRunning   = "running"
	continuationRunStatusSucceeded = "succeeded"
	continuationRunStatusFailed    = "failed"
	continuationRunStatusCanceled  = "canceled"

	// continuationStaleRunningThreshold lets the sweep recover runs whose
	// executor died after claiming them.
	continuationStaleRunningThreshold = 10 * time.Minute

	// continuationSweepBatch limits one sweep pass.
	continuationSweepBatch = 100

	continuationMaxLastErrorRunes = 1000
)

// continuationNow is the clock used for every continuation timestamp. Tests
// replace it with a fixed clock; production uses time.Now.
var continuationNow = time.Now

// continuationSuccessorCreator is the insertion step of successor creation.
// It is a function variable so tests can inject a creation failure and verify
// the run stays retryable. The default is wired in init (rather than as a var
// initializer) to keep the package's initialization dependency graph acyclic:
// the default implementation sits in a call graph that loops back through the
// task update paths.
var continuationSuccessorCreator func(s *xorm.Session, run *TaskContinuationRun, rule *TaskContinuationRule, actor web.Auth) (*Task, error)

func init() {
	continuationSuccessorCreator = createContinuationSuccessorTask
}

// TaskContinuationRule is the optional completion rule attached to exactly one
// task. The successor always lives in the same project as the source task; only
// its title and its due offset are configurable.
type TaskContinuationRule struct {
	// The unique numeric id of the rule.
	ID int64 `xorm:"bigint autoincr not null unique pk" json:"id" readOnly:"true" doc:"The unique, numeric id of the continuation rule."`
	// The task the rule is attached to. One rule per task.
	TaskID int64 `xorm:"bigint not null unique" json:"task_id" readOnly:"true" doc:"The id of the task whose completion triggers the successor."`
	// The project of the source task and the generated successor. Denormalized
	// from the task at creation and kept for authorization and sweep queries.
	ProjectID int64 `xorm:"bigint not null index(idx_tcr_project)" json:"project_id" readOnly:"true" doc:"The id of the project both the source task and the successor belong to."`
	// The title of the new task created after completion.
	SuccessorTitle string `xorm:"TEXT not null" json:"successor_title" minLength:"1" maxLength:"1000" doc:"The title of the successor task created when the source task is completed."`
	// Seconds after the completion instant at which the successor is due.
	// 259200 means three days.
	DueOffsetSeconds int64 `xorm:"bigint not null default 0" json:"due_offset_seconds" doc:"The relative due time of the successor, in seconds after completion (e.g. 259200 = 3 days)."`
	// The user who configured the rule.
	CreatedByID int64 `xorm:"bigint not null" json:"-"`
	// When the rule was created.
	Created time.Time `xorm:"created not null" json:"created" readOnly:"true" doc:"When the rule was created. Set by the server."`
	// When the rule was last updated.
	Updated time.Time `xorm:"updated not null" json:"updated" readOnly:"true" doc:"When the rule was last updated. Set by the server."`
}

// TableName returns the table name for continuation rules.
func (*TaskContinuationRule) TableName() string {
	return "task_continuation_rules"
}

// TaskContinuationRun is the execution ledger for one completion occurrence
// of a rule. A non-repeating task has a single run keyed "once"; a repeating
// task gets one run per completed iteration with an ordinal key.
type TaskContinuationRun struct {
	// The unique numeric id of the run.
	ID int64 `xorm:"bigint autoincr not null unique pk" json:"id" readOnly:"true" doc:"The unique, numeric id of the continuation run."`
	// The rule that produced this run.
	RuleID int64 `xorm:"bigint not null unique(uq_tcr_run_rule_key) index(idx_tcr_run_rule)" json:"rule_id" readOnly:"true" doc:"The id of the continuation rule."`
	// The completed source task.
	SourceTaskID int64 `xorm:"bigint not null index(idx_tcr_run_source)" json:"source_task_id" readOnly:"true" doc:"The id of the completed source task."`
	// The project the successor is created in.
	ProjectID int64 `xorm:"bigint not null index(idx_tcr_run_project)" json:"project_id" readOnly:"true" doc:"The project the successor belongs to."`
	// Stable idempotency key for the completion occurrence within the rule.
	CompletionKey string `xorm:"varchar(191) not null unique(uq_tcr_run_rule_key)" json:"completion_key" readOnly:"true" doc:"Idempotency key identifying the completion occurrence (\"once\" for a one-shot task, an ordinal for recurring tasks)."`
	// pending → running → succeeded; failed is retryable; canceled means the
	// rule or source task went away before success.
	Status string `xorm:"varchar(20) not null default 'pending' index(idx_tcr_run_sweep)" json:"status" readOnly:"true" doc:"Execution state: pending, running, succeeded, failed or canceled."`
	// Number of execution attempts made by the claim path.
	Attempts int `xorm:"int not null default 0" json:"attempts" readOnly:"true" doc:"How many times successor creation has been attempted."`
	// The generated successor task once creation succeeded. This is the
	// traceability link from the ledger to the new task.
	SuccessorTaskID int64 `xorm:"bigint not null default 0" json:"successor_task_id" readOnly:"true" doc:"The id of the created successor task, or 0 until success."`
	// The user whose completion triggered the run. Used as the creation actor
	// for automatic retries; 0 for non-user (link-share) completions, in
	// which case the project owner acts.
	TriggeredByID int64 `xorm:"bigint not null default 0" json:"triggered_by_id" readOnly:"true" doc:"The id of the user who completed the source task."`
	// The completion instant used as the offset base.
	TriggeredAt time.Time `xorm:"DATETIME not null" json:"triggered_at" readOnly:"true" doc:"When the completion was recorded."`
	// The absolute due time computed as TriggeredAt + DueOffsetSeconds. It is
	// frozen at trigger time so retries never shift the promised due date.
	DueAt time.Time `xorm:"DATETIME null" json:"due_at" readOnly:"true" doc:"The absolute due time assigned to the successor."`
	// The last creation error, truncated for display. Empty after success.
	LastError string `xorm:"text null" json:"last_error,omitempty" readOnly:"true" doc:"The error from the most recent failed attempt."`
	// Earliest time the sweep may retry a failed run.
	NextRetryAt time.Time `xorm:"DATETIME null index(idx_tcr_run_sweep)" json:"next_retry_at,omitempty" readOnly:"true" doc:"When the next automatic retry is due."`
	// When the run row was created.
	Created time.Time `xorm:"created not null" json:"created" readOnly:"true" doc:"When the run was recorded."`
	// When the run row was last updated.
	Updated time.Time `xorm:"updated not null" json:"updated" readOnly:"true" doc:"When the run was last updated."`
}

// TableName returns the table name for continuation runs.
func (*TaskContinuationRun) TableName() string {
	return "task_continuation_runs"
}

// ErrTaskContinuationRuleDoesNotExist is returned when a task has no rule.
type ErrTaskContinuationRuleDoesNotExist struct {
	TaskID int64
}

// IsErrTaskContinuationRuleDoesNotExist reports whether err is a missing rule.
func IsErrTaskContinuationRuleDoesNotExist(err error) bool {
	var target ErrTaskContinuationRuleDoesNotExist
	return errors.As(err, &target)
}

func (err ErrTaskContinuationRuleDoesNotExist) Error() string {
	return fmt.Sprintf("The task continuation rule does not exist. [Task ID: %d]", err.TaskID)
}

// ErrCodeTaskContinuationRuleDoesNotExist is the domain error code.
const ErrCodeTaskContinuationRuleDoesNotExist = 20001

// HTTPError maps the missing-rule error to 404.
func (err ErrTaskContinuationRuleDoesNotExist) HTTPError() web.HTTPError {
	return web.HTTPError{HTTPCode: 404, Code: ErrCodeTaskContinuationRuleDoesNotExist, Message: "This task has no completion continuation rule"}
}

// ErrTaskContinuationRuleAlreadyExists is returned when a rule is created for a
// task that already has one.
type ErrTaskContinuationRuleAlreadyExists struct {
	TaskID int64
}

func (err ErrTaskContinuationRuleAlreadyExists) Error() string {
	return fmt.Sprintf("A continuation rule already exists for task %d.", err.TaskID)
}

// ErrCodeTaskContinuationRuleAlreadyExists is the domain error code.
const ErrCodeTaskContinuationRuleAlreadyExists = 20002

// HTTPError maps the duplicate-rule error to 409.
func (err ErrTaskContinuationRuleAlreadyExists) HTTPError() web.HTTPError {
	return web.HTTPError{HTTPCode: 409, Code: ErrCodeTaskContinuationRuleAlreadyExists, Message: "This task already has a continuation rule"}
}

// ErrTaskContinuationRunDoesNotExist is returned for an unknown run id.
type ErrTaskContinuationRunDoesNotExist struct {
	RunID int64
}

// IsErrTaskContinuationRunDoesNotExist reports whether err is a missing run.
func IsErrTaskContinuationRunDoesNotExist(err error) bool {
	var target ErrTaskContinuationRunDoesNotExist
	return errors.As(err, &target)
}

func (err ErrTaskContinuationRunDoesNotExist) Error() string {
	return fmt.Sprintf("The task continuation run does not exist. [ID: %d]", err.RunID)
}

// ErrCodeTaskContinuationRunDoesNotExist is the domain error code.
const ErrCodeTaskContinuationRunDoesNotExist = 20003

// HTTPError maps the missing-run error to 404.
func (err ErrTaskContinuationRunDoesNotExist) HTTPError() web.HTTPError {
	return web.HTTPError{HTTPCode: 404, Code: ErrCodeTaskContinuationRunDoesNotExist, Message: "This continuation run does not exist"}
}

// ErrInvalidContinuationDueOffset is returned for an out-of-range offset.
type ErrInvalidContinuationDueOffset struct {
	Offset int64
}

func (err ErrInvalidContinuationDueOffset) Error() string {
	return fmt.Sprintf("The continuation due offset %d seconds is invalid (must be between 0 and %d).", err.Offset, MaxContinuationDueOffsetSeconds)
}

// ErrCodeInvalidContinuationDueOffset is the domain error code.
const ErrCodeInvalidContinuationDueOffset = 20004

// HTTPError maps the invalid offset to 422.
func (err ErrInvalidContinuationDueOffset) HTTPError() web.HTTPError {
	return web.HTTPError{HTTPCode: 422, Code: ErrCodeInvalidContinuationDueOffset, Message: "The relative due time must be between 0 and ten years in seconds."}
}

// validateContinuationRule enforces the model-level rule shape. The API boundary
// also declares Huma validation tags; this covers internal callers.
func validateContinuationRule(r *TaskContinuationRule) error {
	if strings.TrimSpace(r.SuccessorTitle) == "" {
		return InvalidFieldErrorWithMessage([]string{"successor_title"}, "The successor title must not be empty.")
	}
	if utf8.RuneCountInString(r.SuccessorTitle) > MaxTaskTitleLength {
		return InvalidFieldErrorWithMessage([]string{"successor_title"},
			fmt.Sprintf("The successor title may be at most %d characters long.", MaxTaskTitleLength))
	}
	if r.DueOffsetSeconds < 0 || r.DueOffsetSeconds > MaxContinuationDueOffsetSeconds {
		return ErrInvalidContinuationDueOffset{Offset: r.DueOffsetSeconds}
	}
	return nil
}

// continuationRuleTask loads the source task the rule is attached to.
func continuationRuleTask(s *xorm.Session, taskID int64) (*Task, error) {
	if taskID < 1 {
		return nil, ErrTaskDoesNotExist{ID: taskID}
	}
	task, err := GetTaskSimple(s, &Task{ID: taskID})
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// CanRead reports whether a may read the rule: read access to its task's project.
func (r *TaskContinuationRule) CanRead(s *xorm.Session, a web.Auth) (bool, int, error) {
	task, err := continuationRuleTask(s, r.TaskID)
	if err != nil {
		return false, 0, err
	}
	return (&Project{ID: task.ProjectID}).CanRead(s, a)
}

// CanWrite reports whether a may create/update/delete the rule: write access to
// its task's project.
func (r *TaskContinuationRule) CanWrite(s *xorm.Session, a web.Auth) (bool, error) {
	task, err := continuationRuleTask(s, r.TaskID)
	if err != nil {
		return false, err
	}
	return (&Project{ID: task.ProjectID}).CanWrite(s, a)
}

// CanRetry reports whether a may manually retry a run: write access to the
// run's project.
func (r *TaskContinuationRun) CanRetry(s *xorm.Session, a web.Auth) (bool, error) {
	run, err := GetTaskContinuationRunByID(s, r.ID)
	if err != nil {
		return false, err
	}
	return (&Project{ID: run.ProjectID}).CanWrite(s, a)
}

// GetContinuationRuleByTaskID returns the rule attached to taskID or
// ErrTaskContinuationRuleDoesNotExist.
func GetContinuationRuleByTaskID(s *xorm.Session, taskID int64) (*TaskContinuationRule, error) {
	rule := &TaskContinuationRule{}
	has, err := s.Where("task_id = ?", taskID).Get(rule)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrTaskContinuationRuleDoesNotExist{TaskID: taskID}
	}
	return rule, nil
}

// GetContinuationRuleByID returns a rule by its primary key.
func GetContinuationRuleByID(s *xorm.Session, id int64) (*TaskContinuationRule, error) {
	rule := &TaskContinuationRule{}
	has, err := s.ID(id).Get(rule)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrTaskContinuationRuleDoesNotExist{TaskID: 0}
	}
	return rule, nil
}

// GetTaskContinuationRunByID returns a run by its primary key.
func GetTaskContinuationRunByID(s *xorm.Session, id int64) (*TaskContinuationRun, error) {
	run := &TaskContinuationRun{}
	has, err := s.ID(id).Get(run)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrTaskContinuationRunDoesNotExist{RunID: id}
	}
	return run, nil
}

// CreateContinuationRule validates and inserts a new rule for r.TaskID. The
// project is taken from the stored task so clients cannot target another
// project. Permission checks are the caller's responsibility (the v2 handler
// calls CanWrite first, matching the CRUD pipeline).
func CreateContinuationRule(s *xorm.Session, a web.Auth, r *TaskContinuationRule) error {
	if err := validateContinuationRule(r); err != nil {
		return err
	}
	task, err := continuationRuleTask(s, r.TaskID)
	if err != nil {
		return err
	}
	r.ProjectID = task.ProjectID

	if _, err := GetContinuationRuleByTaskID(s, r.TaskID); err == nil {
		return ErrTaskContinuationRuleAlreadyExists{TaskID: r.TaskID}
	} else if !IsErrTaskContinuationRuleDoesNotExist(err) {
		return err
	}

	r.ID = 0
	r.CreatedByID = continuationAuthUserID(a)
	if _, err := s.Insert(r); err != nil {
		if isContinuationUniqueViolation(err) {
			return ErrTaskContinuationRuleAlreadyExists{TaskID: r.TaskID}
		}
		return err
	}
	return nil
}

// UpdateContinuationRule updates the configurable fields of the existing rule
// for r.TaskID. The rule identity and project are never changed by an update.
func UpdateContinuationRule(s *xorm.Session, r *TaskContinuationRule) error {
	if err := validateContinuationRule(r); err != nil {
		return err
	}
	existing, err := GetContinuationRuleByTaskID(s, r.TaskID)
	if err != nil {
		return err
	}
	r.ID = existing.ID
	r.ProjectID = existing.ProjectID
	_, err = s.ID(r.ID).
		Cols("successor_title", "due_offset_seconds", "updated").
		Update(r)
	return err
}

// DeleteContinuationRuleForTask hard-deletes the rule attached to taskID and
// cancels every run that has not yet succeeded. Succeeded runs and the tasks
// they created are historical trace and are left untouched.
func DeleteContinuationRuleForTask(s *xorm.Session, taskID int64) error {
	rule, err := GetContinuationRuleByTaskID(s, taskID)
	if err != nil {
		return err
	}
	if _, err := s.ID(rule.ID).Delete(&TaskContinuationRule{}); err != nil {
		return err
	}
	_, err = s.Where("rule_id = ? AND status IN (?, ?)", rule.ID,
		continuationRunStatusPending, continuationRunStatusFailed).
		Cols("status", "updated").
		Update(&TaskContinuationRun{Status: continuationRunStatusCanceled, Updated: continuationNow()})
	if err != nil {
		return err
	}
	// Runs claimed by a live executor are canceled too; the executor's
	// success write is guarded by the claim and the rule lookup, so a late
	// success cannot resurrect a deleted rule's chain.
	_, err = s.Where("rule_id = ? AND status = ?", rule.ID, continuationRunStatusRunning).
		Cols("status", "updated").
		Update(&TaskContinuationRun{Status: continuationRunStatusCanceled, Updated: continuationNow()})
	return err
}

// ListContinuationRunsByRule returns the runs of a rule newest-first with a
// total count for pagination.
func ListContinuationRunsByRule(s *xorm.Session, ruleID, page, perPage int64) ([]*TaskContinuationRun, int64, error) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 50
	}
	runs := []*TaskContinuationRun{}
	total, err := s.Where("rule_id = ?", ruleID).Count(&TaskContinuationRun{})
	if err != nil {
		return nil, 0, err
	}
	err = s.Where("rule_id = ?", ruleID).
		OrderBy("id DESC").
		Limit(int(perPage), int((page-1)*perPage)).
		Find(&runs)
	if err != nil {
		return nil, 0, err
	}
	return runs, total, nil
}

// continuationAuthUserID returns the numeric user id behind an auth, or 0 for
// non-user principals such as link shares.
func continuationAuthUserID(a web.Auth) int64 {
	if u, ok := a.(*user.User); ok && u != nil {
		return u.ID
	}
	return 0
}

// isContinuationUniqueViolation reports whether err is a unique-index
// violation on one of the continuation tables across SQLite, MySQL and
// PostgreSQL.
func isContinuationUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return db.IsUniqueConstraintError(err, "task_continuation_runs") ||
		db.IsUniqueConstraintError(err, "uq_tcr_run_rule_key") ||
		db.IsUniqueConstraintError(err, "task_continuation_rules")
}

// recordTaskContinuationTrigger records the ledger row for a completion
// transition and queues the post-commit successor execution. It is called
// inside the completing transaction, so the run commits atomically with the
// task completion. A duplicate completion occurrence collapses to the
// existing run via the unique key and is otherwise a no-op.
func recordTaskContinuationTrigger(s *xorm.Session, a web.Auth, oldTask *Task, now time.Time) error {
	rule, err := GetContinuationRuleByTaskID(s, oldTask.ID)
	if err != nil {
		if IsErrTaskContinuationRuleDoesNotExist(err) {
			// No rule configured: the task keeps the legacy flow.
			return nil
		}
		return err
	}

	key := continuationCompletionKeyOnce
	if oldTask.isRepeating() {
		// Each completed iteration gets its own ordinal key. The unique
		// (rule_id, completion_key) index is the backstop if two racing
		// completions compute the same ordinal.
		count, err := s.Where("rule_id = ?", rule.ID).Count(&TaskContinuationRun{})
		if err != nil {
			return err
		}
		key = fmt.Sprintf("occ-%d", count+1)
	}

	run := &TaskContinuationRun{
		RuleID:        rule.ID,
		SourceTaskID:  oldTask.ID,
		ProjectID:     rule.ProjectID,
		CompletionKey: key,
		Status:        continuationRunStatusPending,
		Attempts:      0,
		TriggeredByID: continuationAuthUserID(a),
		TriggeredAt:   now,
		DueAt:         now.Add(time.Duration(rule.DueOffsetSeconds) * time.Second),
		NextRetryAt:   now,
	}

	if _, err := s.Insert(run); err != nil {
		if !isContinuationUniqueViolation(err) {
			return err
		}
		// Concurrent/duplicate completion already recorded this occurrence;
		// the owning request's post-commit callback (or the sweep) drives it.
		return nil
	}

	// Run the creation after the surrounding transaction commits. The callback
	// is dropped by the handler pipeline on rollback together with the queued
	// events. Errors are contained inside ExecuteContinuationRun (the run is
	// persisted failed and retried); a returned error is only logged.
	events.OnCommit(s, func() error {
		return ExecuteContinuationRun(run.ID, a)
	})
	return nil
}

// recordKanbanCompletionContinuation is the kanban drag-to-done entry point:
// it records the same trigger as the task update path when a task is moved
// into a done bucket.
func recordKanbanCompletionContinuation(s *xorm.Session, a web.Auth, oldTask *Task, completedToDone bool) error {
	if !completedToDone {
		return nil
	}
	return recordTaskContinuationTrigger(s, a, oldTask, continuationNow())
}

// createContinuationSuccessorTask builds and inserts the successor through the
// standard task creation pipeline so indexes, buckets, identifiers,
// subscriptions and task-created events all behave like a user-created task.
func createContinuationSuccessorTask(s *xorm.Session, run *TaskContinuationRun, rule *TaskContinuationRule, actor web.Auth) (*Task, error) {
	successor := &Task{
		Title:       rule.SuccessorTitle,
		ProjectID:   rule.ProjectID,
		DueDate:     run.DueAt,
		Done:        false,
		PercentDone: 0,
	}
	if err := createTask(s, successor, actor, true, true); err != nil {
		return nil, err
	}
	return successor, nil
}

// continuationActor resolves the auth used to create the successor: an explicit
// caller (manual retry / the completing request) wins; automatic retries use the
// original completer when known and otherwise the project owner.
func continuationActor(s *xorm.Session, run *TaskContinuationRun, override web.Auth) (web.Auth, error) {
	if override != nil {
		return override, nil
	}
	if run.TriggeredByID > 0 {
		return &user.User{ID: run.TriggeredByID}, nil
	}
	project, err := GetProjectSimpleByID(s, run.ProjectID)
	if err != nil {
		return nil, err
	}
	return &user.User{ID: project.OwnerID}, nil
}

// continuationBackoff returns the retry delay after the given attempt count
// (attempts is 1-based after the first claim).
func continuationBackoff(attempts int) time.Duration {
	d := time.Duration(attempts) * 10 * time.Second
	const maxBackoff = 30 * time.Minute
	if d > maxBackoff || d < 0 {
		return maxBackoff
	}
	return d
}

func truncateContinuationError(msg string) string {
	runes := []rune(msg)
	if len(runes) > continuationMaxLastErrorRunes {
		return string(runes[:continuationMaxLastErrorRunes])
	}
	return msg
}

// ExecuteContinuationRun drives one run to its terminal state. It is safe to
// call concurrently, from an event replay, from the retry endpoint or the
// sweep: the claim transition makes exactly one caller perform the creation.
// On failure the run is persisted as failed with a backoff; the rule itself is
// never marked executed. The post-commit event flush uses a background context
// because this function is also invoked from an events.OnCommit callback whose
// signature carries no request context, and from the cron sweep.
func ExecuteContinuationRun(runID int64, caller web.Auth) error {
	now := continuationNow()

	claimSession := db.NewSession()
	run := &TaskContinuationRun{}
	has, err := claimSession.ID(runID).Get(run)
	if err != nil {
		_ = claimSession.Close()
		return err
	}
	if !has {
		_ = claimSession.Close()
		return ErrTaskContinuationRunDoesNotExist{RunID: runID}
	}

	// Claim only due, unfinished runs. The conditional UPDATE is the
	// serialization point across processes and retries.
	claimed := &TaskContinuationRun{
		Status:   continuationRunStatusRunning,
		Attempts: run.Attempts + 1,
		Updated:  now,
	}
	affected, err := claimSession.ID(runID).
		Where("status = ? OR status = ?", continuationRunStatusPending, continuationRunStatusFailed).
		Cols("status", "attempts", "updated").
		Update(claimed)
	if err != nil {
		_ = claimSession.Rollback()
		_ = claimSession.Close()
		return err
	}
	if err := claimSession.Commit(); err != nil {
		_ = claimSession.Close()
		return err
	}
	_ = claimSession.Close()

	if affected == 0 {
		// Another executor owns it, or it already reached a terminal state.
		return nil
	}
	run.Status = continuationRunStatusRunning
	run.Attempts = claimed.Attempts

	execSession := db.NewSession()
	defer func() {
		_ = execSession.Close()
	}()

	fail := func(cause error) error {
		_ = execSession.Rollback()
		events.CleanupPending(execSession)
		recordContinuationRunFailure(runID, run.Attempts, cause, continuationNow())
		return cause
	}

	rule, err := GetContinuationRuleByID(execSession, run.RuleID)
	if err != nil {
		if IsErrTaskContinuationRuleDoesNotExist(err) {
			return cancelContinuationRun(execSession, runID)
		}
		return fail(err)
	}

	// The source task must still exist (soft-deleted tasks are filtered by the
	// xorm deleted tag). A removed source means the chain has no origin.
	if _, err := GetTaskSimple(execSession, &Task{ID: run.SourceTaskID}); err != nil {
		if IsErrTaskDoesNotExist(err) {
			return cancelContinuationRun(execSession, runID)
		}
		return fail(err)
	}

	actor, err := continuationActor(execSession, run, caller)
	if err != nil {
		return fail(err)
	}

	// Re-evaluate project permissions at execution time. A permission revoke
	// (or an archived/forbidden project) denies creation here; the run stays
	// failed and retryable instead of being marked succeeded.
	canWrite, err := (&Project{ID: run.ProjectID}).CanWrite(execSession, actor)
	if err != nil {
		return fail(err)
	}
	if !canWrite {
		return fail(ErrGenericForbidden{})
	}

	successor, err := continuationSuccessorCreator(execSession, run, rule, actor)
	if err != nil {
		return fail(err)
	}

	// Traceability: an automatic "precedes" relation from the completed source
	// to the generated next round shows up in the existing related-tasks UI
	// (the inverse "follows" row is created by the relation helper). The ledger
	// row additionally carries both ids.
	relation := &TaskRelation{
		TaskID:       run.SourceTaskID,
		OtherTaskID:  successor.ID,
		RelationKind: RelationKindPreceeds,
	}
	if err := relation.create(execSession, actor, false); err != nil && !IsErrRelationAlreadyExists(err) {
		return fail(err)
	}

	run.Status = continuationRunStatusSucceeded
	run.SuccessorTaskID = successor.ID
	run.LastError = ""
	run.Updated = continuationNow()
	if _, err := execSession.ID(runID).
		Cols("status", "successor_task_id", "last_error", "updated").
		Update(run); err != nil {
		return fail(err)
	}

	if err := execSession.Commit(); err != nil {
		return fail(err)
	}
	events.DispatchPending(context.Background(), execSession)
	return nil
}

// cancelContinuationRun marks a run canceled in the given session and commits.
func cancelContinuationRun(s *xorm.Session, runID int64) error {
	run := &TaskContinuationRun{Status: continuationRunStatusCanceled, Updated: continuationNow()}
	if _, err := s.ID(runID).Cols("status", "updated").Update(run); err != nil {
		_ = s.Rollback()
		return err
	}
	if err := s.Commit(); err != nil {
		return err
	}
	events.CleanupPending(s)
	return nil
}

// recordContinuationRunFailure persists the failed state and backoff outside
// the rolled-back execution transaction.
func recordContinuationRunFailure(runID int64, attempts int, cause error, now time.Time) {
	s := db.NewSession()
	defer s.Close()

	run, err := GetTaskContinuationRunByID(s, runID)
	if err != nil {
		log.Errorf("Could not load continuation run %d after failure: %s", runID, err)
		return
	}
	run.Status = continuationRunStatusFailed
	run.LastError = truncateContinuationError(cause.Error())
	run.NextRetryAt = now.Add(continuationBackoff(attempts))
	run.Updated = now
	if _, err := s.ID(runID).
		Cols("status", "last_error", "next_retry_at", "updated").
		Update(run); err != nil {
		_ = s.Rollback()
		log.Errorf("Could not persist failure for continuation run %d: %s", runID, err)
		return
	}
	if err := s.Commit(); err != nil {
		log.Errorf("Could not commit continuation run failure %d: %s", runID, err)
	}
}

// ProcessDueContinuationRunsAt drives every due run (pending/failed with
// next_retry_at reached, plus stale running claims). It is the cron entry and
// is also called by tests with a fixed clock.
func ProcessDueContinuationRunsAt(now time.Time) {
	s := db.NewSession()
	runs := []*TaskContinuationRun{}
	err := s.Where(
		"status IN (?, ?) AND next_retry_at <= ?",
		continuationRunStatusPending, continuationRunStatusFailed, now,
	).
		Or(
			"status = ? AND updated < ?",
			continuationRunStatusRunning, now.Add(-continuationStaleRunningThreshold),
		).
		OrderBy("id ASC").
		Limit(continuationSweepBatch).
		Find(&runs)
	_ = s.Close()
	if err != nil {
		log.Errorf("Could not list due continuation runs: %s", err)
		return
	}

	for _, run := range runs {
		if err := ExecuteContinuationRun(run.ID, nil); err != nil {
			log.Errorf("Could not execute continuation run %d: %s", run.ID, err)
		}
	}
}

// RegisterTaskContinuationCron registers the periodic retry sweep. Runs that
// failed synchronously are retried within a minute; the manual retry endpoint
// is the immediate path.
func RegisterTaskContinuationCron() {
	err := cron.Schedule("* * * * *", func() {
		ProcessDueContinuationRunsAt(time.Now())
	})
	if err != nil {
		log.Errorf("Could not register task continuation cron: %s", err.Error())
	}
}
