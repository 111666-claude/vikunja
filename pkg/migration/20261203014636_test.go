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

	"code.vikunja.io/api/pkg/db"

	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

func taskCommentUpdateReceiptsTable20261203014636(t *testing.T, x *xorm.Engine) *schemas.Table {
	t.Helper()
	tables, err := x.DBMetas()
	require.NoError(t, err)
	for _, table := range tables {
		if table.Name == "task_comment_update_receipts" {
			return table
		}
	}
	t.Fatal("task_comment_update_receipts table not found")
	return nil
}

func TestAddTaskCommentUpdateReceipts20261203014636(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	table := TaskCommentUpdateReceipt20261203014636{}
	t.Cleanup(func() {
		require.NoError(t, x.DropTables(table))
	})
	require.NoError(t, x.DropTables(table))

	require.NoError(t, addTaskCommentUpdateReceipts20261203014636(x))

	got := taskCommentUpdateReceiptsTable20261203014636(t, x)
	for _, column := range []string{
		"id", "user_id", "idempotency_key", "task_id", "request_hash", "comment_id", "response", "created",
	} {
		require.NotNilf(t, got.GetColumn(column), "missing column %s", column)
	}

	// The idempotency guarantee rests on this unique index: the concurrent
	// loser of an insert race is what turns into a replayed receipt.
	foundUnique := false
	for _, index := range got.Indexes {
		if index.Type != schemas.UniqueType {
			continue
		}
		if len(index.Cols) == 2 && index.Cols[0] == "user_id" && index.Cols[1] == "idempotency_key" {
			foundUnique = true
		}
	}
	require.True(t, foundUnique, "missing unique index on (user_id, idempotency_key)")
}
