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

// These structs declare only the new tables for the completion continuation
// feature. The tables are brand new, so a plain Sync is safe (no existing
// indexes can be dropped). Tags must stay in sync with
// models.TaskContinuationRule / models.TaskContinuationRun.

type taskContinuationRule20261203120000 struct {
	ID               int64     `xorm:"bigint autoincr not null unique pk"`
	TaskID           int64     `xorm:"bigint not null unique"`
	ProjectID        int64     `xorm:"bigint not null index(idx_tcr_project)"`
	SuccessorTitle   string    `xorm:"TEXT not null"`
	DueOffsetSeconds int64     `xorm:"bigint not null default 0"`
	CreatedByID      int64     `xorm:"bigint not null"`
	Created          time.Time `xorm:"created not null"`
	Updated          time.Time `xorm:"updated not null"`
}

func (taskContinuationRule20261203120000) TableName() string {
	return "task_continuation_rules"
}

type taskContinuationRun20261203120000 struct {
	ID              int64     `xorm:"bigint autoincr not null unique pk"`
	RuleID          int64     `xorm:"bigint not null unique(uq_tcr_run_rule_key) index(idx_tcr_run_rule)"`
	SourceTaskID    int64     `xorm:"bigint not null index(idx_tcr_run_source)"`
	ProjectID       int64     `xorm:"bigint not null index(idx_tcr_run_project)"`
	CompletionKey   string    `xorm:"varchar(191) not null unique(uq_tcr_run_rule_key)"`
	Status          string    `xorm:"varchar(20) not null default 'pending' index(idx_tcr_run_sweep)"`
	Attempts        int       `xorm:"int not null default 0"`
	SuccessorTaskID int64     `xorm:"bigint not null default 0"`
	TriggeredByID   int64     `xorm:"bigint not null default 0"`
	TriggeredAt     time.Time `xorm:"DATETIME not null"`
	DueAt           time.Time `xorm:"DATETIME null"`
	LastError       string    `xorm:"text null"`
	NextRetryAt     time.Time `xorm:"DATETIME null index(idx_tcr_run_sweep)"`
	Created         time.Time `xorm:"created not null"`
	Updated         time.Time `xorm:"updated not null"`
}

func (taskContinuationRun20261203120000) TableName() string {
	return "task_continuation_runs"
}

func init() {
	migrations = append(migrations, &xormigrate.Migration{
		ID:          "20261203120000",
		Description: "Add task completion continuation rules and execution ledger",
		Migrate: func(tx *xorm.Engine) error {
			// Both tables are brand new; Sync creates every declared index and
			// the Rollback drops the tables, so no existing index can be lost.
			if err := tx.Sync( //nolint:forbidigo // brand-new tables, Rollback drops them
				&taskContinuationRule20261203120000{},
				&taskContinuationRun20261203120000{},
			); err != nil {
				return err
			}
			return nil
		},
		Rollback: func(tx *xorm.Engine) error {
			return tx.DropTables(
				&taskContinuationRun20261203120000{},
				&taskContinuationRule20261203120000{},
			)
		},
	})
}
