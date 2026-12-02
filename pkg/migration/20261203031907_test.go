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
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"

	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

type filesBefore20261203031907 struct {
	ID          int64     `xorm:"bigint autoincr not null unique pk"`
	Name        string    `xorm:"text not null"`
	Mime        string    `xorm:"text null"`
	Size        uint64    `xorm:"bigint not null"`
	Created     time.Time `xorm:"created"`
	CreatedByID int64     `xorm:"bigint not null"`
}

func (filesBefore20261203031907) TableName() string {
	return "files"
}

type taskAttachmentsBefore20261203031907 struct {
	ID          int64     `xorm:"bigint autoincr not null unique pk"`
	TaskID      int64     `xorm:"bigint not null"`
	FileID      int64     `xorm:"bigint not null index"`
	CreatedByID int64     `xorm:"bigint not null"`
	Created     time.Time `xorm:"created"`
}

func (taskAttachmentsBefore20261203031907) TableName() string {
	return "task_attachments"
}

// Full-row readback structs: the migration structs only declare the new columns.
type filesAfter20261203031907 struct {
	ID          int64     `xorm:"bigint autoincr not null unique pk"`
	Name        string    `xorm:"text not null"`
	Mime        string    `xorm:"text null"`
	Size        uint64    `xorm:"bigint not null"`
	Checksum    string    `xorm:"varchar(64) null"`
	Created     time.Time `xorm:"created"`
	CreatedByID int64     `xorm:"bigint not null"`
}

func (filesAfter20261203031907) TableName() string {
	return "files"
}

type taskAttachmentsAfter20261203031907 struct {
	ID             int64     `xorm:"bigint autoincr not null unique pk"`
	TaskID         int64     `xorm:"bigint not null"`
	FileID         int64     `xorm:"bigint not null index"`
	CreatedByID    int64     `xorm:"bigint not null"`
	IdempotencyKey *string   `xorm:"varchar(255) null"`
	Created        time.Time `xorm:"created"`
}

func (taskAttachmentsAfter20261203031907) TableName() string {
	return "task_attachments"
}

func table20261203031907(t *testing.T, x *xorm.Engine, name string) *schemas.Table {
	t.Helper()
	tables, err := x.DBMetas()
	require.NoError(t, err)
	for _, table := range tables {
		if table.Name == name {
			return table
		}
	}
	t.Fatalf("%s table not found", name)
	return nil
}

func requireSchemaPreserved20261203031907(t *testing.T, before, after *schemas.Table) {
	t.Helper()
	for _, column := range before.ColumnsSeq() {
		require.NotNilf(t, after.GetColumn(column), "migration dropped column %s on %s", column, before.Name)
	}
	for name, index := range before.Indexes {
		preserved, found := after.Indexes[name]
		require.Truef(t, found, "migration dropped index %s on %s", name, before.Name)
		require.Equal(t, index.Type, preserved.Type)
		require.Equal(t, index.Cols, preserved.Cols)
	}
}

func TestAddAttachmentChecksumAndIdempotency20261203031907(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	filesTable := filesBefore20261203031907{}
	attachmentsTable := taskAttachmentsBefore20261203031907{}
	t.Cleanup(func() {
		require.NoError(t, x.DropTables(filesTable, attachmentsTable))
	})
	require.NoError(t, x.DropTables(filesTable, attachmentsTable))
	require.NoError(t, x.Sync2(filesTable, attachmentsTable))

	_, err = x.Insert(&filesBefore20261203031907{ID: 1, Name: "existing.txt", Size: 3, CreatedByID: 1})
	require.NoError(t, err)
	_, err = x.Insert(&taskAttachmentsBefore20261203031907{ID: 1, TaskID: 1, FileID: 1, CreatedByID: 1})
	require.NoError(t, err)

	filesBefore := table20261203031907(t, x, "files")
	attachmentsBefore := table20261203031907(t, x, "task_attachments")

	require.NoError(t, addAttachmentChecksumAndIdempotency20261203031907(x))

	filesAfter := table20261203031907(t, x, "files")
	require.NotNil(t, filesAfter.GetColumn("checksum"))
	attachmentsAfter := table20261203031907(t, x, "task_attachments")
	require.NotNil(t, attachmentsAfter.GetColumn("idempotency_key"))
	requireSchemaPreserved20261203031907(t, filesBefore, filesAfter)
	requireSchemaPreserved20261203031907(t, attachmentsBefore, attachmentsAfter)

	// Pre-existing rows keep a NULL checksum and idempotency key.
	file := &filesAfter20261203031907{}
	found, err := x.ID(1).Get(file)
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, file.Checksum)
	attachment := &taskAttachmentsAfter20261203031907{}
	found, err = x.ID(1).Get(attachment)
	require.NoError(t, err)
	require.True(t, found)
	require.Nil(t, attachment.IdempotencyKey)

	// The unique index allows repeated NULLs and the same key on different
	// tasks, but rejects a duplicate key on the same task.
	key := "retry-1"
	_, err = x.Insert(&taskAttachmentsAfter20261203031907{ID: 2, TaskID: 1, FileID: 1, CreatedByID: 1})
	require.NoError(t, err, "a second NULL idempotency key must be allowed")
	_, err = x.Insert(&taskAttachmentsAfter20261203031907{ID: 3, TaskID: 1, FileID: 1, CreatedByID: 1, IdempotencyKey: &key})
	require.NoError(t, err)
	_, err = x.Insert(&taskAttachmentsAfter20261203031907{ID: 4, TaskID: 2, FileID: 1, CreatedByID: 1, IdempotencyKey: &key})
	require.NoError(t, err, "the same key on another task must be allowed")
	_, err = x.Insert(&taskAttachmentsAfter20261203031907{ID: 5, TaskID: 1, FileID: 1, CreatedByID: 1, IdempotencyKey: &key})
	require.Error(t, err, "the unique index should reject a duplicate key on the same task")
}
