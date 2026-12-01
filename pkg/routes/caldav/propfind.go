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
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	caldavpkg "code.vikunja.io/api/pkg/caldav"
	"code.vikunja.io/api/pkg/user"

	"github.com/labstack/echo/v5"
)

const (
	maxPropfindProperties = 200
	// Requested properties are echoed back, so their names are capped.
	maxPropNamespaceBytes = 256
)

type propfindRequest interface{ isPropfindRequest() }

// Without duplicates.
type propRequest struct{ names []xml.Name }

// allPropRequest is <allprop/> or an empty body; include names properties allprop leaves out.
type allPropRequest struct{ include []xml.Name }

type propNameRequest struct{}

func (propRequest) isPropfindRequest()     {}
func (allPropRequest) isPropfindRequest()  {}
func (propNameRequest) isPropfindRequest() {}

func parsePropfind(body string) (propfindRequest, error) {
	var props propCollector
	err := walkXML(body, func(path []xml.Name, tok xml.Token) error {
		t, isStart := tok.(xml.StartElement)
		if !isStart {
			return nil
		}
		if len(path) == 0 && t.Name != davName("propfind") {
			return fmt.Errorf("%w: expected <propfind>, got <%s>", errMalformedBody, t.Name.Local)
		}
		return props.visit(path, t)
	})
	if err != nil {
		return nil, err
	}
	return props.request(), nil
}

// walkXML passes visit the open elements enclosing each token, root first; an empty body visits nothing.
func walkXML(body string, visit func(path []xml.Name, tok xml.Token) error) error {
	d := xml.NewDecoder(strings.NewReader(body))
	var path []xml.Name
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) && len(path) == 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errMalformedBody, err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			if len(path) == 0 {
				if len(bytes.TrimSpace(t)) > 0 {
					return fmt.Errorf("%w: text outside the root element", errMalformedBody)
				}
				continue
			}
			if err := visit(path, t); err != nil {
				return err
			}
		case xml.StartElement:
			if err := visit(path, t); err != nil {
				return err
			}
			path = append(path, t.Name)
		case xml.EndElement:
			path = path[:len(path)-1]
			if len(path) == 0 {
				return nil
			}
			if err := visit(path, t); err != nil {
				return err
			}
		}
	}
}

type propCollector struct {
	named, include       []xml.Name
	sawProp, sawPropName bool
	seen                 map[xml.Name]struct{}
}

func (p *propCollector) visit(path []xml.Name, t xml.StartElement) error {
	if len(path) == 1 && t.Name.Space == nsDAV {
		switch t.Name.Local {
		case "prop":
			p.sawProp = true
		case "propname":
			p.sawPropName = true
		}
	}
	if len(path) != 2 || path[1].Space != nsDAV || (path[1].Local != "prop" && path[1].Local != "include") {
		return nil
	}
	if len(t.Name.Space) > maxPropNamespaceBytes {
		return fmt.Errorf("%w: namespace of <%s> too long", errMalformedBody, t.Name.Local)
	}
	if _, dup := p.seen[t.Name]; dup {
		return nil
	}
	if len(p.seen) == maxPropfindProperties {
		return fmt.Errorf("%w: more than %d properties", errBodyTooLarge, maxPropfindProperties)
	}
	if p.seen == nil {
		p.seen = map[xml.Name]struct{}{}
	}
	p.seen[t.Name] = struct{}{}
	if path[1].Local == "prop" {
		p.named = append(p.named, t.Name)
	} else {
		p.include = append(p.include, t.Name)
	}
	return nil
}

func (p *propCollector) request() propfindRequest {
	switch {
	case p.sawProp:
		return propRequest{names: p.named}
	case p.sawPropName:
		return propNameRequest{}
	}
	return allPropRequest{include: p.include}
}

func readPropfind(c *echo.Context, u *user.User, t target) (propfindRequest, error) {
	body, err := readBody(c, u, t, maxPropRequestBodySize)
	if err != nil {
		return nil, err
	}
	return parsePropfind(string(body))
}

// Depth: infinity is answered like 0 instead of walking every calendar.
func isDepthOne(c *echo.Context) bool {
	return c.Request().Header.Get("Depth") == "1"
}

func propfindEntry(c *echo.Context, u *user.User, t entryTarget) error {
	req, err := readPropfind(c, u, t)
	if err != nil {
		return writeError(c, err)
	}
	return writePropfind(c, u, req, []davResource{&entryResource{href: DavBasePath + "/"}})
}

func propfindPrincipal(c *echo.Context, u *user.User, t principalTarget) error {
	req, err := readPropfind(c, u, t)
	if err != nil {
		return writeError(c, err)
	}
	return writePropfind(c, u, req, []davResource{&principalResource{href: t.href}})
}

func propfindHomeSet(c *echo.Context, u *user.User, t homeSetTarget) error {
	req, err := readPropfind(c, u, t)
	if err != nil {
		return writeError(c, err)
	}
	resources := []davResource{&homeSetResource{href: ProjectBasePath}}
	if isDepthOne(c) {
		calendars, err := caldavpkg.ListCalendars(u)
		if err != nil {
			return writeError(c, err)
		}
		for _, info := range calendars {
			resources = append(resources, newCollectionResource(info))
		}
	}
	return writePropfind(c, u, req, resources)
}

func propfindCollection(c *echo.Context, u *user.User, t collectionTarget) error {
	req, err := readPropfind(c, u, t)
	if err != nil {
		return writeError(c, err)
	}
	info, err := caldavpkg.GetCalendar(t.calendar, u)
	if err != nil {
		return writeError(c, err)
	}
	resources := []davResource{newCollectionResource(info)}
	if isDepthOne(c) {
		tasks, err := caldavpkg.ListObjects(t.calendar, u)
		if err != nil {
			return writeError(c, err)
		}
		for _, r := range memberResources(t.calendar.Project().ID, info.Owner, tasks) {
			resources = append(resources, r)
		}
	}
	return writePropfind(c, u, req, resources)
}

func propfindTask(c *echo.Context, u *user.User, t taskTarget) error {
	object, body, err := readObjectBody(c, u, t, maxPropRequestBodySize)
	if err != nil {
		return writeError(c, err)
	}
	req, err := parsePropfind(string(body))
	if err != nil {
		return writeError(c, err)
	}
	return writePropfind(c, u, req, []davResource{object})
}

func writePropfind(c *echo.Context, u *user.User, req propfindRequest, resources []davResource) error {
	ctx := newPropContext(c, u)
	ms := multistatus{responses: make([]msResponse, len(resources))}
	for i, r := range resources {
		ms.responses[i] = r.answer(ctx, req)
	}
	return writePropMultistatus(c, ctx, ms)
}

func newPropContext(c *echo.Context, u *user.User) propContext {
	return propContext{
		principal: principalPathForUser(u.Username),
		minimal:   prefersMinimal(c.Request().Header),
	}
}

func writePropMultistatus(c *echo.Context, ctx propContext, ms multistatus) error {
	if ctx.minimal {
		c.Response().Header().Set("Preference-Applied", "return=minimal")
	}
	return writeMultistatus(c, ms)
}

// RFC 7240 §2: Prefer is a comma-separated list, possibly over several header lines.
func prefersMinimal(h http.Header) bool {
	for _, line := range h.Values("Prefer") {
		for _, pref := range strings.Split(line, ",") {
			pref, _, _ = strings.Cut(pref, ";")
			name, value, _ := strings.Cut(pref, "=")
			if strings.EqualFold(strings.TrimSpace(name), "return") &&
				strings.EqualFold(strings.Trim(strings.TrimSpace(value), `"`), "minimal") {
				return true
			}
		}
	}
	return false
}

func objectResource(u *user.User, t taskTarget) (*taskResource, error) {
	calendar := t.collection.calendar
	owner, err := caldavpkg.GetOwner(calendar, u)
	if err != nil {
		return nil, err
	}
	task, err := caldavpkg.GetObject(calendar, u, t.uid)
	if err != nil {
		return nil, err
	}
	return &taskResource{
		href:  taskURL(calendar.Project().ID, task),
		task:  task,
		owner: owner,
	}, nil
}
