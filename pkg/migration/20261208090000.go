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

	"code.vikunja.io/api/pkg/models"

	"src.techknowlogick.com/xormigrate"
	"xorm.io/xorm"
)

// Frozen schema copies of the filter-hit notification tables in pkg/models.
// These are brand-new tables, so a plain Sync2 is safe (nothing to drop).

type savedFilterSubscription20261208090000 struct {
	ID       int64     `xorm:"autoincr not null unique pk"`
	FilterID int64     `xorm:"bigint not null unique(sfsub_filter_user)"`
	UserID   int64     `xorm:"bigint not null index unique(sfsub_filter_user)"`
	Created  time.Time `xorm:"created not null"`
	Updated  time.Time `xorm:"updated not null"`
}

func (savedFilterSubscription20261208090000) TableName() string {
	return "saved_filter_subscriptions"
}

type savedFilterVersion20261208090000 struct {
	ID          int64                  `xorm:"autoincr not null unique pk"`
	FilterID    int64                  `xorm:"bigint not null unique(sfver_filter_version)"`
	Version     int64                  `xorm:"bigint not null unique(sfver_filter_version)"`
	Filters     *models.TaskCollection `xorm:"JSON not null"`
	CreatedByID int64                  `xorm:"bigint not null"`
	Created     time.Time              `xorm:"created not null"`
}

func (savedFilterVersion20261208090000) TableName() string {
	return "saved_filter_versions"
}

type savedFilterHitState20261208090000 struct {
	ID             int64      `xorm:"autoincr not null unique pk"`
	SubscriptionID int64      `xorm:"bigint not null unique(sfhit_sub_ver_task)"`
	FilterID       int64      `xorm:"bigint not null index"`
	UserID         int64      `xorm:"bigint not null index"`
	VersionID      int64      `xorm:"bigint not null unique(sfhit_sub_ver_task)"`
	TaskID         int64      `xorm:"bigint not null unique(sfhit_sub_ver_task)"`
	Inside         bool       `xorm:"bool not null default false"`
	NotifiedAt     *time.Time `xorm:"datetime null"`
	Created        time.Time  `xorm:"created not null"`
	Updated        time.Time  `xorm:"updated not null"`
}

func (savedFilterHitState20261208090000) TableName() string {
	return "saved_filter_hit_states"
}

func init() {
	migrations = append(migrations, &xormigrate.Migration{
		ID:          "20261208090000",
		Description: "Add saved filter hit notifications: subscriptions, filter versions and per-task edge state",
		Migrate: func(tx *xorm.Engine) error {
			return tx.Sync2( //nolint:forbidigo // brand-new tables, nothing to drop
				savedFilterSubscription20261208090000{},
				savedFilterVersion20261208090000{},
				savedFilterHitState20261208090000{},
			)
		},
		Rollback: func(tx *xorm.Engine) error {
			for _, table := range []string{
				"saved_filter_hit_states",
				"saved_filter_versions",
				"saved_filter_subscriptions",
			} {
				if _, err := tx.Exec("DROP TABLE IF EXISTS " + table); err != nil {
					return err
				}
			}
			return nil
		},
	})
}
