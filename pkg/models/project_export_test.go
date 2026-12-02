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
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projectExportFixture is the small, self-contained scenario every test builds
// on: one project, two tasks, one relation between them, one comment and one
// real on-disk attachment.
type projectExportFixture struct {
	project       *Project
	task1         *Task
	task2         *Task
	comment       *TaskComment
	relation      *TaskRelation
	attachment    *TaskAttachment
	attachmentRaw []byte
}

func TestExportProject(t *testing.T) {
	t.Run("full archive contains manifest, data, checksums and exact blob bytes", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}
		f := buildExportFixture(t, doer)

		s := db.NewSession()
		result, err := ExportProject(s, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.NoError(t, err)
		require.NotNil(t, result)
		defer func() { require.NoError(t, result.Close()) }()
		require.NoError(t, s.Commit())

		// data.json, manifest.json and one blob entry.
		assert.Equal(t, int64(3), countZipEntries(t, result.File))
		entries := openExportZip(t, result.File)

		manifest := readExportManifest(t, entries)
		assert.Equal(t, ProjectExportFormatVersion, manifest.FormatVersion)
		assert.NotEmpty(t, manifest.VikunjaVersion)
		assert.Equal(t, exportManifestObject{Type: "project", ID: f.project.ID}, manifest.Project)
		assert.True(t, manifest.IncludeAttachments)
		assert.Equal(t, 2, manifest.Counts.Tasks)
		assert.Equal(t, 1, manifest.Counts.Comments)
		// A relation stores two directed edges (the inverse kind is created
		// automatically); "related" is its own inverse, so one logical relation
		// surfaces as two visible edges.
		assert.Equal(t, 2, manifest.Counts.Relations)
		assert.Equal(t, 1, manifest.Counts.Attachments)
		assert.Equal(t, 1, manifest.Counts.Files)
		require.Len(t, manifest.Files, 1)

		record := manifest.Files[0]
		assert.Equal(t, "files/"+strconv.FormatInt(f.attachment.FileID, 10), record.Path)
		assert.Equal(t, f.attachment.FileID, record.FileID)
		assert.Equal(t, int64(len(f.attachmentRaw)), record.Size)
		assert.Equal(t, sha256Hex(f.attachmentRaw), record.SHA256)

		// The blob is a real zip entry with the exact stored bytes, not base64.
		blob := readZipEntryByName(t, entries, record.Path)
		assert.Equal(t, f.attachmentRaw, blob)

		data := readExportData(t, entries)
		assert.Equal(t, f.project.ID, data.Project.ID)
		require.Len(t, data.Tasks, 2)
		byID := map[int64]*exportProjectTask{}
		for _, et := range data.Tasks {
			byID[et.ID] = et
		}
		assert.Contains(t, byID, f.task1.ID)
		assert.Contains(t, byID, f.task2.ID)
		require.Len(t, byID[f.task1.ID].Comments, 1)
		assert.Equal(t, f.comment.ID, byID[f.task1.ID].Comments[0].ID)
		require.Contains(t, byID[f.task1.ID].RelatedTasks, RelationKindRelated)
		require.Len(t, byID[f.task1.ID].RelatedTasks[RelationKindRelated], 1)
		assert.Equal(t, f.task2.ID, byID[f.task1.ID].RelatedTasks[RelationKindRelated][0].ID)
		// The inverse edge is exported too.
		require.Contains(t, byID[f.task2.ID].RelatedTasks, RelationKindRelated)
		require.Len(t, byID[f.task2.ID].RelatedTasks[RelationKindRelated], 1)
		assert.Equal(t, f.task1.ID, byID[f.task2.ID].RelatedTasks[RelationKindRelated][0].ID)
		require.Len(t, byID[f.task2.ID].Attachments, 1)
		assert.Equal(t, f.attachment.ID, byID[f.task2.ID].Attachments[0].ID)
		require.NotNil(t, byID[f.task2.ID].Attachments[0].File)
		assert.Equal(t, f.attachment.FileID, byID[f.task2.ID].Attachments[0].File.ID)

		// data.json checksum in the manifest matches the actual entry.
		rawData := readZipEntryByName(t, entries, projectExportDataName)
		assert.Equal(t, sha256Hex(rawData), manifest.DataChecksum)
		assert.Equal(t, int64(len(rawData)), manifest.DataSize)

		// No base64 blob inlined into data.json.
		assert.NotContains(t, rawData, "data:"+f.attachment.File.Mime)
	})

	t.Run("metadata-only archive has no files entries but keeps attachment metadata", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}
		f := buildExportFixture(t, doer)

		s := db.NewSession()
		result, err := ExportProject(s, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: false})
		require.NoError(t, err)
		defer func() { require.NoError(t, result.Close()) }()
		require.NoError(t, s.Commit())

		entries := openExportZip(t, result.File)
		blobPath := projectExportFilesPrefix + strconv.FormatInt(f.attachment.FileID, 10)
		_, hasBlob := entries[blobPath]
		assert.False(t, hasBlob, "a metadata-only archive must not contain %s", blobPath)
		assert.Equal(t, int64(2), countZipEntries(t, result.File))
		manifest := readExportManifest(t, entries)
		assert.False(t, manifest.IncludeAttachments)
		assert.Empty(t, manifest.Files)
		assert.Equal(t, 0, manifest.Counts.Files)
		assert.Equal(t, 1, manifest.Counts.Attachments)

		data := readExportData(t, entries)
		require.Len(t, data.Tasks, 2)
		for _, et := range data.Tasks {
			if et.ID == f.task2.ID {
				require.Len(t, et.Attachments, 1)
				// FileID itself is json:"-" on TaskAttachment; the file row
				// carries the identity in the archive.
				require.NotNil(t, et.Attachments[0].File)
				assert.Equal(t, f.attachment.FileID, et.Attachments[0].File.ID)
				assert.Equal(t, "export-attachment.bin", et.Attachments[0].File.Name)
			}
		}
	})

	t.Run("a user without read access is rejected", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		owner := &user.User{ID: 1}
		f := buildExportFixture(t, owner)

		// User 2 has no share on the new project.
		outsider := &user.User{ID: 2}
		s := db.NewSession()
		result, err := ExportProject(s, outsider, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.Error(t, err)
		assert.Nil(t, result)
		assert.True(t, IsErrGenericForbidden(err), "expected ErrGenericForbidden, got %v", err)
		_ = s.Close()

		// The owner still can export it: the denial left no partial archive behind.
		s2 := db.NewSession()
		okResult, err := ExportProject(s2, owner, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.NoError(t, err)
		require.NoError(t, okResult.Close())
		_ = s2.Close()
	})

	t.Run("a missing attachment blob fails the export explicitly", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}
		f := buildExportFixture(t, doer)

		// Remove the stored blob but keep the metadata row, simulating a broken install.
		require.NoError(t, files.DeleteBlob(f.attachment.FileID))

		s := db.NewSession()
		result, err := ExportProject(s, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.Error(t, err)
		assert.Nil(t, result)
		var missing ErrProjectExportAttachmentMissing
		require.ErrorAs(t, err, &missing)
		assert.Equal(t, f.attachment.ID, missing.AttachmentID)
		assert.Equal(t, f.attachment.FileID, missing.FileID)
		_ = s.Close()

		// Metadata-only export still works: it never touches the blob.
		s2 := db.NewSession()
		metaResult, err := ExportProject(s2, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: false})
		require.NoError(t, err)
		require.NoError(t, metaResult.Close())
		_ = s2.Close()
	})

	t.Run("a mid-export failure delivers nothing and removes the partial archive", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}
		f := buildExportFixture(t, doer)

		// Count temp archives before the failed run.
		before, err := filepath.Glob(os.TempDir() + "/vikunja-project-export-*.zip")
		require.NoError(t, err)

		prev := projectExportFaultInjection
		projectExportFaultInjection = func(_ int64) error {
			return assert.AnError
		}
		t.Cleanup(func() { projectExportFaultInjection = prev })

		s := db.NewSession()
		result, err := ExportProject(s, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.Error(t, err)
		assert.Nil(t, result)
		assert.True(t, IsErrProjectExportIncomplete(err), "expected ErrProjectExportIncomplete, got %v", err)
		_ = s.Close()

		after, err := filepath.Glob(os.TempDir() + "/vikunja-project-export-*.zip")
		require.NoError(t, err)
		assert.ElementsMatch(t, before, after, "the failed export must not leave a partial archive on disk")

		// With the fault cleared, the same project exports cleanly.
		projectExportFaultInjection = nil
		s2 := db.NewSession()
		okResult, err := ExportProject(s2, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: true})
		require.NoError(t, err)
		require.NoError(t, okResult.Close())
		_ = s2.Close()
	})

	t.Run("many tasks are read in bounded batches and every task is exported", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}
		f := buildExportFixture(t, doer)

		// Shrink the batch so the added tasks span multiple pages.
		const taskCount = 1201
		const smallBatch = 500
		prevBatch := projectExportReadBatch
		projectExportReadBatch = smallBatch
		t.Cleanup(func() { projectExportReadBatch = prevBatch })

		insert := db.NewSession()
		bulk := make([]*Task, 0, taskCount)
		// The tasks table has a UNIQUE(project_id, index) constraint, so give
		// every inserted row its own index instead of letting it default to 0.
		for i := range taskCount {
			bulk = append(bulk, &Task{
				Title:     "bounded export task " + strconv.Itoa(i),
				ProjectID: f.project.ID,
				Index:     int64(i) + 1000,
			})
		}
		// Insert in chunks so the statement itself stays bounded.
		for start := 0; start < len(bulk); start += smallBatch {
			end := min(start+smallBatch, len(bulk))
			_, err := insert.Insert(bulk[start:end])
			require.NoError(t, err)
		}
		require.NoError(t, insert.Commit())
		_ = insert.Close()

		s := db.NewSession()
		result, err := ExportProject(s, doer, f.project.ID, ProjectExportOptions{IncludeAttachments: false})
		require.NoError(t, err)
		defer func() { require.NoError(t, result.Close()) }()
		require.NoError(t, s.Commit())

		entries := openExportZip(t, result.File)
		manifest := readExportManifest(t, entries)
		// The two fixture tasks plus the inserted ones.
		assert.Equal(t, 2+taskCount, manifest.Counts.Tasks)

		data := readExportData(t, entries)
		require.Len(t, data.Tasks, 2+taskCount, "no task may be dropped across batch boundaries")
	})

	t.Run("an empty project exports a valid archive with zero counts", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		doer := &user.User{ID: 1}

		s := db.NewSession()
		empty := &Project{Title: "empty export project", OwnerID: doer.ID}
		require.NoError(t, CreateProject(s, empty, doer, false, false))
		require.NoError(t, s.Commit())

		result, err := ExportProject(s, doer, empty.ID, ProjectExportOptions{IncludeAttachments: true})
		require.NoError(t, err)
		defer func() { require.NoError(t, result.Close()) }()

		entries := openExportZip(t, result.File)
		manifest := readExportManifest(t, entries)
		assert.Equal(t, empty.ID, manifest.Project.ID)
		assert.Zero(t, manifest.Counts.Tasks)
		assert.Zero(t, manifest.Counts.Comments)
		assert.Zero(t, manifest.Counts.Relations)
		assert.Zero(t, manifest.Counts.Attachments)
		assert.Zero(t, manifest.Counts.Files)
		assert.Empty(t, manifest.Files)

		data := readExportData(t, entries)
		assert.Equal(t, empty.ID, data.Project.ID)
		assert.Empty(t, data.Tasks)
	})
}

// buildExportFixture creates the two-task/one-relation/one-attachment scenario
// using the production Create methods, then re-reads the rows so the returned
// ids are the persisted ones.
func buildExportFixture(t *testing.T, doer *user.User) *projectExportFixture {
	t.Helper()

	s := db.NewSession()
	defer s.Close()

	project := &Project{Title: "export fixture project", OwnerID: doer.ID}
	require.NoError(t, CreateProject(s, project, doer, false, false))

	task1 := &Task{Title: "export task one", ProjectID: project.ID}
	require.NoError(t, task1.Create(s, doer))
	task2 := &Task{Title: "export task two", ProjectID: project.ID}
	require.NoError(t, task2.Create(s, doer))

	rel := &TaskRelation{TaskID: task1.ID, OtherTaskID: task2.ID, RelationKind: RelationKindRelated}
	require.NoError(t, rel.Create(s, doer))

	comment := &TaskComment{TaskID: task1.ID, Comment: "a comment on export task one"}
	require.NoError(t, comment.Create(s, doer))

	raw := []byte("real attachment bytes for the project export \x00\x01\x02")
	attachment := &TaskAttachment{TaskID: task2.ID}
	require.NoError(t, attachment.NewAttachment(s, bytes.NewReader(raw), "export-attachment.bin", uint64(len(raw)), doer))

	require.NoError(t, s.Commit())

	return &projectExportFixture{
		project:       project,
		task1:         task1,
		task2:         task2,
		comment:       comment,
		relation:      rel,
		attachment:    attachment,
		attachmentRaw: raw,
	}
}

func openExportZip(t *testing.T, f *os.File) map[string]*zip.File {
	t.Helper()
	stat, err := f.Stat()
	require.NoError(t, err)
	reader, err := zip.NewReader(f, stat.Size())
	require.NoError(t, err)
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	return entries
}

func countZipEntries(t *testing.T, f *os.File) int64 {
	t.Helper()
	stat, err := f.Stat()
	require.NoError(t, err)
	reader, err := zip.NewReader(f, stat.Size())
	require.NoError(t, err)
	return int64(len(reader.File))
}

func readZipEntryByName(t *testing.T, entries map[string]*zip.File, name string) []byte {
	t.Helper()
	entry, ok := entries[name]
	require.True(t, ok, "zip entry %s missing", name)
	rc, err := entry.Open()
	require.NoError(t, err)
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	return raw
}

func readExportManifest(t *testing.T, entries map[string]*zip.File) *exportProjectManifest {
	t.Helper()
	raw := readZipEntryByName(t, entries, projectExportManifestName)
	manifest := &exportProjectManifest{}
	require.NoError(t, json.Unmarshal(raw, manifest))
	return manifest
}

func readExportData(t *testing.T, entries map[string]*zip.File) *exportProjectData {
	t.Helper()
	raw := readZipEntryByName(t, entries, projectExportDataName)
	data := &exportProjectData{}
	require.NoError(t, json.Unmarshal(raw, data))
	return data
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
