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
	"slices"
	"testing"

	"code.vikunja.io/api/pkg/db"

	"github.com/stretchr/testify/require"
	"src.techknowlogick.com/xormigrate"
)

type projects20261208120000Base struct {
	ID    int64 `xorm:"bigint autoincr not null unique pk"`
	Title string
}

func (projects20261208120000Base) TableName() string { return "projects" }

// Full-row read-back struct: the migration struct only declares the new column.
type projects20261208120000Row struct {
	ID                      int64
	Title                   string
	HideTasksUntilStartDate bool `xorm:"hide_tasks_until_start_date"`
}

func (projects20261208120000Row) TableName() string { return "projects" }

func TestHideTasksUntilStartDate20261208120000(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, x.DropTables(projects20261208120000Base{}))
	})
	require.NoError(t, x.DropTables(projects20261208120000Base{}))
	require.NoError(t, x.Sync2(projects20261208120000Base{}))

	_, err = x.Insert(
		&projects20261208120000Base{ID: 1, Title: "existing project"},
	)
	require.NoError(t, err)

	idx := slices.IndexFunc(migrations, func(m *xormigrate.Migration) bool { return m.ID == "20261208120000" })
	require.NotEqual(t, -1, idx)
	require.NoError(t, migrations[idx].Migrate(x))

	rows := []*projects20261208120000Row{}
	require.NoError(t, x.Find(&rows))
	require.Len(t, rows, 1)
	// Existing projects keep the current visibility: every task stays visible.
	require.False(t, rows[0].HideTasksUntilStartDate)

	// The new column must accept explicit values.
	_, err = x.Insert(&projects20261208120000Row{ID: 2, Title: "delayed", HideTasksUntilStartDate: true})
	require.NoError(t, err)
	got := &projects20261208120000Row{}
	has, err := x.ID(2).Get(got)
	require.NoError(t, err)
	require.True(t, has)
	require.True(t, got.HideTasksUntilStartDate)
}
