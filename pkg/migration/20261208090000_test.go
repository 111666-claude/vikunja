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
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/require"
	"src.techknowlogick.com/xormigrate"
	"xorm.io/xorm/schemas"
)

func TestSavedFilterHitNotificationsMigration20261208090000(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	tables := []any{
		savedFilterSubscription20261208090000{},
		savedFilterVersion20261208090000{},
		savedFilterHitState20261208090000{},
	}
	t.Cleanup(func() {
		_ = x.DropTables(tables...)
	})
	require.NoError(t, x.DropTables(tables...))

	idx := slices.IndexFunc(migrations, func(m *xormigrate.Migration) bool {
		return m.ID == "20261208090000"
	})
	require.NotEqual(t, -1, idx, "migration is registered")
	require.NoError(t, migrations[idx].Migrate(x))

	metas, err := x.DBMetas()
	require.NoError(t, err)
	tableByName := map[string]*schemas.Table{}
	for _, table := range metas {
		tableByName[table.Name] = table
	}

	// Column names must follow the Gonic mapper: a malformed xorm tag can name
	// columns after index tokens instead (caught while developing this feature).
	subsTable := tableByName["saved_filter_subscriptions"]
	require.NotNil(t, subsTable)
	require.Contains(t, subsTable.ColumnsSeq(), "filter_id")
	require.Contains(t, subsTable.ColumnsSeq(), "user_id")

	versionsTable := tableByName["saved_filter_versions"]
	require.NotNil(t, versionsTable)
	require.Contains(t, versionsTable.ColumnsSeq(), "filter_id")
	require.Contains(t, versionsTable.ColumnsSeq(), "version")
	require.Contains(t, versionsTable.ColumnsSeq(), "filters")

	statesTable := tableByName["saved_filter_hit_states"]
	require.NotNil(t, statesTable)
	for _, column := range []string{"subscription_id", "filter_id", "user_id", "version_id", "task_id", "inside", "notified_at"} {
		require.Contains(t, statesTable.ColumnsSeq(), column)
	}

	// The composite unique keys are what make duplicate events and restarts
	// unable to double-send.
	require.True(t, hasUniqueIndex20261208090000(subsTable, []string{"filter_id", "user_id"}))
	require.True(t, hasUniqueIndex20261208090000(versionsTable, []string{"filter_id", "version"}))
	require.True(t, hasUniqueIndex20261208090000(statesTable, []string{"subscription_id", "version_id", "task_id"}))

	// The tables are writable, including the JSON snapshot column.
	_, err = x.Insert(&savedFilterSubscription20261208090000{ID: 1, FilterID: 10, UserID: 20})
	require.NoError(t, err)
	_, err = x.Insert(&savedFilterVersion20261208090000{
		ID:          1,
		FilterID:    10,
		Version:     1,
		Filters:     &models.TaskCollection{Filter: "done = false"},
		CreatedByID: 1,
	})
	require.NoError(t, err)
	notifiedAt := time.Now().UTC()
	_, err = x.Insert(&savedFilterHitState20261208090000{
		ID:             1,
		SubscriptionID: 1,
		FilterID:       10,
		UserID:         20,
		VersionID:      1,
		TaskID:         99,
		Inside:         true,
		NotifiedAt:     &notifiedAt,
	})
	require.NoError(t, err)

	got := &savedFilterHitState20261208090000{}
	found, err := x.ID(1).Get(got)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(99), got.TaskID)
	require.True(t, got.Inside)
}

func hasUniqueIndex20261208090000(table *schemas.Table, cols []string) bool {
	if table == nil {
		return false
	}
	for _, index := range table.Indexes {
		if index.Type == schemas.UniqueType && slices.Equal(index.Cols, cols) {
			return true
		}
	}
	return false
}
