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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"code.vikunja.io/api/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serve(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}
func TestKaneoCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"ok", `[{"id":"a","name":"Acme","slug":"acme"}]`, 200, nil},
		{"empty", "[]", 200, nil}, {"invalid", "", 401, ErrInvalidCredentials}, {"forbidden", "", 403, ErrInvalidCredentials},
		{"html", "<html>", 200, ErrNoKaneo}, {"json", `[{"unrelated":true}]`, 200, ErrNoKaneo}, {"null", "null", 200, ErrNoKaneo}, {"not found", "", 404, ErrNoKaneo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/prefix/api/workspace", r.URL.Path)
				assert.Equal(t, "secret", r.Header.Get("X-Api-Key"))
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			for _, suffix := range []string{"", "/", "/api", "/api/"} {
				m := Migrator{URL: srv.URL + "/prefix" + suffix, Token: "secret"}
				require.ErrorIs(t, m.CheckCredentials(), tc.want)
			}
		})
	}
	require.ErrorIs(t, (&Migrator{URL: "https://example.com"}).CheckCredentials(), ErrInvalidConfig)
	require.ErrorIs(t, (&Migrator{Token: "secret"}).CheckCredentials(), ErrInvalidConfig)
}
func TestKaneoRedirectAndBytes(t *testing.T) {
	other := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") })
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	m := Migrator{URL: srv.URL, Token: "secret"}
	require.Error(t, m.CheckCredentials())
	srv = serve(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, strings.Repeat(" ", 32)) })
	c, err := newClient(srv.URL, "token")
	require.NoError(t, err)
	c.bytesLeft = 10
	result, err := c.workspaces(context.Background())
	require.Nil(t, result)
	require.ErrorIs(t, err, utils.ErrDoNotRetry)
}
