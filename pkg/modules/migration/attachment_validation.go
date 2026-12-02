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

package migration

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// sniffLen is how much of a downloaded attachment we look at to tell html from a real file.
const sniffLen = 512

// Path segments which mark a url as an authentication endpoint rather than a file.
var loginPathSegments = map[string]bool{
	"login":        true,
	"log-in":       true,
	"signin":       true,
	"sign-in":      true,
	"auth":         true,
	"authenticate": true,
	"oauth":        true,
	"sso":          true,
	"session":      true,
}

// validateDownloadedAttachment checks the response a download ended at against the file the
// source declared. Hosts answer expired or unauthenticated attachment urls with a login page -
// status 200 or a redirect - and that html must not be stored as the attachment.
func validateDownloadedAttachment(path string, meta downloadMeta, originalURL, name, declaredMime string) error {
	declaredHTML := strings.Contains(strings.ToLower(declaredMime), "html") ||
		hasHTMLExtension(name)

	// A redirect to a login page means the file host refused the download.
	if meta.finalURL != "" && meta.finalURL != originalURL && isLoginURL(meta.finalURL) {
		return &ErrAttachmentContentMismatch{Name: name, Reason: "the download was redirected to a login page"}
	}

	if declaredHTML {
		return nil
	}

	if mediaType, _, err := mime.ParseMediaType(meta.contentType); err == nil && mediaType == "text/html" {
		return &ErrAttachmentContentMismatch{Name: name, Reason: "the response is an html page, not the declared " + declaredMime}
	}

	// Some hosts serve the login page with a generic content type, so sniff the content too.
	head, err := readHead(path)
	if err != nil {
		return &ErrSpoolFailed{Err: err}
	}
	if len(head) > 0 && strings.HasPrefix(http.DetectContentType(head), "text/html") {
		return &ErrAttachmentContentMismatch{Name: name, Reason: "the content is an html page, not the declared " + declaredMime}
	}

	return nil
}

func hasHTMLExtension(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm":
		return true
	}
	return false
}

func isLoginURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	for segment := range strings.SplitSeq(strings.ToLower(parsed.Path), "/") {
		if loginPathSegments[segment] {
			return true
		}
	}
	return false
}

func readHead(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // The path is our own spool file
	if err != nil {
		return nil, err
	}
	defer f.Close()

	buf := make([]byte, sniffLen)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}
