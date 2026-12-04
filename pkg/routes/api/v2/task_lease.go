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
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterTaskLeaseRoutes wires the time-limited task lease actions onto the
// Huma API. Leases are a non-CRUD sub-resource, so the handlers manage their
// own transaction while permissions stay in the model functions (Can* on
// TaskLease, delegating to the task). All paths live under /tasks, which keeps
// API-token permissions in the tasks group.
func RegisterTaskLeaseRoutes(api huma.API) {
	tags := []string{"tasks"}

	Register(api, huma.Operation{
		OperationID: "tasks-lease-acquire",
		Summary:     "Acquire a lease on a task",
		Description: "Atomically claims a time-limited lease on a task so distributed workers do not execute the same task twice. Requires write access; not available to link shares. Returns an opaque token and the expiry. If another user holds an unexpired lease the response is 409 Conflict with the holder's id and expiry in `details`, so the caller can wait and retry. An expired lease is reclaimed automatically. The lease does not block ordinary task updates.",
		Method:      http.MethodPost,
		Path:        "/tasks/{task}/lease",
		Tags:        tags,
	}, tasksLeaseAcquire)

	Register(api, huma.Operation{
		OperationID: "tasks-lease-read",
		Summary:     "Read a task's active lease",
		Description: "Returns the active lease of a task without its token. Requires read access to the task. 404 when the task has no active lease (never leased, released, or expired).",
		Method:      http.MethodGet,
		Path:        "/tasks/{task}/lease",
		Tags:        tags,
	}, tasksLeaseRead)

	Register(api, huma.Operation{
		OperationID:   "tasks-lease-renew",
		Summary:       "Renew a task lease",
		Description:   "Extends the expiry of a lease the caller holds. Requires write access and the lease's token. A foreign token yields 409 Conflict (with the current expiry); an expired or released lease yields 404. Omit duration_seconds to re-apply the default of 30 minutes.",
		Method:        http.MethodPost,
		Path:          "/tasks/{task}/lease/renew",
		DefaultStatus: http.StatusOK,
		Tags:          tags,
	}, tasksLeaseRenew)

	Register(api, huma.Operation{
		OperationID:   "tasks-lease-release",
		Summary:       "Release a task lease",
		Description:   "Ends a lease the caller holds so the task can be claimed immediately. Requires write access and the lease's token. A foreign token yields 409 Conflict; an expired or released lease yields 404.",
		Method:        http.MethodPost,
		Path:          "/tasks/{task}/lease/release",
		DefaultStatus: http.StatusNoContent,
		Tags:          tags,
	}, tasksLeaseRelease)
}

func init() { AddRouteRegistrar(RegisterTaskLeaseRoutes) }

// taskLeaseAcquireInput carries the optional requested duration; zero means
// the server default. The Huma minimum/maximum mirror the model bounds in
// seconds, giving a schema-level 422 before the handler runs. Huma binds the
// request body onto the Body field, so the json-tags live on the nested type.
type taskLeaseAcquireInput struct {
	TaskID int64 `path:"task" doc:"The numeric id of the task to lease."`
	Body   struct {
		DurationSeconds int64 `json:"duration_seconds,omitempty" minimum:"30" maximum:"86400" doc:"Requested lease duration in seconds (30–86400). Omit or send 0 for the default of 1800 seconds (30 minutes)."`
	}
}

// taskLeaseTokenInput is the renew/release request body. Renewal also accepts
// an optional duration; release ignores it.
type taskLeaseTokenInput struct {
	TaskID int64 `path:"task" doc:"The numeric id of the leased task."`
	Body   struct {
		Token           string `json:"token" minLength:"1" maxLength:"64" doc:"The opaque token returned when the lease was acquired or last renewed."`
		DurationSeconds int64  `json:"duration_seconds,omitempty" minimum:"30" maximum:"86400" doc:"Renewal duration in seconds (30–86400). Renewal only; omit or send 0 for the default."`
	}
}

func tasksLeaseAcquire(ctx context.Context, in *taskLeaseAcquireInput) (*singleBody[models.TaskLeaseView], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewSession()
	defer s.Close()

	// CanWrite is enforced inside AcquireTaskLease; a denial surfaces as the
	// model's ErrGenericForbidden through translateDomainError.
	view, err := models.AcquireTaskLease(s, in.TaskID, time.Duration(in.Body.DurationSeconds)*time.Second, a)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.TaskLeaseView]{Body: view}, nil
}

func tasksLeaseRead(ctx context.Context, in *struct {
	TaskID int64 `path:"task" doc:"The numeric id of the leased task."`
}) (*singleBody[models.TaskLeaseView], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewReadSession()
	defer s.Close()

	view, err := models.GetTaskLeaseView(s, in.TaskID, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.TaskLeaseView]{Body: view}, nil
}

func tasksLeaseRenew(ctx context.Context, in *taskLeaseTokenInput) (*singleBody[models.TaskLeaseView], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewSession()
	defer s.Close()

	view, err := models.RenewTaskLease(s, in.TaskID, in.Body.Token,
		time.Duration(in.Body.DurationSeconds)*time.Second, a)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.TaskLeaseView]{Body: view}, nil
}

func tasksLeaseRelease(ctx context.Context, in *taskLeaseTokenInput) (*emptyBody, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	s := db.NewSession()
	defer s.Close()

	if err := models.ReleaseTaskLease(s, in.TaskID, in.Body.Token, a); err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &emptyBody{}, nil
}
