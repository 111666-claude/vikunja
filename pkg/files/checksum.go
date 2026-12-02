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

package files

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
)

// hashingReadSeeker hashes everything read from the underlying reader while it
// is streamed to storage, so the checksum is computed in the upload stream
// instead of a separate pass. All storage backends seek to the start before
// reading; a seek back to the start resets the hash so a re-read (for example
// a backend retry) still produces the checksum of the full content. Seeking
// anywhere else makes the result meaningless — no backend does that on write.
type hashingReadSeeker struct {
	inner io.ReadSeeker
	hash  hash.Hash
}

func newHashingReadSeeker(inner io.ReadSeeker) *hashingReadSeeker {
	return &hashingReadSeeker{inner: inner, hash: sha256.New()}
}

func (h *hashingReadSeeker) Read(p []byte) (int, error) {
	n, err := h.inner.Read(p)
	// hash.Hash never returns an error.
	_, _ = h.hash.Write(p[:n])
	return n, err
}

func (h *hashingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	pos, err := h.inner.Seek(offset, whence)
	if err != nil {
		return pos, err
	}
	if pos == 0 {
		h.hash.Reset()
	}
	return pos, nil
}

func (h *hashingReadSeeker) sum() string {
	return hex.EncodeToString(h.hash.Sum(nil))
}
