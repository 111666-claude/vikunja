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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/user"
	"code.vikunja.io/api/pkg/web"

	"github.com/danielgtaylor/huma/v2"
)

const etagHeader = "ETag"

// listETagAlgorithmVersion namespaces the list-validator fingerprint. Bump it
// when the binding inputs or the fingerprint construction change, so an ETag
// issued by an older build can never match a validator computed by the new
// one.
const listETagAlgorithmVersion = "1"

// listQuerySignature collects the effective query parameters that shape a
// list response into a stable canonical string. The values passed in must be
// the ones the handler actually queried with — after defaults and after
// PageParams.Resolve capped per_page.
type listQuerySignature struct {
	fields []string
}

func newListQuerySignature() *listQuerySignature {
	return &listQuerySignature{}
}

func (s *listQuerySignature) add(key, value string) *listQuerySignature {
	s.fields = append(s.fields, key+"="+value)
	return s
}

// String returns the signature with keys sorted, so the order in which
// parameters were added cannot affect the validator.
func (s *listQuerySignature) String() string {
	signature := append([]string(nil), s.fields...)
	sort.Strings(signature)
	return strings.Join(signature, "&")
}

// listETagHeader computes the ETag for a list representation and evaluates
// the request's If-None-Match headers against it.
//
// The validator is a content fingerprint bound to five things:
//   - the endpoint scope (e.g. "labels"), so validators never collide across
//     resources;
//   - the authenticated principal's id — positive for users (JWT or API
//     token, both resolve to the same user) and negative for link shares —
//     so every ETag is namespaced to the caller whose visible result set it
//     describes. An ETag minted for one user can therefore never validate
//     another user's list, even when the two lists happen to be identical;
//   - the effective query signature (page, per_page, search and the resource
//     filters), so pagination and filtering participate in validation;
//   - the principal's membership-scope version (see membershipScopeVersion),
//     which changes on every direct project-share, team-membership or
//     team-project grant mutation affecting the caller — add, remove and
//     permission/admin change alike, including changes that do not alter the
//     list bodies (a label list does not carry permissions);
//   - the exact response envelope after all read-time shaping (markdown
//     conversion, owner/creator expansion, derived favorite/permission
//     state), so any change to the authorized, filtered, paged result set
//     changes the fingerprint. Project membership and visibility changes
//     that alter which labels a caller can see flow through the same
//     visibility query and change the envelope as well.
//
// On a matching If-None-Match it returns a 304 StatusError carrying the same
// ETag header. Huma skips body serialization for status 304, so the
// response has no body. Otherwise it returns the quoted ETag header value to
// place on the success response.
//
// If-None-Match is declared as a plain header field on each list input rather
// than embedding huma's conditional.Params: combining that embedded
// resolver-bearing struct with ListParams (whose PageParams also implements
// Huma's Resolver) changes Huma's resolver dispatch and the per_page cap
// stops running. The INM matching here mirrors the semantics of
// conditional.Params.PreconditionFailed for the read case.
func listETagHeader(ifNoneMatch []string, scope string, a web.Auth, querySig, scopeVersion string, envelope any) (string, error) {
	raw, err := fingerprintListETag(scope, a.GetID(), querySig, scopeVersion, envelope)
	if err != nil {
		return "", err
	}
	etag := `"` + raw + `"`
	if ifNoneMatchMatches(ifNoneMatch, raw) {
		// RFC 9110 §15.4.6: a 304 response SHOULD generate an ETag matching
		// the selected representation. Attach it to the status error so
		// Huma's error path sets the header before writing the status; the
		// 304 body is skipped by Huma's writer.
		return "", huma.ErrorWithHeaders(huma.Status304NotModified(), http.Header{etagHeader: []string{etag}})
	}
	return etag, nil
}

// ifNoneMatchMatches reports whether any supplied If-None-Match value matches
// the current (unquoted, strong) validator. It accepts the special "*" token
// and tolerates the weak prefix and surrounding quotes exactly like Huma's
// conditional package. Header values may carry a comma-separated list; the
// validators this server mints are hex-only with no commas, so splitting is
// safe for the values clients echo back.
func ifNoneMatchMatches(values []string, current string) bool {
	for _, value := range values {
		for _, candidate := range strings.Split(value, ",") {
			trimmed := trimETagValidator(candidate)
			if trimmed == "" {
				continue
			}
			if trimmed == "*" {
				return current != ""
			}
			if trimmed == current {
				return true
			}
		}
	}
	return false
}

// trimETagValidator removes the optional W/ weak prefix and the surrounding
// double quotes from an ETag, matching conditional.trimETag.
func trimETagValidator(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "W/") && len(value) > 2 {
		value = value[2:]
	}
	return strings.Trim(value, `"`)
}

// membershipScopeVersion returns a compact, stable fingerprint of the
// membership and sharing rows that determine a human caller's project/label/
// user visibility. It is deliberately scoped to the caller's own grants, so
// mutations affecting other users never perturb this validator.
//
// Each tuple is (row count, max id, mutable-column sum): counts and max ids
// move on insert/delete; the permission/admin sums move on in-place updates
// (e.g. a share permission changed from read to admin), which is the
// "member modified" invalidation the cache contract requires even when the
// list response itself does not expose the new permission.
//
// The query uses only scalar subqueries with COUNT/MAX/SUM/COALESCE/CASE,
// which are valid on every supported database (SQLite, MySQL, PostgreSQL).
// Non-user principals (link shares carry a negative, non-user auth id) have
// their single-project scope covered by the envelope fingerprint instead.
func membershipScopeVersion(a web.Auth) string {
	u, ok := a.(*user.User)
	if !ok || u.ID < 1 {
		return "principal=other"
	}

	s := db.NewReadSession()
	defer s.Close()

	var row struct {
		UpCount    int64 `xorm:"up_count"`
		UpMaxID    int64 `xorm:"up_max_id"`
		UpPermSum  int64 `xorm:"up_perm_sum"`
		TmCount    int64 `xorm:"tm_count"`
		TmMaxID    int64 `xorm:"tm_max_id"`
		TmAdminSum int64 `xorm:"tm_admin_sum"`
		TpCount    int64 `xorm:"tp_count"`
		TpMaxID    int64 `xorm:"tp_max_id"`
		TpPermSum  int64 `xorm:"tp_perm_sum"`
	}
	const query = `
SELECT
  (SELECT COUNT(*) FROM users_projects WHERE user_id = ?) AS up_count,
  (SELECT COALESCE(MAX(id), 0) FROM users_projects WHERE user_id = ?) AS up_max_id,
  (SELECT COALESCE(SUM(permission), 0) FROM users_projects WHERE user_id = ?) AS up_perm_sum,
  (SELECT COUNT(*) FROM team_members WHERE user_id = ?) AS tm_count,
  (SELECT COALESCE(MAX(id), 0) FROM team_members WHERE user_id = ?) AS tm_max_id,
  (SELECT COALESCE(SUM(CASE WHEN admin THEN 1 ELSE 0 END), 0) FROM team_members WHERE user_id = ?) AS tm_admin_sum,
  (SELECT COUNT(*) FROM team_projects WHERE team_id IN (SELECT team_id FROM team_members WHERE user_id = ?)) AS tp_count,
  (SELECT COALESCE(MAX(id), 0) FROM team_projects WHERE team_id IN (SELECT team_id FROM team_members WHERE user_id = ?)) AS tp_max_id,
  (SELECT COALESCE(SUM(permission), 0) FROM team_projects WHERE team_id IN (SELECT team_id FROM team_members WHERE user_id = ?)) AS tp_perm_sum`
	args := []any{u.ID, u.ID, u.ID, u.ID, u.ID, u.ID, u.ID, u.ID, u.ID}
	if _, err := s.SQL(query, args...).Get(&row); err != nil {
		// The auxiliary scope query must not turn a successful list read into
		// a 500. The envelope fingerprint remains authoritative for result
		// changes; the fixed degraded marker only disables the extra
		// membership-triggered invalidation until the query works again.
		log.Errorf("v2: membership scope version query failed for user %d: %s", u.ID, err)
		return "scope=unavailable"
	}
	return fmt.Sprintf("up=%d/%d/%d;tm=%d/%d/%d;tp=%d/%d/%d",
		row.UpCount, row.UpMaxID, row.UpPermSum,
		row.TmCount, row.TmMaxID, row.TmAdminSum,
		row.TpCount, row.TpMaxID, row.TpPermSum)
}

// fingerprintListETag derives the opaque, unquoted validator for a list
// envelope. encoding/json emits struct fields in declaration order and sorts
// map keys, and all timestamp fields are DB-loaded time.Time values, so the
// fingerprint is stable across repeated identical requests.
func fingerprintListETag(scope string, principalID int64, querySig, scopeVersion string, envelope any) (string, error) {
	payload, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("marshal list envelope for ETag fingerprint: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "vikunja-list-etag/%s\nscope=%s\nprincipal=%d\nquery=%s\nscope-version=%s\npayload=",
		listETagAlgorithmVersion, scope, principalID, querySig, scopeVersion)
	_, _ = h.Write(payload)
	return hex.EncodeToString(h.Sum(nil)), nil
}
