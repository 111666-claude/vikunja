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
)

func TestTaskLeases20261204100000(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	table := taskLeases20261204100000{}
	require.NoError(t, x.DropTables(table))
	t.Cleanup(func() {
		require.NoError(t, x.DropTables(table))
	})

	require.NoError(t, x.Sync(taskLeases20261204100000{})) //nolint:forbidigo // mirrors the migration, which syncs a brand-new table

	meta, err := x.DBMetas()
	require.NoError(t, err)
	var found bool
	for _, tbl := range meta {
		if tbl.Name != "task_leases" {
			continue
		}
		found = true

		for _, col := range []string{"task_id", "token", "leased_by_id", "leased", "expires_at"} {
			require.NotNilf(t, tbl.GetColumn(col), "missing column %s", col)
		}

		// The PK doubles as the per-task uniqueness guarantee that makes
		// concurrent claims safe; pin it so a later sync can't silently drop it.
		require.True(t, tbl.PKColumns() != nil && len(tbl.PKColumns()) == 1, "task_id must be the single-column primary key")
		require.Equal(t, "task_id", tbl.PKColumns()[0].Name)

		hasExpiresIndex := false
		for _, index := range tbl.Indexes {
			if len(index.Cols) == 1 && index.Cols[0] == "expires_at" {
				hasExpiresIndex = true
			}
		}
		require.True(t, hasExpiresIndex, "no index on expires_at")
	}
	require.True(t, found, "task_leases table was not created")

	// A round trip proves the column types hold the model's data shapes.
	now := time.Now().UTC()
	row := taskLeases20261204100000{
		TaskID:     42,
		Token:      "opaque-token",
		LeasedByID: 7,
		Leased:     now,
		ExpiresAt:  now.Add(time.Hour),
	}
	_, err = x.Insert(&row)
	require.NoError(t, err)

	got := taskLeases20261204100000{}
	has, err := x.ID(42).Get(&got)
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, "opaque-token", got.Token)
	require.Equal(t, int64(7), got.LeasedByID)
}
