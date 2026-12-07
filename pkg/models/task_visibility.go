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

package models

import (
	"time"

	"code.vikunja.io/api/pkg/web"

	"xorm.io/builder"
	"xorm.io/xorm"
)

// nowFunc is the clock for delayed-visibility decisions. Tests replace it to
// freeze time; everything else behaves as time.Now.
var nowFunc = time.Now

// delayedTaskVisibilityCond hides not-yet-started tasks in projects with the
// delayed visibility rule from everyone without admin permission on that
// project. The project owner resolves to admin through the grant hierarchy, so
// creators and admins always see every task. The comparison binds a time.Time
// (converted to the db timezone by xorm) rather than a formatted string, so the
// stored instant decides visibility regardless of server or user timezone.
// Because the condition is evaluated per request from live grants, revoking a
// member's admin permission hides future tasks again immediately.
func delayedTaskVisibilityCond(s *xorm.Session, a web.Auth, startDateColumn, projectColumn string) (builder.Cond, error) {
	adminCond, err := projectIDsWithPermissionCond(s, a, projectColumn, PermissionAdmin)
	if err != nil {
		return nil, err
	}

	flaggedProjects := builder.
		Select("id").
		From("projects").
		Where(builder.Eq{"hide_tasks_until_start_date": true})

	return builder.Or(
		builder.IsNull{startDateColumn},
		builder.Lte{startDateColumn: nowFunc()},
		builder.NotIn(projectColumn, flaggedProjects),
		adminCond,
	), nil
}
