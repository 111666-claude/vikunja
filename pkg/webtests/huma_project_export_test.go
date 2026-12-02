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

package webtests

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// v2ExportFixture is the HTTP-level counterpart of the model-layer fixture:
// one project with two tasks, one relation, one comment and one real blob.
type v2ExportFixture struct {
	projectID    int64
	task1ID      int64
	task2ID      int64
	attachmentID int64
	fileID       int64
	rawBlob      []byte
}

// buildV2ExportFixture creates the scenario through the production model
// methods against the shared test database and returns its identities.
func buildV2ExportFixture(t *testing.T, doer *user.User) v2ExportFixture {
	t.Helper()

	s := db.NewSession()
	defer s.Close()

	project := &models.Project{Title: "v2 export fixture", OwnerID: doer.ID}
	require.NoError(t, models.CreateProject(s, project, doer, false, false))

	task1 := &models.Task{Title: "v2 export task one", ProjectID: project.ID}
	require.NoError(t, task1.Create(s, doer))
	task2 := &models.Task{Title: "v2 export task two", ProjectID: project.ID}
	require.NoError(t, task2.Create(s, doer))

	require.NoError(t, (&models.TaskRelation{
		TaskID: task1.ID, OtherTaskID: task2.ID, RelationKind: models.RelationKindRelated,
	}).Create(s, doer))

	require.NoError(t, (&models.TaskComment{
		TaskID: task1.ID, Comment: "v2 export comment",
	}).Create(s, doer))

	raw := []byte("v2 export real attachment \xff\xfe\xfd")
	attachment := &models.TaskAttachment{TaskID: task2.ID}
	require.NoError(t, attachment.NewAttachment(s, bytes.NewReader(raw), "v2-export.bin", uint64(len(raw)), doer))

	require.NoError(t, s.Commit())

	return v2ExportFixture{
		projectID:    project.ID,
		task1ID:      task1.ID,
		task2ID:      task2.ID,
		attachmentID: attachment.ID,
		fileID:       attachment.FileID,
		rawBlob:      raw,
	}
}

// TestProjectExportV2 covers GET /projects/{projectid}/export over the full
// Echo+Huma stack: a complete archive with exact blob bytes, metadata-only
// mode, the permission gate, the 404 for a missing project and explicit
// failure when an attachment blob is gone.
func TestProjectExportV2(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)
	files.InitTestFileFixtures(t)
	owner := &testuser1
	f := buildV2ExportFixture(t, owner)
	ownerToken := humaTokenFor(t, owner)

	exportURL := func(query string) string {
		url := "/api/v2/projects/" + strconv.FormatInt(f.projectID, 10) + "/export"
		if query != "" {
			url += "?" + query
		}
		return url
	}

	t.Run("owner downloads a complete verified archive", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, exportURL("include_attachments=true"), "", ownerToken, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		assert.Equal(t, "application/zip", rec.Header().Get("Content-Type"))
		assert.Contains(t, rec.Header().Get("Content-Disposition"), ".zip")
		assert.NotEmpty(t, rec.Header().Get("Content-Length"))

		entries := openZipResponse(t, rec)

		manifestEntry, ok := entries["manifest.json"]
		require.True(t, ok)
		manifest := decodeZipJSON[projectExportManifestShape](t, manifestEntry)
		assert.Equal(t, 1, manifest.FormatVersion)
		assert.Equal(t, f.projectID, manifest.Project.ID)
		assert.True(t, manifest.IncludeAttachments)
		assert.Equal(t, 2, manifest.Counts.Tasks)
		assert.Equal(t, 1, manifest.Counts.Comments)
		assert.Equal(t, 2, manifest.Counts.Relations)
		assert.Equal(t, 1, manifest.Counts.Attachments)
		assert.Equal(t, 1, manifest.Counts.Files)
		require.Len(t, manifest.Files, 1)
		assert.Equal(t, "files/"+strconv.FormatInt(f.fileID, 10), manifest.Files[0].Path)
		assert.Equal(t, sha256HexString(f.rawBlob), manifest.Files[0].SHA256)

		// Exact bytes round-trip through the zip, not base64.
		blob := readZipEntryBytes(t, entries[manifest.Files[0].Path])
		assert.Equal(t, f.rawBlob, blob)

		data := decodeZipJSON[projectExportDataShape](t, entries["data.json"])
		assert.Equal(t, f.projectID, data.Project.ID)
		require.Len(t, data.Tasks, 2)
	})

	t.Run("metadata-only export carries no blobs", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, exportURL(""), "", ownerToken, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		require.NoError(t, err)
		for _, entry := range reader.File {
			assert.NotContains(t, entry.Name, "files/", "metadata-only archive must not store blobs")
		}
	})

	t.Run("a user without read access is forbidden", func(t *testing.T) {
		// testuser15 has no share on the freshly created project.
		rec := humaRequest(t, e, http.MethodGet, exportURL(""), "", humaTokenFor(t, &testuser15), "")
		assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("unauthenticated request is unauthorized", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, exportURL(""), "", "", "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("a missing project is not found", func(t *testing.T) {
		rec := humaRequest(t, e, http.MethodGet, "/api/v2/projects/99999/export", "", ownerToken, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("a missing attachment blob fails the export instead of truncating it", func(t *testing.T) {
		require.NoError(t, files.DeleteBlob(f.fileID))

		rec := humaRequest(t, e, http.MethodGet, exportURL("include_attachments=true"), "", ownerToken, "")
		assert.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
		var problem struct {
			Code int `json:"code"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Equal(t, models.ErrCodeProjectExportAttachmentMissing, problem.Code)

		// Metadata-only still succeeds because it never opens the blob.
		metaRec := humaRequest(t, e, http.MethodGet, exportURL(""), "", ownerToken, "")
		assert.Equal(t, http.StatusOK, metaRec.Code, "body: %s", metaRec.Body.String())
	})
}

func openZipResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]*zip.File {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	require.NoError(t, err)
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	return entries
}

func sha256HexString(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readZipEntryBytes(t *testing.T, f *zip.File) []byte {
	t.Helper()
	rc, err := f.Open()
	require.NoError(t, err)
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	return raw
}

func decodeZipJSON[T any](t *testing.T, f *zip.File) *T {
	t.Helper()
	raw := readZipEntryBytes(t, f)
	out := new(T)
	require.NoError(t, json.Unmarshal(raw, out))
	return out
}

// Local wire shapes mirroring the manifest/data JSON, kept private to this test
// so it does not depend on unexported model types.
type projectExportManifestShape struct {
	FormatVersion int `json:"format_version"`
	Project       struct {
		ID int64 `json:"id"`
	} `json:"project"`
	IncludeAttachments bool `json:"include_attachments"`
	Counts             struct {
		Tasks       int `json:"tasks"`
		Comments    int `json:"comments"`
		Relations   int `json:"relations"`
		Attachments int `json:"attachments"`
		Files       int `json:"files"`
	} `json:"counts"`
	Files []struct {
		Path   string `json:"path"`
		FileID int64  `json:"file_id"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
}

type projectExportDataShape struct {
	Project struct {
		ID int64 `json:"id"`
	} `json:"project"`
	Tasks []struct {
		ID int64 `json:"id"`
	} `json:"tasks"`
}
