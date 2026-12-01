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

package kaneo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"code.dny.dev/ssrf"
	"code.vikunja.io/api/pkg/modules/migration"
	"code.vikunja.io/api/pkg/utils"
)

type client struct {
	baseURL, token          string
	http                    *http.Client
	bytesLeft, entitiesLeft int64
}

func newClient(rawURL, token string) (*client, error) {
	if strings.TrimSpace(rawURL) == "" || strings.TrimSpace(token) == "" {
		return nil, ErrInvalidConfig
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, ErrNoKaneo
	}
	u.User = nil
	u.Fragment = ""
	u.RawQuery = ""
	u.ForceQuery = false
	u.Path = strings.TrimRight(strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/api"), "/") + "/api"
	u.RawPath = ""
	hc := utils.NewSSRFSafeHTTPClient()
	hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if !strings.EqualFold(r.URL.Host, u.Host) || r.URL.Scheme != u.Scheme || len(via) >= 10 {
			return migration.ErrRedirectRefused
		}
		return nil
	}
	return &client{baseURL: u.String(), token: token, http: hc, bytesLeft: 128 << 20, entitiesLeft: 50000}, nil
}

func (c *client) request(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", c.token)
	resp, err := c.http.Do(req) //nolint:gosec // Uses the SSRF-safe transport.
	if err != nil {
		if errors.Is(err, ssrf.ErrProhibitedIP) {
			return nil, ErrHostNotAllowed
		}
		return nil, ErrUnreachable
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrInvalidCredentials
	}
	return nil, migration.NewErrUpstreamRequestFailed("kaneo", resp.StatusCode, "")
}

func (c *client) get(ctx context.Context, path string, out any) error {
	resp, err := c.request(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	limit := min(int64(4<<20), c.bytesLeft)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	c.bytesLeft -= int64(len(raw))
	if int64(len(raw)) > limit {
		return budgetExceeded("response bytes")
	}
	if err != nil {
		return err
	}

	// Charge objects before allocating slices of upstream-provided records.
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if tok == json.Delim('{') {
			c.entitiesLeft--
			if c.entitiesLeft < 0 {
				return budgetExceeded("entities")
			}
		}
	}
	return json.Unmarshal(raw, out)
}

func (c *client) workspaces(ctx context.Context) ([]workspace, error) {
	var result []workspace
	err := c.get(ctx, "/workspace", &result)
	if err != nil {
		var upstream *migration.ErrUpstreamRequestFailed
		var syntax *json.SyntaxError
		var shape *json.UnmarshalTypeError
		if (errors.As(err, &upstream) && upstream.StatusCode == http.StatusNotFound) || errors.As(err, &syntax) || errors.As(err, &shape) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrNoKaneo
		}
		return nil, err
	}
	if result == nil {
		return nil, ErrNoKaneo
	}
	for _, ws := range result {
		if ws.ID == "" || ws.Name == "" || ws.Slug == "" {
			return nil, ErrNoKaneo
		}
	}
	return result, nil
}
