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

package migration

import (
	"time"

	"src.techknowlogick.com/xormigrate"
	"xorm.io/xorm"
)

type TaskCommentUpdateReceipt20261203014636 struct {
	ID             int64     `xorm:"autoincr pk"`
	UserID         int64     `xorm:"not null unique(uqe_task_comment_update_receipt)"`
	IdempotencyKey string    `xorm:"varchar(255) not null unique(uqe_task_comment_update_receipt)"`
	TaskID         int64     `xorm:"index not null"`
	RequestHash    string    `xorm:"char(64) not null"`
	CommentID      int64     `xorm:"not null"`
	Response       string    `xorm:"text not null"`
	Created        time.Time `xorm:"created"`
}

func (TaskCommentUpdateReceipt20261203014636) TableName() string {
	return "task_comment_update_receipts"
}

func addTaskCommentUpdateReceipts20261203014636(tx *xorm.Engine) error {
	return tx.Sync(TaskCommentUpdateReceipt20261203014636{}) //nolint:forbidigo // brand-new table, nothing to drop
}

func init() {
	migrations = append(migrations, &xormigrate.Migration{
		ID:          "20261203014636",
		Description: "Add task comment update receipts for idempotent atomic comment-and-update requests",
		Migrate:     addTaskCommentUpdateReceipts20261203014636,
		Rollback: func(_ *xorm.Engine) error {
			return nil
		},
	})
}
