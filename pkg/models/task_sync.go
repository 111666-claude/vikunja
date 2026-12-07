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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/cron"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/web"

	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

// TaskSyncChangeType is the kind of change one sync log entry describes.
type TaskSyncChangeType string

const (
	// TaskSyncChangeCreated marks a task which appeared in the project (also used for restores and moves into the project).
	TaskSyncChangeCreated TaskSyncChangeType = "created"
	// TaskSyncChangeUpdated marks a task whose fields changed while it stayed in the project.
	TaskSyncChangeUpdated TaskSyncChangeType = "updated"
	// TaskSyncChangeDeleted is a tombstone for a task which left the project (trashed or moved out).
	TaskSyncChangeDeleted TaskSyncChangeType = "deleted"
)

// TaskSyncEvent is one entry of a project's append-only task change log.
// The (project_id, seq) pair is the primary key; seq is issued from the
// project_sync_states counter row inside the same transaction as the task
// write, so per project the sequence is contiguous and reflects commit order:
// a transaction can only observe seq N after the transaction which committed
// seq N-1.
type TaskSyncEvent struct {
	ProjectID  int64              `xorm:"bigint not null pk" json:"-"`
	Seq        int64              `xorm:"bigint not null pk" json:"-"`
	TaskID     int64              `xorm:"bigint not null INDEX" json:"-"`
	ChangeType TaskSyncChangeType `xorm:"varchar(16) not null" json:"-"`
	ChangedAt  time.Time          `xorm:"created not null" json:"-"`
}

// TableName returns the table name for TaskSyncEvent.
func (TaskSyncEvent) TableName() string {
	return "task_sync_events"
}

// ProjectSyncState holds the per-project sync counters. next_seq is the last
// issued sequence number (0 when nothing was recorded yet); access_epoch is
// bumped whenever someone loses access to the project so that cursors issued
// before the revocation stop validating.
type ProjectSyncState struct {
	ProjectID   int64 `xorm:"bigint not null pk" json:"-"`
	NextSeq     int64 `xorm:"bigint not null default 0" json:"-"`
	AccessEpoch int64 `xorm:"bigint not null default 0" json:"-"`
}

// TableName returns the table name for ProjectSyncState.
func (ProjectSyncState) TableName() string {
	return "project_sync_states"
}

// bumpTaskSyncSeq atomically increments the project's sequence counter and
// returns the new value. The upsert takes a row lock held until the
// surrounding transaction commits, which serializes concurrent writers of the
// same project at the end of their transaction — that is what makes the issued
// sequence contiguous and commit-ordered.
func bumpTaskSyncSeq(s *xorm.Session, projectID int64) (seq int64, err error) {
	onConflict := "ON CONFLICT (project_id) DO UPDATE SET next_seq = project_sync_states.next_seq + 1"
	if db.Type() == schemas.MYSQL {
		onConflict = "ON DUPLICATE KEY UPDATE next_seq = next_seq + 1"
	}

	// Raw SQL bypasses xorm's bean-based table-name handling, so qualify the
	// table ourselves to honor a configured postgres schema (database.schema).
	table := s.Engine().TableName(&ProjectSyncState{}, true)
	_, err = s.Exec(
		"INSERT INTO "+table+" (project_id, next_seq, access_epoch) VALUES (?, 1, 0) "+onConflict,
		projectID)
	if err != nil {
		return 0, err
	}

	state := &ProjectSyncState{ProjectID: projectID}
	_, err = s.Get(state)
	return state.NextSeq, err
}

// recordTaskSyncChange appends one entry to the project's sync log. It must be
// called inside the transaction which performs the task change, after all
// other writes (notably updateProjectLastUpdated), so every transaction takes
// the projects row lock before the sync state row lock and the two cannot
// deadlock each other.
func recordTaskSyncChange(s *xorm.Session, projectID, taskID int64, changeType TaskSyncChangeType) error {
	if projectID == 0 || taskID == 0 {
		return nil
	}

	seq, err := bumpTaskSyncSeq(s, projectID)
	if err != nil {
		return err
	}

	_, err = s.Insert(&TaskSyncEvent{
		ProjectID:  projectID,
		Seq:        seq,
		TaskID:     taskID,
		ChangeType: changeType,
	})
	return err
}

// bumpProjectSyncAccessEpoch invalidates all sync cursors of the given
// projects. Called when a share is removed so that a client whose access was
// revoked (and possibly re-granted later) cannot silently resume from a stale
// cursor — it is told to rebuild from scratch instead.
func bumpProjectSyncAccessEpoch(s *xorm.Session, projectIDs []int64) error {
	if len(projectIDs) == 0 {
		return nil
	}

	onConflict := "ON CONFLICT (project_id) DO UPDATE SET access_epoch = project_sync_states.access_epoch + 1"
	if db.Type() == schemas.MYSQL {
		onConflict = "ON DUPLICATE KEY UPDATE access_epoch = access_epoch + 1"
	}

	table := s.Engine().TableName(&ProjectSyncState{}, true)
	for _, projectID := range projectIDs {
		_, err := s.Exec(
			"INSERT INTO "+table+" (project_id, next_seq, access_epoch) VALUES (?, 0, 1) "+onConflict,
			projectID)
		if err != nil {
			return err
		}
	}
	return nil
}

// taskSyncCursor is the decoded content of a sync cursor token.
type taskSyncCursor struct {
	ProjectID int64
	Seq       int64
	Epoch     int64
}

const taskSyncCursorVersion = "v1"

func taskSyncCursorKey() []byte {
	return []byte(config.ServiceSecret.GetString())
}

func encodeTaskSyncCursor(c taskSyncCursor) string {
	payload := fmt.Sprintf("%s:%d:%d:%d", taskSyncCursorVersion, c.ProjectID, c.Seq, c.Epoch)
	mac := hmac.New(sha256.New, taskSyncCursorKey())
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func decodeTaskSyncCursor(token string) (c taskSyncCursor, err error) {
	invalid := ErrTaskSyncCursorInvalid{}

	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return c, invalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return c, invalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, invalid
	}
	mac := hmac.New(sha256.New, taskSyncCursorKey())
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return c, invalid
	}

	fields := strings.Split(string(payload), ":")
	if len(fields) != 4 || fields[0] != taskSyncCursorVersion {
		return c, invalid
	}
	if c.ProjectID, err = strconv.ParseInt(fields[1], 10, 64); err != nil {
		return c, invalid
	}
	if c.Seq, err = strconv.ParseInt(fields[2], 10, 64); err != nil {
		return c, invalid
	}
	if c.Epoch, err = strconv.ParseInt(fields[3], 10, 64); err != nil {
		return c, invalid
	}
	return c, nil
}

// TaskSyncChange is one entry of a sync page as returned to clients. Task
// carries the task's current state for created/updated entries and is null
// for tombstones (and for tasks which no longer exist at read time).
type TaskSyncChange struct {
	Seq       int64              `json:"seq" readOnly:"true" doc:"The change's sequence number within the project. Contiguous and ordered by commit."`
	TaskID    int64              `json:"task_id" readOnly:"true" doc:"The id of the task this change is about."`
	Type      TaskSyncChangeType `json:"type" readOnly:"true" enum:"created,updated,deleted" doc:"created: the task appeared in the project (including restores and moves into it). updated: the task's fields changed. deleted: tombstone, the task left the project (trashed or moved out)."`
	Task      *Task              `json:"task" readOnly:"true" doc:"The task's current state for created/updated entries, null for deleted tombstones."`
	ChangedAt time.Time          `json:"changed_at" readOnly:"true" doc:"When the change was committed."`
}

// TaskSyncPage is one page of a project's task change log.
type TaskSyncPage struct {
	Changes    []*TaskSyncChange `json:"changes" readOnly:"true" doc:"The changes after the requested cursor, in commit order. Empty when the cursor is already at the head."`
	NextCursor string            `json:"next_cursor" readOnly:"true" doc:"Opaque cursor to pass as the cursor parameter of the next request. Only valid for the same project."`
	HasMore    bool              `json:"has_more" readOnly:"true" doc:"True when more changes are available beyond this page; follow next_cursor until this is false."`
}

// GetTaskSyncChanges returns the task changes of a project after the given
// cursor, in commit order. An empty cursor returns no changes and a cursor
// positioned at the current head — the starting point for clients which just
// fetched the full task list. Retrying with the same cursor yields the same
// page. A cursor is only valid for the project it was issued for, becomes
// invalid when someone's access to the project is revoked, and expires once
// the entries behind it have been pruned — both cases require a full rebuild.
func GetTaskSyncChanges(s *xorm.Session, a web.Auth, projectID int64, cursor string, limit int) (page *TaskSyncPage, err error) {
	can, _, err := (&Project{ID: projectID}).CanRead(s, a)
	if err != nil {
		return nil, err
	}
	if !can {
		return nil, ErrGenericForbidden{}
	}

	if limit <= 0 || limit > config.ServiceMaxItemsPerPage.GetInt() {
		limit = config.ServiceMaxItemsPerPage.GetInt()
	}

	state := &ProjectSyncState{ProjectID: projectID}
	if _, err := s.Get(state); err != nil {
		return nil, err
	}
	head := state.NextSeq

	if cursor == "" {
		return &TaskSyncPage{
			Changes:    []*TaskSyncChange{},
			NextCursor: encodeTaskSyncCursor(taskSyncCursor{ProjectID: projectID, Seq: head, Epoch: state.AccessEpoch}),
			HasMore:    false,
		}, nil
	}

	c, err := decodeTaskSyncCursor(cursor)
	if err != nil {
		return nil, err
	}
	// Cursors are bound to their project; a mismatch is reported as a generic
	// invalid cursor so the token's content is not confirmed across projects.
	if c.ProjectID != projectID {
		return nil, ErrTaskSyncCursorInvalid{}
	}
	if c.Epoch != state.AccessEpoch {
		return nil, ErrTaskSyncCursorInvalidated{}
	}

	if c.Seq < head {
		var minSeq int64
		has, err := s.Table(&TaskSyncEvent{}).
			Where("project_id = ?", projectID).
			Cols("seq").
			OrderBy("seq ASC").
			Limit(1).
			Get(&minSeq)
		if err != nil {
			return nil, err
		}
		// The entries right after the cursor were pruned (or the whole log
		// was): the client can no longer catch up incrementally.
		if !has || c.Seq+1 < minSeq {
			return nil, ErrTaskSyncCursorExpired{}
		}
	}

	events := []*TaskSyncEvent{}
	err = s.Where("project_id = ? AND seq > ?", projectID, c.Seq).
		OrderBy("seq ASC").
		Limit(limit + 1).
		Find(&events)
	if err != nil {
		return nil, err
	}

	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}

	changes := make([]*TaskSyncChange, 0, len(events))
	taskIDs := make([]int64, 0, len(events))
	for _, e := range events {
		changes = append(changes, &TaskSyncChange{
			Seq:       e.Seq,
			TaskID:    e.TaskID,
			Type:      e.ChangeType,
			ChangedAt: e.ChangedAt,
		})
		if e.ChangeType != TaskSyncChangeDeleted {
			taskIDs = append(taskIDs, e.TaskID)
		}
	}

	if len(taskIDs) > 0 {
		// Unscoped: a task trashed after its create/update entry was logged
		// still gets a row here, but is served as null — the matching
		// tombstone follows later in the stream.
		tasks := []*Task{}
		err = s.Unscoped().In("id", taskIDs).Find(&tasks)
		if err != nil {
			return nil, err
		}
		byID := make(map[int64]*Task, len(tasks))
		for _, t := range tasks {
			if t.DeletedAt.IsZero() {
				byID[t.ID] = t
			}
		}
		for _, ch := range changes {
			if ch.Type != TaskSyncChangeDeleted {
				ch.Task = byID[ch.TaskID]
			}
		}
	}

	nextSeq := c.Seq
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	}
	// A cursor ahead of the head (e.g. the log was reset by a backup restore)
	// is pulled back so the client re-reads from the head instead of skipping
	// entries issued in between.
	if nextSeq > head {
		nextSeq = head
	}

	return &TaskSyncPage{
		Changes:    changes,
		NextCursor: encodeTaskSyncCursor(taskSyncCursor{ProjectID: projectID, Seq: nextSeq, Epoch: state.AccessEpoch}),
		HasMore:    hasMore,
	}, nil
}

// TaskSyncLogRetention is how long task sync log entries are kept before they
// are pruned. Cursors older than the retained log are rejected as expired.
// Hard-coded like TrashRetention.
const TaskSyncLogRetention = 30 * 24 * time.Hour

// RegisterTaskSyncLogCleanupCron registers the cron job which prunes sync log
// entries older than TaskSyncLogRetention.
func RegisterTaskSyncLogCleanupCron() {
	err := cron.Schedule("0 * * * *", func() {
		pruneTaskSyncEvents(time.Now())
	})
	if err != nil {
		log.Errorf("Could not register task sync log cleanup cron: %s", err.Error())
	}
}

func pruneTaskSyncEvents(now time.Time) {
	s := db.NewSession()
	defer s.Close()

	if _, err := s.Where("changed_at < ?", now.Add(-TaskSyncLogRetention)).Delete(&TaskSyncEvent{}); err != nil {
		_ = s.Rollback()
		log.Errorf("Could not prune expired task sync events: %s", err)
		return
	}
	if err := s.Commit(); err != nil {
		log.Errorf("Could not commit task sync event pruning: %s", err)
	}
}
