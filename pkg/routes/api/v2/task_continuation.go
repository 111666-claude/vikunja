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

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterTaskContinuationRoutes wires the optional completion continuation
// rule and its execution ledger onto /api/v2. The rule is a singleton
// sub-resource of a task (one rule per task); runs are the traceable ledger of
// completion occurrences and their retries.
func RegisterTaskContinuationRoutes(api huma.API) {
	tags := []string{"task-continuation"}

	Register(api, huma.Operation{
		OperationID: "task-continuation-rule-read",
		Summary:     "Get a task's completion continuation rule",
		Description: "Returns the optional rule that creates a successor task in the same project when this task is completed. Returns 404 when the task has no rule; tasks without a rule keep the legacy completion behavior.",
		Method:      http.MethodGet,
		Path:        "/tasks/{task}/continuation-rule",
		Tags:        tags,
	}, taskContinuationRuleRead)

	Register(api, huma.Operation{
		OperationID: "task-continuation-rule-upsert",
		Summary:     "Create or update a task's completion continuation rule",
		Description: "Creates the rule if the task has none, otherwise replaces its successor title and relative due offset. Requires write access to the task's project. The successor is created in the same project; due is completion time plus due_offset_seconds (259200 = three days). The rule fires on the task's first completion, and on every completion of a recurring task.",
		Method:      http.MethodPut,
		Path:        "/tasks/{task}/continuation-rule",
		Tags:        tags,
	}, taskContinuationRuleUpsert)

	Register(api, huma.Operation{
		OperationID: "task-continuation-rule-delete",
		Summary:     "Delete a task's completion continuation rule",
		Description: "Removes the rule and cancels runs that have not succeeded yet. Runs that already succeeded and the successor tasks they created are kept as history. Requires write access to the task's project.",
		Method:      http.MethodDelete,
		Path:        "/tasks/{task}/continuation-rule",
		Tags:        tags,
	}, taskContinuationRuleDelete)

	Register(api, huma.Operation{
		OperationID: "task-continuation-runs-list",
		Summary:     "List a task's continuation execution runs",
		Description: "Returns the ledger of completion occurrences for the task's rule, newest first: status (pending/running/succeeded/failed/canceled), attempts, the generated successor id and the last error. Requires read access to the task's project.",
		Method:      http.MethodGet,
		Path:        "/tasks/{task}/continuation-runs",
		Tags:        tags,
	}, taskContinuationRunsList)

	Register(api, huma.Operation{
		OperationID:   "task-continuation-run-retry",
		Summary:       "Retry a failed continuation run",
		Description:   "Re-drives a pending or failed run immediately (the periodic sweep also retries due runs). The claim makes repeated/concurrent retries safe: at most one successor is ever created. Requires write access to the run's project. Returns the run after the attempt; a still-failing run is persisted with its error and can be retried again.",
		Method:        http.MethodPost,
		Path:          "/continuation-runs/{run}/retry",
		Tags:          tags,
		DefaultStatus: http.StatusOK,
	}, taskContinuationRunRetry)
}

func init() { AddRouteRegistrar(RegisterTaskContinuationRoutes) }

// continuationRuleBody is both the GET response and the PUT request body so
// AutoPatch's GET→PUT round trip accepts the echoed max_permission field.
type continuationRuleBody struct {
	models.TaskContinuationRule
	MaxPermission models.Permission `json:"max_permission" readOnly:"true" doc:"The maximum permission the requesting user has on the rule's project (0=read, 1=read/write, 2=admin)."`
}

func continuationRuleResponse(rule *models.TaskContinuationRule, perm models.Permission) *singleBody[continuationRuleBody] {
	return &singleBody[continuationRuleBody]{
		Body: &continuationRuleBody{TaskContinuationRule: *rule, MaxPermission: perm},
	}
}

func taskContinuationRuleRead(ctx context.Context, in *struct {
	Task int64 `path:"task" doc:"The numeric id of the source task."`
},
) (*singleBody[continuationRuleBody], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewReadSession()
	defer s.Close()

	rule, err := models.GetContinuationRuleByTaskID(s, in.Task)
	if err != nil {
		return nil, translateDomainError(err)
	}
	canRead, maxPermission, err := (&models.TaskContinuationRule{TaskID: in.Task}).CanRead(s, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRead {
		return nil, errReadForbidden(a)
	}
	return continuationRuleResponse(rule, models.Permission(maxPermission)), nil
}

func taskContinuationRuleUpsert(ctx context.Context, in *struct {
	Task int64 `path:"task" doc:"The numeric id of the source task."`
	Body continuationRuleBody
},
) (*singleBody[continuationRuleBody], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	rule := &in.Body.TaskContinuationRule
	rule.TaskID = in.Task // URL wins over the body

	s := db.NewSession()
	defer s.Close()

	canWrite, err := (&models.TaskContinuationRule{TaskID: in.Task}).CanWrite(s, a)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if !canWrite {
		_ = s.Rollback()
		return nil, translateDomainError(models.ErrGenericForbidden{})
	}

	existing, err := models.GetContinuationRuleByTaskID(s, in.Task)
	switch {
	case err == nil:
		rule.ID = existing.ID
		if err := models.UpdateContinuationRule(s, rule); err != nil {
			_ = s.Rollback()
			return nil, translateDomainError(err)
		}
	case models.IsErrTaskContinuationRuleDoesNotExist(err):
		if err := models.CreateContinuationRule(s, a, rule); err != nil {
			_ = s.Rollback()
			return nil, translateDomainError(err)
		}
	default:
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}

	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}

	readSession := db.NewReadSession()
	defer readSession.Close()
	saved, err := models.GetContinuationRuleByTaskID(readSession, in.Task)
	if err != nil {
		return nil, translateDomainError(err)
	}
	canRead, maxPermission, err := (&models.TaskContinuationRule{TaskID: in.Task}).CanRead(readSession, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRead {
		return nil, errReadForbidden(a)
	}
	return continuationRuleResponse(saved, models.Permission(maxPermission)), nil
}

func taskContinuationRuleDelete(ctx context.Context, in *struct {
	Task int64 `path:"task" doc:"The numeric id of the source task."`
},
) (*emptyBody, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewSession()
	defer s.Close()

	canWrite, err := (&models.TaskContinuationRule{TaskID: in.Task}).CanWrite(s, a)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if !canWrite {
		_ = s.Rollback()
		return nil, translateDomainError(models.ErrGenericForbidden{})
	}
	if err := models.DeleteContinuationRuleForTask(s, in.Task); err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &emptyBody{}, nil
}

type continuationRunListBody struct {
	Body Paginated[*models.TaskContinuationRun]
}

func taskContinuationRunsList(ctx context.Context, in *struct {
	Task int64 `path:"task" doc:"The numeric id of the source task."`
	PageParams
},
) (*continuationRunListBody, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewReadSession()
	defer s.Close()

	rule, err := models.GetContinuationRuleByTaskID(s, in.Task)
	if err != nil {
		return nil, translateDomainError(err)
	}
	canRead, _, err := (&models.TaskContinuationRule{TaskID: in.Task}).CanRead(s, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRead {
		return nil, errReadForbidden(a)
	}

	runs, total, err := models.ListContinuationRunsByRule(s, rule.ID, int64(in.Page), int64(in.PerPage))
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &continuationRunListBody{Body: NewPaginated(runs, total, in.Page, in.PerPage)}, nil
}

func taskContinuationRunRetry(ctx context.Context, in *struct {
	Run int64 `path:"run" doc:"The numeric id of the continuation run."`
},
) (*singleBody[models.TaskContinuationRun], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	permSession := db.NewReadSession()
	canRetry, err := (&models.TaskContinuationRun{ID: in.Run}).CanRetry(permSession, a)
	_ = permSession.Close()
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRetry {
		return nil, translateDomainError(models.ErrGenericForbidden{})
	}

	if err := models.ExecuteContinuationRun(in.Run, a); err != nil {
		return nil, translateDomainError(err)
	}

	s := db.NewReadSession()
	defer s.Close()
	run, err := models.GetTaskContinuationRunByID(s, in.Run)
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.TaskContinuationRun]{Body: run}, nil
}
