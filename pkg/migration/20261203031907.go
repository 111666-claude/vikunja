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
	"fmt"
	"strings"

	"code.vikunja.io/api/pkg/db"

	"src.techknowlogick.com/xormigrate"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

type files20261203031907 struct {
	Checksum string `xorm:"varchar(64) null"`
}

func (files20261203031907) TableName() string {
	return "files"
}

// Keyless attachments keep NULL here because every supported database allows
// repeated NULLs in unique indexes.
type taskAttachments20261203031907 struct {
	IdempotencyKey *string `xorm:"varchar(255) null"`
}

func (taskAttachments20261203031907) TableName() string {
	return "task_attachments"
}

func addAttachmentChecksumAndIdempotency20261203031907(tx *xorm.Engine) error {
	if err := partialSync(tx, files20261203031907{}); err != nil {
		return err
	}
	if err := partialSync(tx, taskAttachments20261203031907{}); err != nil {
		return err
	}

	// partialSync skips unique constraints; xorm's derived name prevents a later sync from duplicating the index.
	query := "CREATE UNIQUE INDEX IF NOT EXISTS UQE_task_attachments_task_idempotency_key ON task_attachments (task_id, idempotency_key)"
	if db.Type() == schemas.MYSQL {
		// MySQL lacks CREATE INDEX IF NOT EXISTS, so tolerate its duplicate-index error below.
		query = "CREATE UNIQUE INDEX UQE_task_attachments_task_idempotency_key ON task_attachments (task_id, idempotency_key)"
	}

	_, err := tx.Exec(query)
	if err != nil && !strings.Contains(err.Error(), "Duplicate key name") {
		return fmt.Errorf("could not create unique index on task_attachments (task_id, idempotency_key): %w", err)
	}

	return nil
}

func init() {
	migrations = append(migrations, &xormigrate.Migration{
		ID:          "20261203031907",
		Description: "Add files.checksum (SHA-256 of the content) and task_attachments.idempotency_key with a unique index per task",
		Migrate:     addAttachmentChecksumAndIdempotency20261203031907,
		Rollback: func(_ *xorm.Engine) error {
			return nil
		},
	})
}
