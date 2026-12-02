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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sha256 of the fixed upload stream below, so the test pins the hash
// independently of the implementation under test.
var (
	fixedUploadContent  = []byte("The quick brown fox jumps over the lazy dog")
	fixedUploadChecksum = "d7a8fbb307d7809469ca9abcb0082e4f8d5651e46d3cdb762d02d0bf37c9e592"
)

func fixedUpload(key string) *AttachmentToUpload {
	return &AttachmentToUpload{
		Reader:         bytes.NewReader(fixedUploadContent),
		Filename:       "fixed.bin",
		Size:           uint64(len(fixedUploadContent)),
		IdempotencyKey: key,
	}
}

func uploadOne(t *testing.T, u *user.User, taskID int64, upload *AttachmentToUpload) ([]*TaskAttachment, []error) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	success, failures, err := UploadTaskAttachments(context.Background(), s, u, taskID, []*AttachmentToUpload{upload})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	return success, failures
}

func countKeyedAttachments(t *testing.T, taskID int64, key string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Where("task_id = ? AND idempotency_key = ?", taskID, key).Count(&TaskAttachment{})
	require.NoError(t, err)
	_ = s.Rollback()
	return count
}

func countFileRows(t *testing.T) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Count(&files.File{})
	require.NoError(t, err)
	_ = s.Rollback()
	return count
}

func TestTaskAttachment_Checksum(t *testing.T) {
	u := &user.User{ID: 1}

	t.Run("upload computes and returns the sha256 of the stream", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		success, failures := uploadOne(t, u, 1, fixedUpload(""))
		require.Empty(t, failures)
		require.Len(t, success, 1)
		assert.Equal(t, fixedUploadChecksum, success[0].File.Checksum,
			"the checksum must be the pinned sha256 of the uploaded bytes")
	})

	t.Run("checksum is persisted and returned by ReadAll", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		success, failures := uploadOne(t, u, 1, fixedUpload(""))
		require.Empty(t, failures)
		require.Len(t, success, 1)

		s := db.NewSession()
		defer s.Close()
		ta := &TaskAttachment{TaskID: 1}
		result, _, _, err := ta.ReadAll(s, u, "", 1, 50)
		require.NoError(t, err)
		attachments := result.([]*TaskAttachment)

		var found *TaskAttachment
		for _, a := range attachments {
			if a.ID == success[0].ID {
				found = a
			}
		}
		require.NotNil(t, found, "the uploaded attachment must appear in ReadAll")
		require.NotNil(t, found.File)
		assert.Equal(t, fixedUploadChecksum, found.File.Checksum)
	})

	t.Run("stored blob hashes to the recorded checksum", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		success, failures := uploadOne(t, u, 1, fixedUpload(""))
		require.Empty(t, failures)
		require.Len(t, success, 1)

		file := &files.File{ID: success[0].FileID}
		require.NoError(t, file.LoadFileByID())
		defer func() { _ = file.File.Close() }()
		stored, err := io.ReadAll(file.File)
		require.NoError(t, err)

		sum := sha256.Sum256(stored)
		assert.Equal(t, fixedUploadChecksum, hex.EncodeToString(sum[:]),
			"the bytes in storage must hash to the checksum recorded at upload")
		assert.Equal(t, fixedUploadContent, stored)
	})
}

func TestTaskAttachment_IdempotencyKey(t *testing.T) {
	u := &user.User{ID: 1}

	t.Run("retry with the same key returns the same attachment", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		first, failures := uploadOne(t, u, 1, fixedUpload("retry-key"))
		require.Empty(t, failures)
		require.Len(t, first, 1)

		second, failures := uploadOne(t, u, 1, fixedUpload("retry-key"))
		require.Empty(t, failures)
		require.Len(t, second, 1)

		assert.Equal(t, first[0].ID, second[0].ID, "a retried key must return the original attachment")
		assert.Equal(t, first[0].FileID, second[0].FileID)
		assert.Equal(t, fixedUploadChecksum, second[0].File.Checksum)
		require.NotNil(t, second[0].IdempotencyKey)
		assert.Equal(t, "retry-key", *second[0].IdempotencyKey)
		assert.True(t, first[0].Created.Equal(second[0].Created), "both responses must carry the same creation timestamp")
		assert.Equal(t, first[0].CreatedByID, second[0].CreatedByID)

		assert.Equal(t, int64(1), countKeyedAttachments(t, 1, "retry-key"),
			"a retried key must not store the file twice")
	})

	t.Run("concurrent retries with the same key store exactly one attachment", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		filesBefore := countFileRows(t)

		const retries = 8
		var wg sync.WaitGroup
		results := make([]*TaskAttachment, retries)
		errs := make([]error, retries)
		for i := range retries {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := db.NewSession()
				defer s.Close()
				success, failures, err := UploadTaskAttachments(context.Background(), s, u, 1, []*AttachmentToUpload{fixedUpload("concurrent-key")})
				if err == nil && len(failures) > 0 {
					err = failures[0]
				}
				if err == nil {
					err = s.Commit()
				}
				if err == nil && len(success) == 1 {
					results[i] = success[0]
				}
				errs[i] = err
			}()
		}
		wg.Wait()

		for i, err := range errs {
			require.NoErrorf(t, err, "retry %d failed", i)
		}
		for i, attachment := range results {
			require.NotNilf(t, attachment, "retry %d returned no attachment", i)
			assert.Equal(t, results[0].ID, attachment.ID, "every concurrent retry must return the same attachment")
			assert.Equal(t, results[0].FileID, attachment.FileID)
			assert.Equal(t, fixedUploadChecksum, attachment.File.Checksum)
		}

		assert.Equal(t, int64(1), countKeyedAttachments(t, 1, "concurrent-key"))
		assert.Equal(t, filesBefore+1, countFileRows(t),
			"concurrent same-key retries must store exactly one file")
	})

	t.Run("different keys store independent attachments of identical content", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		first, failures := uploadOne(t, u, 1, fixedUpload("key-a"))
		require.Empty(t, failures)
		second, failures := uploadOne(t, u, 1, fixedUpload("key-b"))
		require.Empty(t, failures)

		require.Len(t, first, 1)
		require.Len(t, second, 1)
		assert.NotEqual(t, first[0].ID, second[0].ID)
		assert.Equal(t, fixedUploadChecksum, first[0].File.Checksum)
		assert.Equal(t, fixedUploadChecksum, second[0].File.Checksum)
	})

	t.Run("uploads without a key are never deduplicated", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		first, failures := uploadOne(t, u, 1, fixedUpload(""))
		require.Empty(t, failures)
		second, failures := uploadOne(t, u, 1, fixedUpload(""))
		require.Empty(t, failures)

		require.Len(t, first, 1)
		require.Len(t, second, 1)
		assert.NotEqual(t, first[0].ID, second[0].ID,
			"identical content without a key must stay two independent attachments")
		assert.Nil(t, first[0].IdempotencyKey)
		assert.Nil(t, second[0].IdempotencyKey)
	})

	t.Run("the same key on another task is independent", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		first, failures := uploadOne(t, u, 1, fixedUpload("shared-key"))
		require.Empty(t, failures)
		second, failures := uploadOne(t, u, 2, fixedUpload("shared-key"))
		require.Empty(t, failures)

		require.Len(t, first, 1)
		require.Len(t, second, 1)
		assert.NotEqual(t, first[0].ID, second[0].ID,
			"the idempotency key is scoped to its task")
	})

	t.Run("a failed upload leaves no record behind", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		filesBefore := countFileRows(t)

		broken := fixedUpload("failing-key")
		broken.Reader = &failOnSaveReader{inner: bytes.NewReader(fixedUploadContent)}
		success, failures := uploadOne(t, u, 1, broken)
		assert.Empty(t, success)
		require.Len(t, failures, 1)

		assert.Equal(t, int64(0), countKeyedAttachments(t, 1, "failing-key"),
			"a failed upload must not leave an attachment a retry could mistake for its own")
		assert.Equal(t, filesBefore, countFileRows(t),
			"a failed upload must not leave a file row behind")

		// The key stays usable: a later retry with a working stream succeeds.
		retry, failures := uploadOne(t, u, 1, fixedUpload("failing-key"))
		require.Empty(t, failures)
		require.Len(t, retry, 1)
		assert.Equal(t, fixedUploadChecksum, retry[0].File.Checksum)
	})

	t.Run("keyed upload on an inaccessible task is forbidden", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)

		// Task 34 belongs to user 13; user 1 has no access.
		s := db.NewSession()
		defer s.Close()
		_, _, err := UploadTaskAttachments(context.Background(), s, u, 34, []*AttachmentToUpload{fixedUpload("forbidden-key")})
		require.ErrorIs(t, err, ErrGenericForbidden{})
		_ = s.Rollback()

		assert.Equal(t, int64(0), countKeyedAttachments(t, 34, "forbidden-key"))
	})
}

// failOnSaveReader survives mime detection and size measurement, then fails
// every read once the storage backend seeks to the start to write — the same
// place a network or disk failure would surface during a real upload.
type failOnSaveReader struct {
	inner        *bytes.Reader
	seeksToStart int
}

func (r *failOnSaveReader) Read(p []byte) (int, error) {
	// Seeks to start: 1 after mime detection, 2 while measuring, then the
	// storage backend's own seek before it writes.
	if r.seeksToStart >= 4 {
		return 0, errors.New("read failed mid-upload")
	}
	return r.inner.Read(p)
}

func (r *failOnSaveReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.inner.Seek(offset, whence)
	if err == nil && pos == 0 {
		r.seeksToStart++
	}
	return pos, err
}
