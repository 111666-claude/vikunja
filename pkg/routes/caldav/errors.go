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
	"errors"
	"net/http"

	caldavpkg "code.vikunja.io/api/pkg/caldav"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/richtext"
	"code.vikunja.io/api/pkg/web/handler"

	"github.com/labstack/echo/v5"
)

var (
	errForbidden     = errors.New("caldav: forbidden")
	errMalformedBody = errors.New("caldav: malformed request body")
	errBodyTooLarge  = errors.New("caldav: request body too large")
)

type preconditionError struct {
	precondition xml.Name
	reason       string
}

func (e preconditionError) Error() string {
	return "caldav: " + e.precondition.Local + ": " + e.reason
}

func isError[T error](err error) bool {
	var target T
	return errors.As(err, &target)
}

func errorStatus(err error) int {
	if _, failed := failedPrecondition(err); failed {
		return http.StatusForbidden
	}
	switch {
	case errors.Is(err, caldavpkg.ErrNotFound),
		isError[models.ErrProjectDoesNotExist](err),
		isError[models.ErrSavedFilterDoesNotExist](err),
		isError[models.ErrTaskDoesNotExist](err):
		return http.StatusNotFound
	// Before 403: a refused body wraps the limit it exceeded.
	case errors.Is(err, errBodyTooLarge),
		errors.Is(err, caldavpkg.ErrVCalendarTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errMalformedBody),
		errors.Is(err, caldavpkg.ErrTooManyPropertyParameters),
		isError[models.ErrInvalidData](err):
		return http.StatusBadRequest
	case errors.Is(err, errForbidden),
		// DoCreate and friends only refuse once the action found the target readable.
		isError[handler.ErrGenericForbidden](err),
		// RFC 4791 §5.3.2.1: a resource the server will not store is a 403.
		isError[models.ValidationHTTPError](err),
		isError[models.ErrTaskCannotBeEmpty](err),
		errors.Is(err, richtext.ErrTooManyTableCells):
		return http.StatusForbidden
	case errors.Is(err, caldavpkg.ErrPreconditionFailed):
		return http.StatusPreconditionFailed
	}
	return http.StatusInternalServerError
}

func writeError(c *echo.Context, err error) error {
	status := errorStatus(err)
	if status == http.StatusInternalServerError {
		log.Errorf("[CALDAV] %s %s: %v", c.Request().Method, c.Request().URL.Path, err)
		// Opaque: the global handler would answer a wrapped models error with its own status.
		return echo.NewHTTPError(status, "internal server error").Wrap(errors.New(err.Error()))
	}
	if status == http.StatusPreconditionFailed {
		return c.NoContent(status)
	}
	if precondition, failed := failedPrecondition(err); failed {
		log.Debugf("[CALDAV] %s %s: %v", c.Request().Method, c.Request().URL.Path, err)
		return writeDAVError(c, status, precondition)
	}
	return c.String(status, http.StatusText(status))
}

func failedPrecondition(err error) (xml.Name, bool) {
	var failed preconditionError
	switch {
	case errors.As(err, &failed):
		return failed.precondition, true
	case errors.Is(err, caldavpkg.ErrUIDConflict):
		return calDAVName("no-uid-conflict"), true
	case errors.Is(err, caldavpkg.ErrMissingUID):
		return calDAVName("valid-calendar-object-resource"), true
	case errors.Is(err, caldavpkg.ErrInvalidSyncToken):
		return davName("valid-sync-token"), true
	}
	return xml.Name{}, false
}
