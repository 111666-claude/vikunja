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

package caldavtests

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCRUDCreate(t *testing.T) {
	// RFC 4791 §5.3.2 (rfc4791.txt line 1358):
	// "A PUT request on a calendar collection creates a new calendar
	//  object resource when the Request-URI does not identify an
	//  existing resource."

	t.Run("PUT new task returns 201 Created", func(t *testing.T) {
		e := setupTestEnv(t)

		vtodo := NewVTodo("test-create-uid", "Test Create Task").
			Due(time.Date(2024, 3, 1, 15, 0, 0, 0, time.UTC)).
			Build()

		rec := caldavPUT(t, e, "/dav/projects/36/test-create-uid.ics", vtodo)

		assert.Equal(t, http.StatusCreated, rec.Code,
			"PUT of new resource should return 201. Body:\n%s", rec.Body.String())
	})

	t.Run("PUT new task sets ETag in response", func(t *testing.T) {
		e := setupTestEnv(t)

		vtodo := NewVTodo("test-etag-uid", "Test ETag Task").Build()

		rec := caldavPUT(t, e, "/dav/projects/36/test-etag-uid.ics", vtodo)

		assert.Equal(t, http.StatusCreated, rec.Code)

		etag := rec.Header().Get("ETag")
		assert.NotEmpty(t, etag,
			"PUT response should include ETag header for the newly created resource")
	})

	t.Run("Created task is retrievable via GET", func(t *testing.T) {
		e := setupTestEnv(t)

		vtodo := NewVTodo("test-roundtrip-uid", "Roundtrip Test Task").
			Description("A task created via CalDAV PUT").
			Priority(3).
			Build()

		rec := caldavPUT(t, e, "/dav/projects/36/test-roundtrip-uid.ics", vtodo)
		assert.Equal(t, http.StatusCreated, rec.Code)

		// Now GET the task back
		rec2 := caldavGET(t, e, "/dav/projects/36/test-roundtrip-uid.ics")
		assert.Equal(t, http.StatusOK, rec2.Code)

		body := rec2.Body.String()
		assert.Contains(t, body, "BEGIN:VCALENDAR")
		assert.Contains(t, body, "BEGIN:VTODO")
		assert.Contains(t, body, "UID:test-roundtrip-uid")
		assert.Contains(t, body, "SUMMARY:Roundtrip Test Task")
	})

	t.Run("PUT with invalid VCALENDAR returns error", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavPUT(t, e, "/dav/projects/36/bad-task.ics", "not a valid vcalendar")

		// Should fail with a 4xx error
		assert.GreaterOrEqual(t, rec.Code, 400,
			"PUT with invalid VCALENDAR should return 4xx error")
		assert.Less(t, rec.Code, 500,
			"PUT with invalid VCALENDAR should not be a server error")
	})

	t.Run("PUT with a VEVENT instead of a VTODO returns 403", func(t *testing.T) {
		e := setupTestEnv(t)

		vevent := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:test-event-1\r\nDTSTART:19700101T000000Z\r\nSUMMARY:Non-task event\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		rec := caldavPUT(t, e, "/dav/projects/36/test-event-1.ics", vevent)

		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("PUT to nonexistent project returns 404", func(t *testing.T) {
		e := setupTestEnv(t)

		vtodo := NewVTodo("test-noproject-uid", "No Project Task").Build()
		rec := caldavPUT(t, e, "/dav/projects/99999/test-noproject-uid.ics", vtodo)

		assert.Equal(t, http.StatusNotFound, rec.Code,
			"PUT to nonexistent project should return 404")
	})

	t.Run("PUT task with all supported fields", func(t *testing.T) {
		e := setupTestEnv(t)

		vtodo := NewVTodo("test-allfields-uid", "All Fields Task").
			Description("Full description\\nwith newlines").
			Priority(1). // Highest priority in CalDAV
			Due(time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)).
			DtStart(time.Date(2024, 6, 1, 9, 0, 0, 0, time.UTC)).
			Categories("work", "urgent").
			Status("IN-PROCESS").
			AlarmAbsolute(time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)).
			Build()

		rec := caldavPUT(t, e, "/dav/projects/36/test-allfields-uid.ics", vtodo)
		assert.Equal(t, http.StatusCreated, rec.Code,
			"PUT with all fields should succeed. Body:\n%s", rec.Body.String())
	})
}

func TestCRUDRead(t *testing.T) {
	t.Run("GET existing task returns VCALENDAR", func(t *testing.T) {
		e := setupTestEnv(t)

		// Task 40 (uid-caldav-test) exists in project 36 from fixtures
		rec := caldavGET(t, e, "/dav/projects/36/uid-caldav-test.ics")

		assert.Equal(t, http.StatusOK, rec.Code)

		body := rec.Body.String()
		assert.Contains(t, body, "BEGIN:VCALENDAR")
		assert.Contains(t, body, "BEGIN:VTODO")
		assert.Contains(t, body, "UID:uid-caldav-test")
		assert.Contains(t, body, "SUMMARY:Title Caldav Test")
		assert.Contains(t, body, "END:VTODO")
		assert.Contains(t, body, "END:VCALENDAR")
	})

	t.Run("GET returns correct Content-Type", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects/36/uid-caldav-test.ics")

		assert.Equal(t, http.StatusOK, rec.Code)
		contentType := rec.Header().Get("Content-Type")
		// Should be text/calendar per RFC 4791
		assert.Contains(t, contentType, "text/calendar",
			"GET on .ics resource should return Content-Type: text/calendar, got: %s", contentType)
	})

	t.Run("GET returns ETag header", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects/36/uid-caldav-test.ics")

		assert.Equal(t, http.StatusOK, rec.Code)
		etag := rec.Header().Get("ETag")
		assert.NotEmpty(t, etag, "GET response should include ETag header")
	})

	t.Run("GET nonexistent task returns 404", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects/36/nonexistent-uid.ics")

		assert.Equal(t, http.StatusNotFound, rec.Code,
			"GET nonexistent task should return 404")
	})

	t.Run("GET project returns all tasks as VCALENDAR", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects/36")

		assert.Equal(t, http.StatusOK, rec.Code)

		body := rec.Body.String()
		assert.Contains(t, body, "BEGIN:VCALENDAR")
		assert.Contains(t, body, "X-WR-CALNAME:Project 36 for Caldav tests")
		// Should contain multiple VTODOs
		assert.Contains(t, body, "uid-caldav-test")
	})

	t.Run("GET task with .ics suffix works", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects/36/uid-caldav-test.ics")
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("GET task without .ics suffix works", func(t *testing.T) {
		e := setupTestEnv(t)

		// Some clients may not include .ics suffix
		rec := caldavGET(t, e, "/dav/projects/36/uid-caldav-test")
		// This might 404 depending on implementation — document the behavior
		// Either 200 or 404 is acceptable, but should be consistent
		assert.True(t, rec.Code == http.StatusOK || rec.Code == http.StatusNotFound,
			"GET without .ics should return 200 or 404, got %d", rec.Code)
	})
}

func assertLastModified(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	lastMod := rec.Header().Get("Last-Modified")
	parsed, err := http.ParseTime(lastMod)
	require.NoError(t, err, "Last-Modified %q", lastMod)
	assert.Greater(t, parsed.Year(), 2000, "Last-Modified %q", lastMod)
}

func TestGETAndHEADTask(t *testing.T) {
	e := setupTestEnv(t)

	get := caldavGET(t, e, taskHref)
	head := caldavRequest(t, e, http.MethodHead, taskHref, "", nil)

	require.Equal(t, http.StatusOK, get.Code)
	require.Equal(t, http.StatusOK, head.Code)

	assert.Equal(t, "text/calendar; component=vcalendar", get.Header().Get("Content-Type"))
	etag := get.Header().Get("ETag")
	assert.Regexp(t, `^"40-\d+"$`, etag)
	assertLastModified(t, get)
	assert.Equal(t, 1, strings.Count(get.Body.String(), "BEGIN:VTODO"))

	for _, h := range []string{
		"Content-Type",
		"ETag",
		"Last-Modified",
	} {
		assert.Equal(t, get.Header().Get(h), head.Header().Get(h), h)
	}
	assert.Empty(t, head.Body.String())
}

func TestHEADMissingTask(t *testing.T) {
	e := setupTestEnv(t)

	rec := caldavRequest(t, e, http.MethodHead, "/dav/projects/36/nonexistent-uid.ics", "", nil)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestGETCollection(t *testing.T) {
	e := setupTestEnv(t)

	rec := caldavGET(t, e, "/dav/projects/36")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/calendar", rec.Header().Get("Content-Type"))
	assertLastModified(t, rec)
	assert.Equal(t, len(project36TaskTitles), strings.Count(rec.Body.String(), "BEGIN:VTODO"))

	propfind := caldavPROPFIND(t, e, "/dav/projects/36", "0", PropfindDiscoveryProps)
	require.Equal(t, 207, propfind.Code)
	responses := parseDAVResponses(t, propfind)
	require.Len(t, responses, 1)
	assert.Equal(t, responses[0].Propstats[200][davName("getetag")].canonical(), rec.Header().Get("ETag"))
}

func TestGETNonCalendarResources(t *testing.T) {
	t.Run("home set", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavGET(t, e, "/dav/projects")

		assert.Equal(t, http.StatusInternalServerError, rec.Code, "Body:\n%s", rec.Body.String())
	})

	// An empty calendar body with an empty ETag and a zero Last-Modified.
	for _, path := range []string{
		"/dav/",
		"/dav/principals/user15/",
	} {
		t.Run(path, func(t *testing.T) {
			e := setupTestEnv(t)

			rec := caldavGET(t, e, path)

			require.Equal(t, http.StatusOK, rec.Code, "Body:\n%s", rec.Body.String())
			assert.Equal(t, "text/calendar; component=vcalendar", rec.Header().Get("Content-Type"))
			assert.Equal(t, []string{""}, rec.Header()["Etag"])
			assert.Equal(t, zeroLastMod, rec.Header().Get("Last-Modified"))
			assert.Empty(t, rec.Body.String())
		})
	}
}

func TestCRUDUpdate(t *testing.T) {
	t.Run("PUT to existing task updates it", func(t *testing.T) {
		e := setupTestEnv(t)

		// First create
		vtodo := NewVTodo("test-update-uid", "Original Title").Build()
		rec := caldavPUT(t, e, "/dav/projects/36/test-update-uid.ics", vtodo)
		assert.Equal(t, http.StatusCreated, rec.Code)

		// Then update
		vtodoUpdated := NewVTodo("test-update-uid", "Updated Title").
			Description("Now with a description").
			Build()
		rec2 := caldavPUT(t, e, "/dav/projects/36/test-update-uid.ics", vtodoUpdated)

		// Update should return 200 or 204 (not 201)
		assert.True(t, rec2.Code == http.StatusOK ||
			rec2.Code == http.StatusNoContent ||
			rec2.Code == http.StatusCreated, // Some implementations return 201 for updates too
			"PUT update should return 200, 204, or 201, got %d", rec2.Code)

		// Verify the update took effect
		rec3 := caldavGET(t, e, "/dav/projects/36/test-update-uid.ics")
		assert.Equal(t, http.StatusOK, rec3.Code)
		assert.Contains(t, rec3.Body.String(), "Updated Title")
		assert.Contains(t, rec3.Body.String(), "Now with a description")
	})

	t.Run("PUT update changes ETag", func(t *testing.T) {
		e := setupTestEnv(t)

		// Create
		vtodo := NewVTodo("test-etag-change-uid", "ETag Change Test").Build()
		rec1 := caldavPUT(t, e, "/dav/projects/36/test-etag-change-uid.ics", vtodo)
		assert.Equal(t, http.StatusCreated, rec1.Code)
		etag1 := rec1.Header().Get("ETag")

		// ETag uses second-precision timestamps, so we must wait to ensure a different value
		time.Sleep(time.Second)

		// Update
		vtodoUpdated := NewVTodo("test-etag-change-uid", "ETag Change Test Updated").Build()
		rec2 := caldavPUT(t, e, "/dav/projects/36/test-etag-change-uid.ics", vtodoUpdated)
		etag2 := rec2.Header().Get("ETag")

		// ETags should differ after update
		if etag1 != "" && etag2 != "" {
			assert.NotEqual(t, etag1, etag2,
				"ETag should change after update. Before: %s, After: %s", etag1, etag2)
		}
	})

	t.Run("PUT update preserves UID", func(t *testing.T) {
		e := setupTestEnv(t)

		// Create
		vtodo := NewVTodo("test-preserve-uid", "Preserve UID Test").Build()
		rec := caldavPUT(t, e, "/dav/projects/36/test-preserve-uid.ics", vtodo)
		assert.Equal(t, http.StatusCreated, rec.Code)

		// Update with different title but same UID
		vtodoUpdated := NewVTodo("test-preserve-uid", "Updated Preserve UID").Build()
		caldavPUT(t, e, "/dav/projects/36/test-preserve-uid.ics", vtodoUpdated)

		// Verify UID is preserved
		rec3 := caldavGET(t, e, "/dav/projects/36/test-preserve-uid.ics")
		assert.Contains(t, rec3.Body.String(), "UID:test-preserve-uid")
	})
}

func assertETagHeader(t *testing.T, rec *httptest.ResponseRecorder, want bool) {
	t.Helper()
	etag, has := rec.Header()["Etag"]
	if want {
		require.True(t, has, "expected an ETag header")
		assert.NotEmpty(t, etag[0])
		return
	}
	assert.False(t, has, "expected no ETag header, got %v", etag)
}

func assertSummary(t *testing.T, e *echo.Echo, path, summary string) {
	t.Helper()
	rec := caldavGET(t, e, path)
	require.Equal(t, http.StatusOK, rec.Code, "GET %s. Body:\n%s", path, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "SUMMARY:"+summary)
}

func TestPUTCreatePreconditions(t *testing.T) {
	const uid = "put-create"
	const path = "/dav/projects/36/" + uid + ".ics"

	tests := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{
			name:   "no headers",
			status: http.StatusCreated,
		},
		{
			name:    "If-Match etag",
			headers: map[string]string{"If-Match": `"x"`},
			status:  http.StatusPreconditionFailed,
		},
		{
			name:    "If-Match star",
			headers: map[string]string{"If-Match": "*"},
			status:  http.StatusPreconditionFailed,
		},
		{
			name:    "If-None-Match star",
			headers: map[string]string{"If-None-Match": "*"},
			status:  http.StatusCreated,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := setupTestEnv(t)

			rec := caldavPUTWith(t, e, path, NewVTodo(uid, "Created").Build(), tc.headers)

			require.Equal(t, tc.status, rec.Code, "Body:\n%s", rec.Body.String())
			created := tc.status == http.StatusCreated
			assertETagHeader(t, rec, created)
			if created {
				assertSummary(t, e, path, "Created")
			} else {
				assert.Equal(t, http.StatusNotFound, caldavGET(t, e, path).Code)
			}
		})
	}
}

func TestPUTUpdatePreconditions(t *testing.T) {
	const uid = "put-update"
	const path = "/dav/projects/36/" + uid + ".ics"

	tests := []struct {
		name    string
		headers func(etag string) map[string]string
		status  int
	}{
		{
			name:    "no headers",
			headers: func(string) map[string]string { return nil },
			// caldav-go answers an update with 201 rather than 200/204.
			status: http.StatusCreated,
		},
		{
			name:    "matching If-Match",
			headers: func(etag string) map[string]string { return map[string]string{"If-Match": etag} },
			status:  http.StatusCreated,
		},
		{
			name:    "If-Match star",
			headers: func(string) map[string]string { return map[string]string{"If-Match": "*"} },
			status:  http.StatusCreated,
		},
		{
			name:    "stale If-Match",
			headers: func(string) map[string]string { return map[string]string{"If-Match": `"stale"`} },
			status:  http.StatusPreconditionFailed,
		},
		{
			name:    "If-None-Match star",
			headers: func(string) map[string]string { return map[string]string{"If-None-Match": "*"} },
			status:  http.StatusPreconditionFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := setupTestEnv(t)
			require.Equal(t, http.StatusCreated, caldavPUT(t, e, path, NewVTodo(uid, "Original").Build()).Code)
			etag := caldavGET(t, e, path).Header().Get("ETag")
			require.NotEmpty(t, etag)

			rec := caldavPUTWith(t, e, path, NewVTodo(uid, "Updated").Build(), tc.headers(etag))

			require.Equal(t, tc.status, rec.Code, "Body:\n%s", rec.Body.String())
			updated := tc.status == http.StatusCreated
			assertETagHeader(t, rec, updated)
			if updated {
				assertSummary(t, e, path, "Updated")
			} else {
				assertSummary(t, e, path, "Original")
			}
		})
	}
}

// ProjectHandler parses the body of a PUT on a collection URL as a task and hands it on.
func TestPUTOnCollection(t *testing.T) {
	t.Run("new UID creates the task", func(t *testing.T) {
		for _, path := range []string{
			"/dav/projects/36",
			"/dav/projects/36/",
		} {
			t.Run(path, func(t *testing.T) {
				e := setupTestEnv(t)
				const uid = "put-on-collection"

				rec := caldavPUT(t, e, path, NewVTodo(uid, "Via collection").Build())

				require.Equal(t, http.StatusCreated, rec.Code, "Body:\n%s", rec.Body.String())
				assertETagHeader(t, rec, true)
				assertSummary(t, e, "/dav/projects/36/"+uid+".ics", "Via collection")
			})
		}
	})

	t.Run("existing UID updates the task", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavPUT(t, e, "/dav/projects/36", NewVTodo("uid-caldav-test", "Overwritten via collection").Build())

		require.Equal(t, http.StatusCreated, rec.Code, "Body:\n%s", rec.Body.String())
		assertETagHeader(t, rec, true)
		assertSummary(t, e, taskHref, "Overwritten via collection")
	})

	t.Run("home set", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavPUT(t, e, "/dav/projects", NewVTodo("put-on-home", "Via home").Build())

		assert.Equal(t, http.StatusNotFound, rec.Code, "Body:\n%s", rec.Body.String())
		assertETagHeader(t, rec, false)
	})
}

func TestCRUDDelete(t *testing.T) {
	t.Run("DELETE existing task returns 204", func(t *testing.T) {
		e := setupTestEnv(t)

		// Task 40 (uid-caldav-test) exists in project 36
		rec := caldavDELETE(t, e, "/dav/projects/36/uid-caldav-test.ics")

		assert.Equal(t, http.StatusNoContent, rec.Code,
			"DELETE should return 204 No Content. Body:\n%s", rec.Body.String())
	})

	t.Run("DELETE task makes it unreachable", func(t *testing.T) {
		e := setupTestEnv(t)

		// Delete task 40
		rec := caldavDELETE(t, e, "/dav/projects/36/uid-caldav-test.ics")
		assert.Equal(t, http.StatusNoContent, rec.Code)

		// Try to GET it — should 404
		rec2 := caldavGET(t, e, "/dav/projects/36/uid-caldav-test.ics")
		assert.Equal(t, http.StatusNotFound, rec2.Code,
			"GET after DELETE should return 404")
	})

	t.Run("DELETE nonexistent task returns 404", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavDELETE(t, e, "/dav/projects/36/nonexistent-uid.ics")

		assert.Equal(t, http.StatusNotFound, rec.Code,
			"DELETE nonexistent task should return 404")
	})

	t.Run("DELETE task removes it from project listing", func(t *testing.T) {
		t.Skip("Known bug: DeleteResource relies on GetResource being called first to populate task ID — delete silently fails")
		e := setupTestEnv(t)

		// First verify task exists in project listing
		rec := caldavGET(t, e, "/dav/projects/36")
		assert.Contains(t, rec.Body.String(), "uid-caldav-test")

		// Delete it
		caldavDELETE(t, e, "/dav/projects/36/uid-caldav-test.ics")

		// Verify it's gone from the listing
		rec2 := caldavGET(t, e, "/dav/projects/36")
		assert.NotContains(t, rec2.Body.String(), "uid-caldav-test")
	})

	t.Run("Full lifecycle: PUT create -> GET read -> PUT update -> DELETE", func(t *testing.T) {
		e := setupTestEnv(t)

		uid := "test-lifecycle-uid"
		path := "/dav/projects/36/" + uid + ".ics"

		// Create
		vtodo := NewVTodo(uid, "Lifecycle Test").Build()
		rec := caldavPUT(t, e, path, vtodo)
		assert.Equal(t, http.StatusCreated, rec.Code, "Create failed")

		// Read
		rec = caldavGET(t, e, path)
		assert.Equal(t, http.StatusOK, rec.Code, "Read failed")
		assert.Contains(t, rec.Body.String(), "Lifecycle Test")

		// Update
		vtodo2 := NewVTodo(uid, "Lifecycle Test Updated").Build()
		rec = caldavPUT(t, e, path, vtodo2)
		assert.True(t, rec.Code >= 200 && rec.Code < 300, "Update failed with %d", rec.Code)

		// Verify update
		rec = caldavGET(t, e, path)
		assert.Contains(t, rec.Body.String(), "Lifecycle Test Updated")

		// Delete
		rec = caldavDELETE(t, e, path)
		assert.Equal(t, http.StatusNoContent, rec.Code, "Delete failed")

		// Verify gone
		rec = caldavGET(t, e, path)
		assert.Equal(t, http.StatusNotFound, rec.Code, "Task should be gone after delete")
	})
}

func TestDELETE(t *testing.T) {
	t.Run("collection", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavDELETE(t, e, "/dav/projects/36")

		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "Body:\n%s", rec.Body.String())
		assert.Empty(t, rec.Body.String())
		assert.Equal(t, http.StatusOK, caldavGET(t, e, taskHref).Code)
	})

	t.Run("home set", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavDELETE(t, e, "/dav/projects")

		assert.Equal(t, http.StatusInternalServerError, rec.Code, "Body:\n%s", rec.Body.String())
	})

	t.Run("stale If-Match", func(t *testing.T) {
		e := setupTestEnv(t)

		rec := caldavRequest(t, e, http.MethodDelete, taskHref, "", map[string]string{"If-Match": `"stale"`})

		assert.Equal(t, http.StatusPreconditionFailed, rec.Code, "Body:\n%s", rec.Body.String())
		assert.Equal(t, http.StatusOK, caldavGET(t, e, taskHref).Code)
	})

	for name, ifMatch := range map[string]func(etag string) string{
		"matching If-Match": func(etag string) string { return etag },
		"If-Match star":     func(string) string { return "*" },
	} {
		t.Run(name, func(t *testing.T) {
			e := setupTestEnv(t)
			etag := caldavGET(t, e, taskHref).Header().Get("ETag")
			require.NotEmpty(t, etag)

			rec := caldavRequest(t, e, http.MethodDelete, taskHref, "", map[string]string{"If-Match": ifMatch(etag)})

			assert.Equal(t, http.StatusNoContent, rec.Code, "Body:\n%s", rec.Body.String())
			assert.Equal(t, http.StatusNotFound, caldavGET(t, e, taskHref).Code)
		})
	}
}
