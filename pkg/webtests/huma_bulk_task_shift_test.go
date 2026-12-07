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

package webtests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

const shiftWebLayout = "2006-01-02 15:04:05"

// seedWebShiftSchedule commits three tasks whose due dates are 2026-03-02,
// 03-04 and 03-06 09:30 UTC (exactly two days apart) with matching start and
// end times in project 1, which testuser1 owns.
func seedWebShiftSchedule(t *testing.T) []int64 {
	t.Helper()

	s := db.NewSession()
	defer s.Close()

	anchor := time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC)
	ids := make([]int64, 0, 3)
	for i, dayOffset := range []int{0, 2, 4} {
		due := anchor.AddDate(0, 0, dayOffset)
		task := &models.Task{
			Title:       fmt.Sprintf("web-shift-schedule-%d", i+1),
			ProjectID:   1,
			Index:       9301 + int64(i),
			CreatedByID: 1,
			StartDate:   due.Add(-1*time.Hour - 30*time.Minute),
			DueDate:     due,
			EndDate:     due.Add(8*time.Hour + 15*time.Minute),
		}
		_, err := s.Insert(task)
		require.NoError(t, err)
		ids = append(ids, task.ID)
	}
	require.NoError(t, s.Commit())
	return ids
}

func readWebTaskDates(t *testing.T, s *xorm.Session, id int64) (start, due, end string) {
	t.Helper()
	got, err := models.GetTaskByIDSimple(s, id)
	require.NoError(t, err)
	return got.StartDate.Format(shiftWebLayout), got.DueDate.Format(shiftWebLayout), got.EndDate.Format(shiftWebLayout)
}

// TestBulkTaskShiftV2 drives PUT /api/v2/tasks/bulk with the optional
// shift_dates_by_days parameter through the real Echo+Huma stack. It mirrors
// the model-level acceptance scenarios over HTTP: three tasks two days apart,
// and one forbidden-task failure injection that must leave every date intact.
func TestBulkTaskShiftV2(t *testing.T) {
	t.Run("shift moves three spaced tasks by three days over HTTP", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		ids := seedWebShiftSchedule(t)
		body := fmt.Sprintf(`{"task_ids":[%d,%d,%d],"shift_dates_by_days":3}`, ids[0], ids[1], ids[2])

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/bulk", body, token, "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		t.Logf("shift response: %s", rec.Body.String())

		readS := db.NewSession()
		defer readS.Close()

		want := []struct {
			start string
			due   string
			end   string
		}{
			{"2026-03-05 08:00:00", "2026-03-05 09:30:00", "2026-03-05 17:45:00"},
			{"2026-03-07 08:00:00", "2026-03-07 09:30:00", "2026-03-07 17:45:00"},
			{"2026-03-09 08:00:00", "2026-03-09 09:30:00", "2026-03-09 17:45:00"},
		}
		var dues []time.Time
		for i, id := range ids {
			start, due, end := readWebTaskDates(t, readS, id)
			assert.Equal(t, want[i].start, start, "task %d start", id)
			assert.Equal(t, want[i].due, due, "task %d due", id)
			assert.Equal(t, want[i].end, end, "task %d end", id)

			got, err := models.GetTaskByIDSimple(readS, id)
			require.NoError(t, err)
			dues = append(dues, got.DueDate)
		}
		// The two-day relative intervals survive the uniform shift.
		assert.Equal(t, 48*time.Hour, dues[1].Sub(dues[0]))
		assert.Equal(t, 48*time.Hour, dues[2].Sub(dues[1]))

		// The response echoes the shift parameter and the updated tasks. The
		// v2 envelope may wrap the BulkTask under "Body" or flatten it; accept
		// either shape while requiring the shifted ids/dates to be present.
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		var payload models.BulkTask
		if envelope, ok := raw["Body"]; ok {
			require.NoError(t, json.Unmarshal(envelope, &payload))
		} else {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		}
		assert.Equal(t, 3, payload.ShiftDatesByDays)
		require.Len(t, payload.Tasks, 3)
		assert.Equal(t, want[0].due, payload.Tasks[0].DueDate.Format(shiftWebLayout))
	})

	t.Run("forbidden task injection returns 403 and rolls every date back", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		ids := seedWebShiftSchedule(t)
		// Task 14 is in project 5, owned by user 5; testuser1 cannot write it.
		body := fmt.Sprintf(`{"task_ids":[%d,%d,%d,14],"shift_dates_by_days":3}`, ids[0], ids[1], ids[2])

		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/bulk", body, token, "")
		require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
		var problem v2ProblemJSON
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem), "body: %s", rec.Body.String())
		assert.Equal(t, http.StatusForbidden, problem.Status)
		assert.Equal(t, "Forbidden", problem.Detail)

		readS := db.NewSession()
		defer readS.Close()
		original := []struct {
			start string
			due   string
			end   string
		}{
			{"2026-03-02 08:00:00", "2026-03-02 09:30:00", "2026-03-02 17:45:00"},
			{"2026-03-04 08:00:00", "2026-03-04 09:30:00", "2026-03-04 17:45:00"},
			{"2026-03-06 08:00:00", "2026-03-06 09:30:00", "2026-03-06 17:45:00"},
		}
		for i, id := range ids {
			start, due, end := readWebTaskDates(t, readS, id)
			assert.Equal(t, original[i].start, start, "task %d start after rollback", id)
			assert.Equal(t, original[i].due, due, "task %d due after rollback", id)
			assert.Equal(t, original[i].end, end, "task %d end after rollback", id)
		}
	})

	t.Run("out-of-range shift is rejected at the boundary and moves nothing", func(t *testing.T) {
		e, err := setupTestEnv()
		require.NoError(t, err)
		token := humaTokenFor(t, &testuser1)

		ids := seedWebShiftSchedule(t)
		// 100000 days is above both the Huma schema maximum and the model
		// bound (36500): Huma answers 422 for schema violations, while a
		// direct model/handler rejection surfaces the domain code 4043 as 400.
		body := fmt.Sprintf(`{"task_ids":[%d,%d,%d],"shift_dates_by_days":100000}`, ids[0], ids[1], ids[2])
		rec := humaRequest(t, e, http.MethodPut, "/api/v2/tasks/bulk", body, token, "")
		switch rec.Code {
		case http.StatusUnprocessableEntity:
			// Huma schema validation rejected the value before the handler.
		case http.StatusBadRequest:
			var problem v2ProblemJSON
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem), "body: %s", rec.Body.String())
			assert.Equal(t, models.ErrCodeBulkDateShiftInvalid, problem.Code)
		default:
			t.Fatalf("expected 422 or 400, got %d: %s", rec.Code, rec.Body.String())
		}

		readS := db.NewSession()
		defer readS.Close()
		_, due, _ := readWebTaskDates(t, readS, ids[0])
		assert.Equal(t, "2026-03-02 09:30:00", due, "dates must not move on rejected shift")
	})
}
