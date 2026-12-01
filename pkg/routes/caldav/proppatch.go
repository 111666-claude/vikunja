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

package caldav

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	caldavpkg "code.vikunja.io/api/pkg/caldav"
	"code.vikunja.io/api/pkg/user"

	"github.com/asaskevich/govalidator"
	"github.com/labstack/echo/v5"
)

const maxPropPatchProperties = 100

var errTooManyProperties = fmt.Errorf("%w: too many properties", errBodyTooLarge)

func normalizeCalendarColor(value string) (hex string, ok bool) {
	hex = strings.TrimPrefix(strings.TrimSpace(value), "#")
	if (len(hex) != 6 && len(hex) != 8) || !govalidator.IsHexadecimal(hex) {
		return "", false
	}
	return hex[:6], true
}

type propPatchInstruction struct {
	name   xml.Name
	remove bool
	value  string
}

// The last instruction per property wins; names are capped because they are echoed back.
func parsePropertyUpdate(body string) ([]*propPatchInstruction, error) {
	d := xml.NewDecoder(strings.NewReader(body))
	seen := map[xml.Name]*propPatchInstruction{}
	var instructions []*propPatchInstruction
	var current *propPatchInstruction
	var path []string
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errMalformedBody, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(path) == 0 && t.Name.Local != "propertyupdate" {
				return nil, fmt.Errorf("%w: expected <propertyupdate>, got <%s>", errMalformedBody, t.Name.Local)
			}
			if len(path) == 3 && (path[1] == "set" || path[1] == "remove") && path[2] == "prop" {
				if len(t.Name.Space) > maxPropNamespaceBytes {
					return nil, fmt.Errorf("%w: namespace of <%s> too long", errMalformedBody, t.Name.Local)
				}
				current = seen[t.Name]
				if current == nil {
					if len(instructions) == maxPropPatchProperties {
						return nil, errTooManyProperties
					}
					current = &propPatchInstruction{name: t.Name}
					seen[t.Name] = current
					instructions = append(instructions, current)
				}
				current.remove = path[1] == "remove"
				current.value = ""
			}
			path = append(path, t.Name.Local)
		case xml.CharData:
			if len(path) == 4 && current != nil {
				current.value += string(t)
			}
		case xml.EndElement:
			path = path[:len(path)-1]
			if len(path) == 3 {
				current = nil
			}
			if len(path) == 0 {
				return instructions, nil
			}
		}
	}
}

type propPatchResult struct {
	name   xml.Name
	status int
}

// Only a project collection's calendar-color is settable; every other property
// gets sabre/dav's 403 "polite refusal": clients abort on a 501.
func propPatchCollection(c *echo.Context, u *user.User, t collectionTarget) error {
	body, err := readBody(c, u, t, maxPropRequestBodySize)
	if err != nil {
		return writeError(c, err)
	}
	instructions, err := parsePropertyUpdate(string(body))
	if err != nil {
		return writeError(c, err)
	}

	results := refuseAll(instructions)
	var color *string
	for i, in := range instructions {
		if in.name != propCalendarColor {
			continue
		}
		hex, ok := "", true
		if !in.remove {
			hex, ok = normalizeCalendarColor(in.value)
		}
		if ok {
			color = &hex
			results[i].status = http.StatusOK
		}
	}

	if color != nil {
		access, err := caldavpkg.GetAccess(t.calendar, u)
		if err != nil {
			return writeError(c, err)
		}
		if !access.SetColor {
			setStatus(results, http.StatusOK, http.StatusForbidden)
		}
	}

	refused := false
	for _, r := range results {
		refused = refused || r.status != http.StatusOK
	}
	switch {
	case refused:
		// RFC 4918 §9.2: all or nothing.
		setStatus(results, http.StatusOK, http.StatusFailedDependency)
	case color != nil:
		if err := caldavpkg.SetCalendarColor(c.Request().Context(), t.calendar, u, *color); err != nil {
			return writeError(c, err)
		}
	}
	return writePropPatchResponse(c, collectionHref(t.calendar.Project().ID), results)
}

func propPatchTask(c *echo.Context, u *user.User, t taskTarget) error {
	// Before the body: a missing object answers 404 whatever the body holds.
	task, err := caldavpkg.GetObject(t.collection.calendar, u, t.uid)
	if err != nil {
		return writeError(c, err)
	}
	body, err := readBody(c, u, t, maxPropRequestBodySize)
	if err != nil {
		return writeError(c, err)
	}
	instructions, err := parsePropertyUpdate(string(body))
	if err != nil {
		return writeError(c, err)
	}
	return writePropPatchResponse(c, taskURL(t.collection.calendar.Project().ID, task), refuseAll(instructions))
}

func refuseAll(instructions []*propPatchInstruction) []propPatchResult {
	results := make([]propPatchResult, len(instructions))
	for i, in := range instructions {
		results[i] = propPatchResult{
			name:   in.name,
			status: http.StatusForbidden,
		}
	}
	return results
}

func setStatus(results []propPatchResult, from, to int) {
	for i := range results {
		if results[i].status == from {
			results[i].status = to
		}
	}
}

func writePropPatchResponse(c *echo.Context, href string, results []propPatchResult) error {
	r := propstatResponse{
		href:      href,
		propstats: make([]propstat, len(results)),
	}
	for i, res := range results {
		r.propstats[i] = propstat{
			status: res.status,
			props:  []prop{{name: res.name}},
		}
	}
	return writeMultistatus(c, multistatus{responses: []msResponse{r}})
}
