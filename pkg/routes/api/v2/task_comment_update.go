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
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
)

type taskCommentUpdateRequest struct {
	Comment string                         `json:"comment" minLength:"1" doc:"The comment text. May contain HTML; mentions are parsed and notify the mentioned users."`
	Update  models.TaskCommentUpdateFields `json:"update" doc:"The limited task update applied together with the comment. All fields are optional."`
}

type taskCommentUpdateResponse struct {
	Comment  *models.TaskComment `json:"comment" doc:"The created comment. On a replayed request, the comment of the original run."`
	Task     *models.Task        `json:"task" doc:"The task state right after the update was applied. On a replayed request, the state captured by the original run, not the current state."`
	Replayed bool                `json:"replayed" doc:"True when this response is the stored receipt of an earlier request with the same Idempotency-Key — no new comment was created and no update was applied."`
}

// RegisterTaskCommentUpdateRoutes wires the atomic comment-and-update action
// onto the Huma API. It is a non-CRUD action, so the handler delegates
// permission checks and transaction handling to the model
// (models.TaskCommentUpdate.Execute).
func RegisterTaskCommentUpdateRoutes(api huma.API) {
	if !config.ServiceEnableTaskComments.GetBool() {
		return
	}

	Register(api, huma.Operation{
		OperationID: "task-comment-update",
		Summary:     "Comment on a task and update it in one atomic step",
		Description: "Creates a comment and applies a limited task update (done state, label set) in a single transaction: either both happen or neither does, so a failed update never leaves its comment behind. Requires write access to the task. The Idempotency-Key header is required; retrying with the same key and an identical body returns the stored receipt (replayed=true) without creating another comment or re-applying the update, while reusing the key with a different body fails with 409. Returns the created comment and the task state after the update.",
		Method:      http.MethodPost,
		Path:        "/tasks/{task}/comment-update",
		Tags:        []string{"tasks"},
	}, taskCommentUpdate)
}

func init() { AddRouteRegistrar(RegisterTaskCommentUpdateRoutes) }

func taskCommentUpdate(ctx context.Context, in *struct {
	TaskID         int64  `path:"task" doc:"The numeric id of the task."`
	IdempotencyKey string `header:"Idempotency-Key" minLength:"1" maxLength:"255" doc:"A client-generated key making retries safe: the first completed request stores its outcome under this key (scoped to the authenticated user), and later requests with the same key and an identical body receive the stored receipt instead of running again."`
	Format         string `query:"format" enum:"html,markdown" doc:"How rich-text fields are exchanged. See the API description."`
	Body           taskCommentUpdateRequest
}) (*singleBody[taskCommentUpdateResponse], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	if err := convertToHTML(ctx, &in.Body.Comment); err != nil {
		return nil, translateDomainError(err)
	}

	op := &models.TaskCommentUpdate{
		TaskID:         in.TaskID,
		Comment:        in.Body.Comment,
		Update:         in.Body.Update,
		IdempotencyKey: in.IdempotencyKey,
	}
	result, err := op.Execute(a)
	if err != nil {
		return nil, translateDomainError(err)
	}

	convertToMarkdown(ctx, &result.Comment.Comment)
	convertTasksToMarkdown(ctx, result.Task)
	return &singleBody[taskCommentUpdateResponse]{Body: &taskCommentUpdateResponse{
		Comment:  result.Comment,
		Task:     result.Task,
		Replayed: result.Replayed,
	}}, nil
}
