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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskContinuationMigration20261203120000(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	// Start from a clean state.
	require.NoError(t, x.DropTables(
		&taskContinuationRun20261203120000{},
		&taskContinuationRule20261203120000{},
	))

	idx := indexOfMigration(t, "20261203120000")
	require.NoError(t, migrations[idx].Migrate(x))

	hasRules, err := x.IsTableExist(&taskContinuationRule20261203120000{})
	require.NoError(t, err)
	assert.True(t, hasRules, "task_continuation_rules must be created")
	hasRuns, err := x.IsTableExist(&taskContinuationRun20261203120000{})
	require.NoError(t, err)
	assert.True(t, hasRuns, "task_continuation_runs must be created")

	now := time.Now().UTC().Truncate(time.Second)
	rule := &taskContinuationRule20261203120000{
		ID:               910001,
		TaskID:           910001,
		ProjectID:        1,
		SuccessorTitle:   "\u6d17\u8863",
		DueOffsetSeconds: 259200,
		CreatedByID:      1,
		Created:          now,
		Updated:          now,
	}
	_, err = x.Insert(rule)
	require.NoError(t, err)

	run := &taskContinuationRun20261203120000{
		ID:            920001,
		RuleID:        rule.ID,
		SourceTaskID:  rule.TaskID,
		ProjectID:     1,
		CompletionKey: "once",
		Status:        "pending",
		TriggeredByID: 1,
		TriggeredAt:   now,
		DueAt:         now.Add(72 * time.Hour),
		NextRetryAt:   now,
		Created:       now,
		Updated:       now,
	}
	_, err = x.Insert(run)
	require.NoError(t, err)

	// One rule per task: a second rule row with the same task_id violates the
	// unique index.
	dupRule := &taskContinuationRule20261203120000{
		ID: 910002, TaskID: 910001, ProjectID: 1, SuccessorTitle: "dup",
		Created: now, Updated: now,
	}
	_, err = x.Insert(dupRule)
	require.Error(t, err, "duplicate rule for the same task must fail")
	assert.True(t, db.IsUniqueConstraintError(err, "task_continuation_rules"), "expected unique violation, got %v", err)

	// The (rule_id, completion_key) idempotency key is unique: replaying the
	// same completion occurrence must be rejected at the database.
	dupRun := &taskContinuationRun20261203120000{
		ID: 920002, RuleID: rule.ID, SourceTaskID: rule.TaskID, ProjectID: 1,
		CompletionKey: "once", Status: "pending", TriggeredByID: 1,
		TriggeredAt: now, DueAt: now.Add(72 * time.Hour), NextRetryAt: now,
		Created: now, Updated: now,
	}
	_, err = x.Insert(dupRun)
	require.Error(t, err, "duplicate completion key must fail")
	assert.True(t, db.IsUniqueConstraintError(err, "task_continuation_runs") ||
		db.IsUniqueConstraintError(err, "uq_tcr_run_rule_key"), "expected unique violation, got %v", err)

	// Rollback drops both tables.
	require.NoError(t, migrations[idx].Rollback(x))
	hasRules, err = x.IsTableExist(&taskContinuationRule20261203120000{})
	require.NoError(t, err)
	assert.False(t, hasRules)
	hasRuns, err = x.IsTableExist(&taskContinuationRun20261203120000{})
	require.NoError(t, err)
	assert.False(t, hasRuns)
}

func indexOfMigration(t *testing.T, id string) int {
	t.Helper()
	for i, m := range migrations {
		if m.ID == id {
			return i
		}
	}
	require.FailNow(t, "migration not found", id)
	return -1
}
