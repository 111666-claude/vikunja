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
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"
	"code.vikunja.io/api/pkg/utils"
	"code.vikunja.io/api/pkg/web"

	"github.com/google/uuid"
	"xorm.io/xorm"
)

// Lease duration bounds. A claim or renewal without an explicit duration gets
// DefaultTaskLeaseDuration; anything outside [Min, Max] is rejected at the
// validation layer before reaching these functions.
const (
	DefaultTaskLeaseDuration = 30 * time.Minute
	MinTaskLeaseDuration     = 30 * time.Second
	MaxTaskLeaseDuration     = 24 * time.Hour
)

// taskLeaseUniqueKey identifies the unique violation on task_leases.task_id
// across all dialects via db.IsUniqueConstraintError: SQLite's error text is
// "UNIQUE constraint failed: task_leases.task_id", while MySQL/Postgres name
// the index xorm generates (UQE_task_leases_task_lease). The column spelling
// appears in every one of those strings.
const taskLeaseUniqueKey = "task_leases.task_id"

// TaskLease is the stored lease row: at most one per task. The token is an
// opaque secret and only ever leaves the server in the response of the
// successful claim/renewal that owns it — never on reads.
type TaskLease struct {
	// The id of the task this lease is held on.
	TaskID int64 `xorm:"bigint not null pk unique(task_lease)" json:"task_id" doc:"The numeric id of the leased task."`
	// Opaque, random token proving the caller owns the lease.
	Token string `xorm:"varchar(64) not null" json:"-"`
	// The id of the user holding the lease.
	LeasedByID int64 `xorm:"bigint not null" json:"leased_by_id"`
	// When the lease was acquired.
	Leased time.Time `xorm:"created not null" json:"leased"`
	// When the lease expires and the task can be claimed again.
	ExpiresAt time.Time `xorm:"DATETIME not null index 'expires_at'" json:"expires_at"`

	web.CRUDable    `xorm:"-" json:"-"`
	web.Permissions `xorm:"-" json:"-"`
}

// TableName returns the table name for task leases.
func (*TaskLease) TableName() string {
	return "task_leases"
}

// TaskLeaseView is the wire representation of a lease. It deliberately has no
// token field: lease metadata is readable by anyone who can read the task,
// while the token stays known only to the holder.
type TaskLeaseView struct {
	TaskID     int64     `json:"task_id" doc:"The numeric id of the leased task."`
	Token      string    `json:"token,omitempty" doc:"Opaque lease token. Only present on the claim/renewal response of the lease holder; never returned by a lease read."`
	LeasedByID int64     `json:"leased_by_id" doc:"The id of the user holding the lease."`
	Leased     time.Time `json:"leased" doc:"When the lease was acquired."`
	ExpiresAt  time.Time `json:"expires_at" doc:"When the lease expires; after this instant the task can be claimed again."`
}

func (l *TaskLease) view(includeToken bool) *TaskLeaseView {
	v := &TaskLeaseView{
		TaskID:     l.TaskID,
		LeasedByID: l.LeasedByID,
		Leased:     l.Leased,
		ExpiresAt:  l.ExpiresAt,
	}
	if includeToken {
		v.Token = l.Token
	}
	return v
}

// CanRead reports whether the auth may read the task's lease. Lease reads
// follow task read permission, including inherited project and share access.
func (l *TaskLease) CanRead(s *xorm.Session, a web.Auth) (bool, int, error) {
	t := &Task{ID: l.TaskID}
	return t.CanRead(s, a)
}

// CanWrite reports whether the auth may claim, renew or release the task's
// lease. Lease writes follow task write permission (write access to the
// task's project); the token is checked separately in the renew/release flow.
func (l *TaskLease) CanWrite(s *xorm.Session, a web.Auth) (bool, error) {
	t := &Task{ID: l.TaskID}
	return t.CanUpdate(s, a)
}

// NormalizeTaskLeaseDuration applies the default and bounds to a caller-
// supplied duration. A zero duration means "use the default"; a duration
// outside [MinTaskLeaseDuration, MaxTaskLeaseDuration] is an invalid-field
// validation error (422 at the HTTP boundary).
func NormalizeTaskLeaseDuration(d time.Duration) (time.Duration, error) {
	if d == 0 {
		return DefaultTaskLeaseDuration, nil
	}
	if d < MinTaskLeaseDuration || d > MaxTaskLeaseDuration {
		return 0, InvalidFieldErrorWithMessage([]string{"duration_seconds"},
			"The lease duration must be between 30 seconds and 24 hours.")
	}
	return d, nil
}

// leaseNow is the single source of "now" for lease logic, normalised to UTC.
// UTC matters for the raw-SQL expiry comparison: xorm stores DATETIME values
// as strings carrying their zone, so comparing a local-zone literal against a
// stored UTC literal misorders instants (e.g. "12:00 +0800" vs "04:00 +0000",
// the same instant, would not compare equal). Keeping every value in UTC makes
// the lexical and the chronological order agree on all supported dialects.
func leaseNow() time.Time {
	return utils.Now().UTC()
}

// getActiveTaskLease returns the lease row if one exists and has not expired
// against the controllable clock. A missing or expired row yields
// ErrTaskLeaseDoesNotExist.
func getActiveTaskLease(s *xorm.Session, taskID int64) (*TaskLease, error) {
	l := &TaskLease{}
	has, err := s.ID(taskID).Get(l)
	if err != nil {
		return nil, err
	}
	if !has || !l.ExpiresAt.After(leaseNow()) {
		return nil, ErrTaskLeaseDoesNotExist{TaskID: taskID}
	}
	return l, nil
}

// taskLeaseConflictOr maps a failed claim insert onto the identifiable
// ErrTaskLeaseHeld by reading back the winning lease.
//
// The read-back cannot run on the claim session: after a unique violation the
// transaction is poisoned on PostgreSQL (every later statement fails until
// rollback), and on SQLite's shared-cache test engine the still-open write
// transaction holds a lock that makes any concurrent read fail with
// "database table is locked". Both go away once the claim transaction is
// rolled back, which also releases its locks without losing anything — the
// failed insert wrote nothing. A fresh autocommit session then reads the
// winner (which a competing claimant commits before or races to commit just
// ahead). Reads are retried briefly to cover that commit gap. If no lease
// becomes visible — it expired and was removed in the meantime — the original
// unique error wins so the caller retries rather than receiving a misleading
// conflict.
func taskLeaseConflictOr(s *xorm.Session, taskID int64, uniqueErr error) error {
	_ = s.Rollback()

	const (
		attempts = 20
		delay    = 25 * time.Millisecond
	)
	for range attempts {
		read := db.NewAutocommitSession()
		active, err := getActiveTaskLease(read, taskID)
		_ = read.Close()
		if err == nil {
			return ErrTaskLeaseHeld{
				TaskLeaseConflictDetails: TaskLeaseConflictDetails{
					TaskID:     active.TaskID,
					LeasedByID: active.LeasedByID,
					ExpiresAt:  active.ExpiresAt,
				},
			}
		}
		time.Sleep(delay)
	}
	return uniqueErr
}

// AcquireTaskLease atomically claims the task for the authenticated user.
//
// Cross-instance safety comes from the unique primary key on task_leases
// inside one transaction: a competing claimant blocks on that key and its
// insert fails, after which the still-active row is read back and returned as
// an ErrTaskLeaseHeld carrying the holder and expiry. An expired row is
// deleted first, so expiry always allows reclaiming. Link shares cannot hold
// leases.
func AcquireTaskLease(s *xorm.Session, taskID int64, duration time.Duration, a web.Auth) (*TaskLeaseView, error) {
	u, err := user.GetFromAuth(a)
	if err != nil {
		return nil, err
	}

	// Permission lives on the model, not the route handler: every caller —
	// HTTP, integrations, migrations — gets the same task write check.
	perm := &TaskLease{TaskID: taskID}
	can, err := perm.CanWrite(s, a)
	if err != nil {
		return nil, err
	}
	if !can {
		return nil, ErrGenericForbidden{}
	}

	duration, err = NormalizeTaskLeaseDuration(duration)
	if err != nil {
		return nil, err
	}

	now := leaseNow()

	// Remove an expired lease first. On MySQL/Postgres the row lock taken here
	// serialises concurrent claims; on SQLite the write transaction serialises
	// them. Either way, at most one subsequent insert can win.
	if _, err := s.Where("task_id = ? AND expires_at <= ?", taskID, now).Delete(&TaskLease{}); err != nil {
		return nil, err
	}

	lease := &TaskLease{
		TaskID:     taskID,
		Token:      uuid.NewString(),
		LeasedByID: u.ID,
		ExpiresAt:  now.Add(duration),
	}
	if _, err = s.Insert(lease); err != nil {
		if db.IsUniqueConstraintError(err, taskLeaseUniqueKey) {
			return nil, taskLeaseConflictOr(s, taskID, err)
		}
		return nil, err
	}

	// Re-read so the xorm-managed `leased` timestamp is populated (and, for the
	// deleted-then-reinserted path, reflects this claim rather than the old row).
	created, err := getActiveTaskLease(s, taskID)
	if err != nil {
		return nil, err
	}
	created.Token = lease.Token
	return created.view(true), nil
}

// GetTaskLeaseView returns the active lease without its secret token. A
// missing or expired lease is ErrTaskLeaseDoesNotExist.
func GetTaskLeaseView(s *xorm.Session, taskID int64, a web.Auth) (*TaskLeaseView, error) {
	lease := &TaskLease{TaskID: taskID}
	can, _, err := lease.CanRead(s, a)
	if err != nil {
		return nil, err
	}
	if !can {
		return nil, ErrGenericForbidden{}
	}
	active, err := getActiveTaskLease(s, taskID)
	if err != nil {
		return nil, err
	}
	return active.view(false), nil
}

// RenewTaskLease extends the active lease held by the token's owner. A
// duration of zero re-applies the default. A wrong token on an active lease
// is ErrTaskLeaseTokenMismatch (409); a missing or expired lease is
// ErrTaskLeaseDoesNotExist (404).
func RenewTaskLease(s *xorm.Session, taskID int64, token string, duration time.Duration, a web.Auth) (*TaskLeaseView, error) {
	if _, err := user.GetFromAuth(a); err != nil {
		return nil, err
	}

	lease := &TaskLease{TaskID: taskID}
	can, err := lease.CanWrite(s, a)
	if err != nil {
		return nil, err
	}
	if !can {
		return nil, ErrGenericForbidden{}
	}

	duration, err = NormalizeTaskLeaseDuration(duration)
	if err != nil {
		return nil, err
	}

	active, err := getActiveTaskLease(s, taskID)
	if err != nil {
		return nil, err
	}
	if active.Token != token {
		return nil, ErrTaskLeaseTokenMismatch{
			TaskLeaseConflictDetails: TaskLeaseConflictDetails{
				TaskID:     active.TaskID,
				LeasedByID: active.LeasedByID,
				ExpiresAt:  active.ExpiresAt,
			},
		}
	}

	active.ExpiresAt = leaseNow().Add(duration)
	if _, err = s.ID(taskID).Cols("expires_at").Update(active); err != nil {
		return nil, err
	}
	refreshed, err := getActiveTaskLease(s, taskID)
	if err != nil {
		return nil, err
	}
	return refreshed.view(true), nil
}

// ReleaseTaskLease ends the active lease identified by token. Error split is
// the same as renewal: unknown/expired lease is 404, a foreign token is 409.
func ReleaseTaskLease(s *xorm.Session, taskID int64, token string, a web.Auth) error {
	if _, err := user.GetFromAuth(a); err != nil {
		return err
	}

	lease := &TaskLease{TaskID: taskID}
	can, err := lease.CanWrite(s, a)
	if err != nil {
		return err
	}
	if !can {
		return ErrGenericForbidden{}
	}

	active, err := getActiveTaskLease(s, taskID)
	if err != nil {
		return err
	}
	if active.Token != token {
		return ErrTaskLeaseTokenMismatch{
			TaskLeaseConflictDetails: TaskLeaseConflictDetails{
				TaskID:     active.TaskID,
				LeasedByID: active.LeasedByID,
				ExpiresAt:  active.ExpiresAt,
			},
		}
	}

	_, err = s.ID(taskID).Delete(&TaskLease{})
	return err
}
