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
	"strconv"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humaecho"
)

// RegisterProjectExportRoutes wires the single-project export onto the Huma API.
// It is a custom (non-CRUDable) action: the handler owns the read-permission
// check, the export session and the streamed binary response.
func RegisterProjectExportRoutes(api huma.API) {
	tags := []string{"projects"}

	Register(api, huma.Operation{
		OperationID:   "projects-export",
		Summary:       "Export one project as a zip archive",
		Description:   "Builds and streams a self-contained zip archive of one project: the project, every task visible to the caller, task comments, task relations (visible edges only) and task-attachment metadata in data.json, plus a manifest.json with the format version, object identities, counts and SHA-256 checksums. With include_attachments=true the raw attachment blobs are included under files/ (never inlined as base64); with false the archive contains metadata only. Reads are paged in bounded batches. The archive is delivered only when every object and blob was written and verified: a missing attachment blob, a permission change during the export, or any write failure fails the request instead of returning a partial archive. Requires read access to the project.",
		Method:        http.MethodGet,
		Path:          "/projects/{projectid}/export",
		Tags:          tags,
		DefaultStatus: http.StatusOK,
		// Spell out the binary response; the default would be modeled as JSON.
		Responses: map[string]*huma.Response{
			"default": defaultErrorResponse(api),
			"200": {
				Description: "The project export as a zip file.",
				Content: map[string]*huma.MediaType{
					"application/zip": {
						Schema: &huma.Schema{Type: huma.TypeString, Format: "binary"},
					},
				},
			},
		},
	}, projectExport)
}

func init() { AddRouteRegistrar(RegisterProjectExportRoutes) }

func projectExport(ctx context.Context, in *struct {
	ProjectID int64 `path:"projectid" doc:"The numeric id of the project to export."`
	// Direct query param on the input struct — a shared/embedded query struct
	// silently fails to bind under Huma (see the api-v2-routes skill).
	IncludeAttachments bool `query:"include_attachments" doc:"When true, include the raw attachment blobs under files/ in the archive. When false (the default), only attachment metadata is exported."`
}) (*huma.StreamResponse, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	s := db.NewSession()
	defer s.Close()

	// Permission gate before any work: 404 for a missing project, 403 for an
	// existing one the caller cannot read. CanRead hydrates the project, and
	// the model re-checks access before its reads to catch a mid-export change.
	project := &models.Project{ID: in.ProjectID}
	canRead, _, err := project.CanRead(s, a)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if !canRead {
		_ = s.Rollback()
		return nil, huma.Error403Forbidden("forbidden")
	}

	result, err := models.ExportProject(s, a, in.ProjectID, models.ProjectExportOptions{
		IncludeAttachments: in.IncludeAttachments,
	})
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}

	// All export reads are SELECTs; close the read transaction so the database
	// connection is released before streaming the archive.
	if err := s.Commit(); err != nil {
		_ = result.Close()
		return nil, translateDomainError(err)
	}

	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		defer func() { _ = result.Close() }()
		c := humaecho.Unwrap(hctx)
		resp := (*c).Response()
		resp.Header().Set("Content-Type", "application/zip")
		resp.Header().Set("Content-Disposition", "attachment; filename=\""+result.Filename+"\"")
		resp.Header().Set("X-Content-Type-Options", "nosniff")
		// The archive was fully spooled to disk, so its length is known.
		resp.Header().Set("Content-Length", strconv.FormatInt(result.Size, 10))
		http.ServeContent(resp, (*c).Request(), result.Filename, result.ModTime, result.File)
	}}, nil
}
