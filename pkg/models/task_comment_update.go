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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/web"

	"xorm.io/xorm"
)

// TaskCommentUpdateFields is the limited set of task fields the atomic
// comment-and-update operation may change. Every field is optional; a nil
// field is left untouched.
type TaskCommentUpdateFields struct {
	// The new done state of the task.
	Done *bool `json:"done" doc:"The new done state of the task. Omit to leave it unchanged."`
	// The complete set of label ids the task should carry afterwards.
	LabelIDs *[]int64 `json:"label_ids" doc:"The complete set of label ids the task should have after the call: labels not listed are removed, labels not yet on the task are added. You must be able to see every label you attach. Omit to leave the labels unchanged."`
}

// TaskCommentUpdate is the atomic "write a comment, then update the task"
// operation: one transaction creates the comment and applies the limited
// field update, so any validation or write failure leaves neither half
// behind. The idempotency key makes retries safe — the first completed run
// stores its receipt under the key and later runs with the same key replay
// that receipt instead of writing again.
type TaskCommentUpdate struct {
	TaskID         int64
	Comment        string
	Update         TaskCommentUpdateFields
	IdempotencyKey string

	comment *TaskComment
	task    *Task
}

// TaskCommentUpdateResult is the receipt of a TaskCommentUpdate run: the
// created comment and the task state right after the update. Replayed is
// true when the result comes from a stored receipt rather than a fresh run.
type TaskCommentUpdateResult struct {
	Comment  *TaskComment
	Task     *Task
	Replayed bool
}

// TaskCommentUpdateReceipt stores the outcome of a completed
// TaskCommentUpdate under its idempotency key. It is written in the same
// transaction as the comment and the task update, so a receipt exists if
// and only if that work committed.
type TaskCommentUpdateReceipt struct {
	ID             int64     `xorm:"autoincr pk" json:"-"`
	UserID         int64     `xorm:"not null unique(uqe_task_comment_update_receipt)"`
	IdempotencyKey string    `xorm:"varchar(255) not null unique(uqe_task_comment_update_receipt)"`
	TaskID         int64     `xorm:"index not null"`
	RequestHash    string    `xorm:"char(64) not null"`
	CommentID      int64     `xorm:"not null"`
	Response       string    `xorm:"text not null"`
	Created        time.Time `xorm:"created"`
}

// TableName holds the table name for the task comment update receipts table
func (r *TaskCommentUpdateReceipt) TableName() string {
	return "task_comment_update_receipts"
}

// taskCommentUpdateReceiptUnique is the name of the composite unique index on
// (user_id, idempotency_key); used to recognize a concurrent duplicate.
const taskCommentUpdateReceiptUnique = "uqe_task_comment_update_receipt"

// taskCommentUpdateReceiptResponse is the JSON snapshot stored on the receipt
// and returned verbatim on a replay.
type taskCommentUpdateReceiptResponse struct {
	Comment *TaskComment `json:"comment"`
	Task    *Task        `json:"task"`
}

// Execute runs the atomic comment-and-update operation. It manages its own
// sessions because a lost idempotency race has to re-read the winner's
// receipt after rolling back.
func (tcu *TaskCommentUpdate) Execute(a web.Auth) (result *TaskCommentUpdateResult, err error) {
	if tcu.IdempotencyKey == "" {
		return nil, ErrTaskCommentUpdateKeyRequired{}
	}
	if tcu.Comment == "" {
		return nil, InvalidFieldErrorWithMessage([]string{"comment"}, "The comment text cannot be empty.")
	}

	s := db.NewSession()
	defer s.Close()

	result, found, err := tcu.receiptResult(s, a)
	if err != nil || found {
		_ = s.Rollback()
		return result, err
	}

	if err := tcu.apply(s, a); err != nil {
		_ = s.Rollback()
		return nil, err
	}

	if err := tcu.storeReceipt(s, a); err != nil {
		_ = s.Rollback()
		if db.IsUniqueConstraintError(err, taskCommentUpdateReceiptUnique) {
			// A concurrent request with the same key committed first; its
			// receipt is the authoritative outcome for this key.
			return tcu.receiptAfterConflict(a)
		}
		return nil, err
	}

	if err := s.Commit(); err != nil {
		return nil, err
	}
	return &TaskCommentUpdateResult{Comment: tcu.comment, Task: tcu.task}, nil
}

// apply performs the actual writes inside s. The permission check happens
// once up front; the building blocks re-verify through their own Can*/lock
// helpers as well.
func (tcu *TaskCommentUpdate) apply(s *xorm.Session, a web.Auth) (err error) {
	if _, err = lockTaskForWrite(s, a, tcu.TaskID); err != nil {
		return err
	}

	comment := &TaskComment{
		TaskID:  tcu.TaskID,
		Comment: tcu.Comment,
	}
	if err = comment.Create(s, a); err != nil {
		return err
	}

	if tcu.Update.Done != nil {
		t := &Task{ID: tcu.TaskID, Done: *tcu.Update.Done}
		if err = t.updateSingleTask(s, a, []string{"done"}); err != nil {
			return err
		}
	}

	if tcu.Update.LabelIDs != nil {
		if err = tcu.replaceLabels(s, a); err != nil {
			return err
		}
	}

	// Read the final state for the receipt. Forget the memoized task first:
	// the writes above may have cached a pre-update copy in this session.
	db.Forget(s, taskMemoKey(tcu.TaskID))
	task := &Task{ID: tcu.TaskID}
	if err = task.ReadOne(s, a); err != nil {
		return err
	}

	tcu.comment = comment
	tcu.task = task
	return nil
}

// replaceLabels replaces the task's label set with LabelIDs, reusing the
// bulk-update helper so visibility of every attached label is enforced.
func (tcu *TaskCommentUpdate) replaceLabels(s *xorm.Session, a web.Auth) (err error) {
	task, err := GetTaskByIDSimple(s, tcu.TaskID)
	if err != nil {
		return err
	}
	current, _, _, err := GetLabelsByTaskIDs(s, []int64{tcu.TaskID}, nil, 0)
	if err != nil {
		return err
	}
	for i := range current {
		task.Labels = append(task.Labels, &current[i].Label)
	}
	labels := make([]*Label, 0, len(*tcu.Update.LabelIDs))
	for _, id := range *tcu.Update.LabelIDs {
		labels = append(labels, &Label{ID: id})
	}
	return task.UpdateTaskLabels(s, a, labels)
}

// receiptResult returns the stored receipt for this key, if one exists. A
// stored receipt whose request hash does not match is a key-reuse conflict.
func (tcu *TaskCommentUpdate) receiptResult(s *xorm.Session, a web.Auth) (result *TaskCommentUpdateResult, found bool, err error) {
	receipt := &TaskCommentUpdateReceipt{}
	exists, err := s.
		Where("user_id = ? AND idempotency_key = ?", a.GetID(), tcu.IdempotencyKey).
		Get(receipt)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}
	hash, err := tcu.requestHash()
	if err != nil {
		return nil, false, err
	}
	if receipt.RequestHash != hash {
		return nil, false, ErrTaskCommentUpdateKeyConflict{IdempotencyKey: tcu.IdempotencyKey}
	}
	result, err = receipt.result()
	if err != nil {
		return nil, false, err
	}
	return result, true, nil
}

// receiptAfterConflict runs after this session lost the idempotency race:
// the winner's receipt is read back from a fresh session (the losing
// transaction is already rolled back). If no receipt materialized, the
// winning request failed too and the caller may retry.
func (tcu *TaskCommentUpdate) receiptAfterConflict(a web.Auth) (*TaskCommentUpdateResult, error) {
	s := db.NewSession()
	defer s.Close()

	result, found, err := tcu.receiptResult(s, a)
	_ = s.Rollback()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrTaskCommentUpdateKeyInFlight{IdempotencyKey: tcu.IdempotencyKey}
	}
	return result, nil
}

func (tcu *TaskCommentUpdate) storeReceipt(s *xorm.Session, a web.Auth) error {
	response, err := json.Marshal(&taskCommentUpdateReceiptResponse{
		Comment: tcu.comment,
		Task:    tcu.task,
	})
	if err != nil {
		return err
	}
	hash, err := tcu.requestHash()
	if err != nil {
		return err
	}
	receipt := &TaskCommentUpdateReceipt{
		UserID:         a.GetID(),
		IdempotencyKey: tcu.IdempotencyKey,
		TaskID:         tcu.TaskID,
		RequestHash:    hash,
		CommentID:      tcu.comment.ID,
		Response:       string(response),
	}
	_, err = s.Insert(receipt)
	return err
}

func (r *TaskCommentUpdateReceipt) result() (*TaskCommentUpdateResult, error) {
	response := &taskCommentUpdateReceiptResponse{}
	if err := json.Unmarshal([]byte(r.Response), response); err != nil {
		return nil, err
	}
	return &TaskCommentUpdateResult{
		Comment:  response.Comment,
		Task:     response.Task,
		Replayed: true,
	}, nil
}

// requestHash fingerprints the request so a reused key with a different
// payload is a conflict instead of a silent replay.
func (tcu *TaskCommentUpdate) requestHash() (string, error) {
	payload := struct {
		TaskID  int64                   `json:"task_id"`
		Comment string                  `json:"comment"`
		Update  TaskCommentUpdateFields `json:"update"`
	}{tcu.TaskID, tcu.Comment, tcu.Update}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
