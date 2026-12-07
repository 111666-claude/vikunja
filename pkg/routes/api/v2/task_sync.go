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

package apiv2

import (
	"context"
	"net/http"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
)

func init() { AddRouteRegistrar(RegisterTaskSyncRoutes) }

func RegisterTaskSyncRoutes(api huma.API) {
	Register(api, huma.Operation{
		OperationID: "project-tasks-sync",
		Summary:     "Incrementally sync a project's task changes",
		Description: "Returns the task creates, updates and deletion tombstones of a project after the given cursor, in commit order. Call without a cursor after a full fetch of the project's tasks to obtain a cursor positioned at the current head, then follow next_cursor until has_more is false. Retrying with the same cursor returns the same page. A cursor is only valid for the project it was issued for. The endpoint answers 410 when the cursor expired (log entries are kept for 30 days) or when permissions on the project changed since the cursor was issued — both require a full re-fetch of the project's tasks. Requires read access to the project.",
		Method:      http.MethodGet,
		Path:        "/projects/{id}/sync",
		Tags:        []string{"tasks"},
	}, projectTasksSync)
}

type projectTasksSyncParams struct {
	ID     int64  `path:"id" doc:"The numeric id of the project."`
	Cursor string `query:"cursor" doc:"Opaque sync cursor from a previous response. Omit to get a cursor for the current head without any changes."`
	Limit  int    `query:"limit" minimum:"1" doc:"Maximum number of changes per page. Defaults to and is capped at the instance's configured maximum (service.maxitemsperpage)."`
}

// A signature drift would make Huma silently stop applying the cap.
var _ huma.Resolver = (*projectTasksSyncParams)(nil)

// Resolve defaults and caps limit to service.maxitemsperpage, like list operations.
func (p *projectTasksSyncParams) Resolve(huma.Context) []error {
	maxItems := config.ServiceMaxItemsPerPage.GetInt()
	if p.Limit <= 0 || p.Limit > maxItems {
		p.Limit = maxItems
	}
	return nil
}

func projectTasksSync(ctx context.Context, in *projectTasksSyncParams) (*singleBody[models.TaskSyncPage], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewReadSession()
	defer s.Close()

	page, err := models.GetTaskSyncChanges(s, a, in.ID, in.Cursor, in.Limit)
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.TaskSyncPage]{Body: page}, nil
}
