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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/utils"
	"code.vikunja.io/api/pkg/version"
	"code.vikunja.io/api/pkg/web"

	"xorm.io/xorm"
)

// ProjectExportFormatVersion is the version of the archive layout documented by
// the manifest. Bump it whenever manifest.json, data.json or the files/ layout
// changes in a way an importer needs to distinguish.
const ProjectExportFormatVersion = 1

const (
	projectExportManifestName = "manifest.json"
	projectExportDataName     = "data.json"
	projectExportFilesPrefix  = "files/"
)

// projectExportReadBatch bounds every read: tasks are paged in batches of this
// size, and comments/relations/attachments are fetched per task batch, so an
// export over a project with many tasks never loads the whole project at once.
// It is a var (not a const) only so tests can shrink it to force multiple
// batches; production code never reassigns it.
var projectExportReadBatch = 500

// maxVerificationEntrySize caps how much of one archive entry the read-back
// verification buffers. Entries are produced by this same process, so anything
// larger is corrupt. Sized generously above realistic attachment blobs.
const maxVerificationEntrySize = 8 << 30 // 8 GiB

// exportProjectManifest is the manifest.json entry of a project export. It is
// written last, so every checksum and count it states refers to bytes already
// inside the archive.
type exportProjectManifest struct {
	// FormatVersion identifies the archive layout (ProjectExportFormatVersion).
	FormatVersion int `json:"format_version"`
	// VikunjaVersion is the server version that built the archive.
	VikunjaVersion string `json:"vikunja_version"`
	// GeneratedAt is when the archive was finished (UTC).
	GeneratedAt time.Time `json:"generated_at"`
	// Project states which project the archive contains.
	Project exportManifestObject `json:"project"`
	// IncludeAttachments says whether the files/ directory is part of the archive.
	IncludeAttachments bool `json:"include_attachments"`
	// Counts lets a consumer prove the archive is complete before importing.
	Counts exportManifestCounts `json:"counts"`
	// Files contains one integrity record per stored blob, keyed by its files/ path.
	Files []exportManifestFile `json:"files"`
	// DataChecksum is the SHA-256 of the data.json bytes stored in the archive.
	DataChecksum string `json:"data_checksum"`
	// DataSize is the byte length of data.json.
	DataSize int64 `json:"data_size"`
}

// exportManifestObject carries the identity of an exported object. The id is
// the numeric primary key; the type is the table/resource name.
type exportManifestObject struct {
	Type string `json:"type"`
	ID   int64  `json:"id"`
}

// exportManifestCounts lists how many objects of each kind the archive holds.
// A consumer must see exactly these objects in data.json.
type exportManifestCounts struct {
	Tasks       int `json:"tasks"`
	Comments    int `json:"comments"`
	Relations   int `json:"relations"`
	Attachments int `json:"attachments"`
	Files       int `json:"files"`
}

// exportManifestFile is the per-blob integrity record in the manifest.
type exportManifestFile struct {
	// Path is the entry name inside the zip, always files/<file id>.
	Path string `json:"path"`
	// FileID is the id of the files-table row the bytes belong to.
	FileID int64 `json:"file_id"`
	// Name is the original upload name (also in data.json, restated for standalone manifest checks).
	Name string `json:"name"`
	// Mime is the detected mime type of the stored blob.
	Mime string `json:"mime"`
	// Size is the number of bytes the zip entry must have.
	Size int64 `json:"size"`
	// SHA256 is the hash of the uncompressed blob bytes.
	SHA256 string `json:"sha256"`
}

// exportProjectData is the data.json payload.
type exportProjectData struct {
	Project *Project             `json:"project"`
	Tasks   []*exportProjectTask `json:"tasks"`
}

// exportProjectTask is one task with the objects that hang off it. Relations
// point at tasks by id instead of inlining full objects, matching the shape of
// the user data export.
type exportProjectTask struct {
	*TaskWithComments
	Attachments  []*TaskAttachment                 `json:"attachments"`
	RelatedTasks map[RelationKind][]*exportTaskRef `json:"related_tasks"`
}

// exportTaskRef is a pointer to a related task.
type exportTaskRef struct {
	ID        int64 `json:"id"`
	ProjectID int64 `json:"project_id"`
}

// ProjectExportOptions controls a project export.
type ProjectExportOptions struct {
	// IncludeAttachments adds the raw attachment blobs under files/ to the archive.
	// When false, only attachment metadata is exported.
	IncludeAttachments bool
}

// ProjectExportResult is the finished, ready-to-stream archive. The caller must
// call Close (it deletes the spooled temp file).
type ProjectExportResult struct {
	// File is the readable, seekable archive. Closed by Close.
	File *os.File
	// Size is the archive's byte length.
	Size int64
	// ModTime is the archive's last-modified time, used for download headers.
	ModTime time.Time
	// Filename is a suggested download name.
	Filename string
}

// Close removes the spooled archive and closes its handle.
func (r *ProjectExportResult) Close() error {
	if r == nil || r.File == nil {
		return nil
	}
	name := r.File.Name()
	if err := r.File.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// projectExportFaultInjection, when non-nil, is invoked after each attachment
// blob has been written so tests can force a mid-export failure without
// standing up a failing storage backend. Production code never sets it.
var projectExportFaultInjection func(attachmentID int64) error

// ExportProject builds a complete, self-describing zip archive of one project.
//
// The caller is responsible for the project read-permission check (the v2
// handler calls Project.CanRead before invoking this). Reads are bounded: tasks
// are paged in projectExportReadBatch batches and every related collection is
// fetched per batch. Nothing is delivered unless the whole archive — every
// visible task, its comments, relations, attachment metadata and, when
// requested, every attachment blob — was written and verified; any failure
// removes the partial archive and returns an error.
func ExportProject(s *xorm.Session, a web.Auth, projectID int64, opts ProjectExportOptions) (result *ProjectExportResult, err error) {
	archive, err := os.CreateTemp("", "vikunja-project-export-*.zip")
	if err != nil {
		return nil, fmt.Errorf("error creating project export temp file: %w", err)
	}
	tmpFilename := archive.Name()
	// The success path closes the file itself and hands the path back; this
	// cleanup only runs on failure.
	success := false
	defer func() {
		if !success {
			_ = archive.Close()
			_ = os.Remove(tmpFilename) // #nosec G703 -- path from an internally created temp file
		}
	}()

	data, manifest, err := buildProjectExportData(s, a, projectID, opts)
	if err != nil {
		return nil, err
	}

	if err := writeProjectExportArchive(archive, data, manifest, s, opts.IncludeAttachments); err != nil {
		return nil, err
	}

	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := verifyProjectExportArchive(archive, manifest); err != nil {
		return nil, err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	stat, err := archive.Stat()
	if err != nil {
		return nil, err
	}
	success = true
	return &ProjectExportResult{
		File:     archive,
		Size:     stat.Size(),
		ModTime:  stat.ModTime(),
		Filename: fmt.Sprintf("vikunja-project-%d-export.zip", projectID),
	}, nil
}

// writeProjectExportArchive serializes data.json, the optional blobs and then
// manifest.json into archive. The manifest is intentionally written last so its
// checksums and counts only ever describe entries already in the archive.
func writeProjectExportArchive(archive *os.File, data *exportProjectData, manifest *exportProjectManifest, s *xorm.Session, includeAttachments bool) error {
	zw := zip.NewWriter(archive)

	rawData, err := json.Marshal(data)
	if err != nil {
		_ = zw.Close()
		return err
	}
	dataHash := sha256.Sum256(rawData)
	manifest.DataChecksum = hex.EncodeToString(dataHash[:])
	manifest.DataSize = int64(len(rawData))
	if err := utils.WriteBytesToZip(projectExportDataName, rawData, zw); err != nil {
		_ = zw.Close()
		return fmt.Errorf("error writing %s: %w", projectExportDataName, err)
	}

	if includeAttachments {
		if err := writeProjectExportBlobs(s, zw, data, manifest); err != nil {
			_ = zw.Close()
			return err
		}
	}

	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = zw.Close()
		return err
	}
	if err := utils.WriteBytesToZip(projectExportManifestName, rawManifest, zw); err != nil {
		_ = zw.Close()
		return fmt.Errorf("error writing %s: %w", projectExportManifestName, err)
	}

	if err := zw.Close(); err != nil {
		return ErrProjectExportIncomplete{Err: fmt.Errorf("closing the archive: %w", err)}
	}

	stat, err := archive.Stat()
	if err != nil {
		return err
	}
	if stat.Size() == 0 {
		return ErrProjectExportIncomplete{Err: errors.New("the finished archive is empty")}
	}
	return nil
}

// buildProjectExportData performs the bounded reads and assembles the data.json
// payload plus a manifest skeleton (checksums are filled in by the caller).
func buildProjectExportData(s *xorm.Session, a web.Auth, projectID int64, opts ProjectExportOptions) (*exportProjectData, *exportProjectManifest, error) {
	project, err := GetProjectSimpleByID(s, projectID)
	if err != nil {
		return nil, nil, err
	}

	manifest := &exportProjectManifest{
		FormatVersion:      ProjectExportFormatVersion,
		VikunjaVersion:     version.Version,
		GeneratedAt:        time.Now().UTC(),
		Project:            exportManifestObject{Type: "project", ID: projectID},
		IncludeAttachments: opts.IncludeAttachments,
	}

	// Re-check read access against the hydrated row. The handler already ran
	// CanRead once; this second check covers a permission change between that
	// check and the export's reads and makes the model function safe to call on
	// its own. Denial is an explicit failure, never a silently empty archive.
	canRead, _, err := project.CanRead(s, a)
	if err != nil {
		return nil, nil, err
	}
	if !canRead {
		return nil, nil, ErrGenericForbidden{}
	}

	tasks, err := readProjectTasksInBatches(s, a, projectID)
	if err != nil {
		return nil, nil, err
	}

	exported := make([]*exportProjectTask, 0, len(tasks))
	taskIDs := make([]int64, 0, len(tasks))
	for _, t := range tasks {
		taskIDs = append(taskIDs, t.ID)
	}

	commentsByTask, commentCount, err := readProjectComments(s, taskIDs)
	if err != nil {
		return nil, nil, err
	}

	relationCount := countVisibleRelations(tasks)

	attachments, attachmentCount, err := readProjectAttachments(s, taskIDs, opts.IncludeAttachments)
	if err != nil {
		return nil, nil, err
	}

	for _, t := range tasks {
		et := &exportProjectTask{
			TaskWithComments: &TaskWithComments{Task: *t},
			Attachments:      attachments[t.ID],
			RelatedTasks:     t.relatedTasksToExport(),
		}
		et.Comments = commentsByTask[t.ID]
		exported = append(exported, et)
	}

	manifest.Counts = exportManifestCounts{
		Tasks:       len(tasks),
		Comments:    commentCount,
		Relations:   relationCount,
		Attachments: attachmentCount,
		Files:       len(manifest.Files),
	}

	return &exportProjectData{
		Project: project,
		Tasks:   exported,
	}, manifest, nil
}

// readProjectTasksInBatches pages through the project's visible tasks in fixed
// batches so memory stays bounded regardless of the project's task count. The
// dbTaskSearcher already enforces visibility: only tasks in projects the caller
// can read come back.
func readProjectTasksInBatches(s *xorm.Session, a web.Auth, projectID int64) ([]*Task, error) {
	searcher := &dbTaskSearcher{s: s, a: a}
	var all []*Task
	page := 1
	for {
		opts := &taskSearchOptions{
			projectIDs: []int64{projectID},
			page:       page,
			perPage:    projectExportReadBatch,
			sortby: []*sortParam{{
				sortBy:  taskPropertyID,
				orderBy: orderAscending,
			}},
		}
		batch, total, err := searcher.Search(opts)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}

		taskMap := make(map[int64]*Task, len(batch))
		for _, t := range batch {
			taskMap[t.ID] = t
		}
		// Hydrates assignees, labels, attachments metadata, related tasks and the
		// other per-task collections, in bounded per-batch queries.
		if err := addMoreInfoToTasks(s, taskMap, a, nil, nil); err != nil {
			return nil, err
		}
		all = append(all, batch...)

		if int64(len(all)) >= total || len(batch) < projectExportReadBatch {
			break
		}
		page++
	}
	return all, nil
}

// readProjectComments returns all comments of the exported tasks grouped by
// task id, in bounded batches.
func readProjectComments(s *xorm.Session, taskIDs []int64) (map[int64][]*TaskComment, int, error) {
	byTask := make(map[int64][]*TaskComment)
	if len(taskIDs) == 0 {
		return byTask, 0, nil
	}

	total := 0
	for start := 0; start < len(taskIDs); start += projectExportReadBatch {
		end := min(start+projectExportReadBatch, len(taskIDs))
		comments := []*TaskComment{}
		err := s.
			Join("INNER", "tasks", "tasks.id = task_comments.task_id").
			In("tasks.id", taskIDs[start:end]).
			And("tasks.deleted_at IS NULL").
			Find(&comments)
		if err != nil {
			return nil, 0, err
		}
		for _, c := range comments {
			byTask[c.TaskID] = append(byTask[c.TaskID], c)
		}
		total += len(comments)
	}
	return byTask, total, nil
}

// countVisibleRelations counts the relation edges that survived visibility
// filtering. addRelatedTasksToTasks (run inside addMoreInfoToTasks) drops edges
// pointing at tasks the caller cannot read, so the hydrated RelatedTasks maps
// already are the exportable set; the raw task_relations rows must not be
// counted directly or the manifest would promise relations the data omits.
func countVisibleRelations(tasks []*Task) int {
	count := 0
	for _, t := range tasks {
		for _, related := range t.RelatedTasks {
			count += len(related)
		}
	}
	return count
}

// readProjectAttachments loads attachment metadata (including the file row) for
// all exported tasks in bounded batches. When blobs are requested, every
// referenced file must exist: a missing metadata row or stored blob fails the
// export instead of being skipped.
func readProjectAttachments(s *xorm.Session, taskIDs []int64, includeBlobs bool) (map[int64][]*TaskAttachment, int, error) {
	byTask := make(map[int64][]*TaskAttachment)
	if len(taskIDs) == 0 {
		return byTask, 0, nil
	}

	all := []*TaskAttachment{}
	for start := 0; start < len(taskIDs); start += projectExportReadBatch {
		end := min(start+projectExportReadBatch, len(taskIDs))
		batch, err := getTaskAttachmentsByTaskIDs(s, taskIDs[start:end])
		if err != nil {
			return nil, 0, err
		}
		all = append(all, batch...)
	}

	for _, ta := range all {
		if ta.File == nil || ta.File.ID == 0 {
			return nil, 0, ErrProjectExportAttachmentMissing{AttachmentID: ta.ID, FileID: ta.FileID}
		}
		if includeBlobs {
			// Probe the blob while a bounded number of attachments is in play.
			// LoadFileByID opens the stored object; a missing blob is reported as
			// files.ErrFileDoesNotExist and turned into an explicit export failure.
			if err := ta.File.LoadFileByID(); err != nil {
				if files.IsErrFileDoesNotExist(err) {
					return nil, 0, ErrProjectExportAttachmentMissing{AttachmentID: ta.ID, FileID: ta.FileID}
				}
				return nil, 0, err
			}
			_ = ta.File.File.Close()
			ta.File.File = nil
		}
		byTask[ta.TaskID] = append(byTask[ta.TaskID], ta)
	}
	return byTask, len(all), nil
}

// writeProjectExportBlobs streams every attachment's bytes into the zip under
// files/<file id>, hashing them as they pass through. Blobs are streamed one at
// a time and closed immediately, so memory does not grow with attachment count
// or size. Any failure aborts the whole export.
func writeProjectExportBlobs(s *xorm.Session, zw *zip.Writer, data *exportProjectData, manifest *exportProjectManifest) error {
	seen := make(map[int64]bool)
	for _, t := range data.Tasks {
		for _, ta := range t.Attachments {
			if seen[ta.FileID] {
				continue
			}
			seen[ta.FileID] = true

			f := &files.File{ID: ta.FileID}
			if err := f.LoadFileMetaByID(s); err != nil {
				if files.IsErrFileDoesNotExist(err) {
					return ErrProjectExportAttachmentMissing{AttachmentID: ta.ID, FileID: ta.FileID}
				}
				return err
			}
			if err := f.LoadFileByID(); err != nil {
				if files.IsErrFileDoesNotExist(err) {
					return ErrProjectExportAttachmentMissing{AttachmentID: ta.ID, FileID: ta.FileID}
				}
				return err
			}

			entryPath := projectExportFilesPrefix + fmt.Sprintf("%d", f.ID)
			header := &zip.FileHeader{
				Name:   entryPath,
				Method: utils.CompressionUsed,
			}
			writer, err := zw.CreateHeader(header)
			if err != nil {
				_ = f.File.Close()
				return err
			}
			hasher := sha256.New()
			written, err := io.Copy(io.MultiWriter(writer, hasher), f.File)
			_ = f.File.Close()
			if err != nil {
				return ErrProjectExportIncomplete{Err: fmt.Errorf("writing attachment %d (file %d): %w", ta.ID, f.ID, err)}
			}
			if f.Size > 0 && uint64(written) != f.Size {
				return ErrProjectExportIncomplete{Err: fmt.Errorf(
					"attachment %d (file %d) wrote %d bytes, expected %d", ta.ID, f.ID, written, f.Size)}
			}

			manifest.Files = append(manifest.Files, exportManifestFile{
				Path:   entryPath,
				FileID: f.ID,
				Name:   f.Name,
				Mime:   f.Mime,
				Size:   written,
				SHA256: hex.EncodeToString(hasher.Sum(nil)),
			})
			manifest.Counts.Files = len(manifest.Files)

			if projectExportFaultInjection != nil {
				if err := projectExportFaultInjection(ta.ID); err != nil {
					return ErrProjectExportIncomplete{Err: err}
				}
			}
		}
	}
	return nil
}

// verifyProjectExportArchive re-opens the finished zip from disk and checks
// every manifest record against the actual entries, so a truncated or corrupt
// archive can never be handed to the caller.
func verifyProjectExportArchive(archive *os.File, manifest *exportProjectManifest) error {
	stat, err := archive.Stat()
	if err != nil {
		return err
	}
	reader, err := zip.NewReader(archive, stat.Size())
	if err != nil {
		return ErrProjectExportIncomplete{Err: fmt.Errorf("reading back the archive: %w", err)}
	}

	entries := make(map[string]*zip.File, len(reader.File))
	for _, f := range reader.File {
		entries[f.Name] = f
	}

	dataEntry, ok := entries[projectExportDataName]
	if !ok {
		return ErrProjectExportIncomplete{Err: fmt.Errorf("the archive is missing %s", projectExportDataName)}
	}
	if dataEntry.UncompressedSize64 != uint64(manifest.DataSize) {
		return ErrProjectExportIncomplete{Err: fmt.Errorf(
			"%s size %d does not match manifest %d", projectExportDataName, dataEntry.UncompressedSize64, manifest.DataSize)}
	}
	rawData, err := readZipEntry(dataEntry)
	if err != nil {
		return ErrProjectExportIncomplete{Err: err}
	}
	dataHash := sha256.Sum256(rawData)
	if hex.EncodeToString(dataHash[:]) != manifest.DataChecksum {
		return ErrProjectExportIncomplete{Err: errors.New("data.json checksum mismatch")}
	}

	if _, ok := entries[projectExportManifestName]; !ok {
		return ErrProjectExportIncomplete{Err: fmt.Errorf("the archive is missing %s", projectExportManifestName)}
	}

	for _, recorded := range manifest.Files {
		entry, ok := entries[recorded.Path]
		if !ok {
			return ErrProjectExportIncomplete{Err: fmt.Errorf("the archive is missing %s", recorded.Path)}
		}
		if entry.UncompressedSize64 != uint64(recorded.Size) {
			return ErrProjectExportIncomplete{Err: fmt.Errorf(
				"%s size %d does not match manifest %d", recorded.Path, entry.UncompressedSize64, recorded.Size)}
		}
		blob, err := readZipEntry(entry)
		if err != nil {
			return ErrProjectExportIncomplete{Err: err}
		}
		if checksum := sha256Bytes(blob); checksum != recorded.SHA256 {
			return ErrProjectExportIncomplete{Err: fmt.Errorf("%s checksum mismatch", recorded.Path)}
		}
	}
	return nil
}

func readZipEntry(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", f.Name, err)
	}
	defer rc.Close()

	declared := f.UncompressedSize64
	if declared > maxVerificationEntrySize {
		return nil, fmt.Errorf("%s is larger than the %d byte verification limit", f.Name, maxVerificationEntrySize)
	}
	// Read at most declared+1 bytes: more than the header promised means the
	// entry is malformed (or a decompression bomb).
	data, err := io.ReadAll(io.LimitReader(rc, int64(declared)+1)) // #nosec G115 -- guarded by maxVerificationEntrySize above
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", f.Name, err)
	}
	if uint64(len(data)) > declared {
		return nil, fmt.Errorf("%s exceeds its declared size", f.Name)
	}
	return data, nil
}

func sha256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// relatedTasksToExport converts the hydrated RelatedTasks map into the compact
// id references the archive uses.
func (t *Task) relatedTasksToExport() map[RelationKind][]*exportTaskRef {
	out := make(map[RelationKind][]*exportTaskRef, len(t.RelatedTasks))
	for kind, related := range t.RelatedTasks {
		for _, rt := range related {
			out[kind] = append(out[kind], &exportTaskRef{ID: rt.ID, ProjectID: rt.ProjectID})
		}
	}
	return out
}
