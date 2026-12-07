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

package models

import (
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

const shiftTestTimeLayout = "2006-01-02 15:04:05"

// shiftSeed is one task inserted with a controlled schedule for the bulk-shift
// integration tests. Dates are anchored at 2026-03-02 with offsets of 0, 2
// and 4 calendar days so the three tasks are exactly two days apart.
type shiftSeed struct {
	ID        int64
	Title     string
	StartDate time.Time
	DueDate   time.Time
	EndDate   time.Time
	HasDates  bool
}

// seedBulkShiftTasks commits a batch of four tasks in project 1 (owned by
// user 1): three dated tasks whose anchors are two days apart and one task
// without any date. The seed is committed through its own session so a later
// failing bulk transaction can be rolled back without losing the seed rows.
func seedBulkShiftTasks(t *testing.T) []shiftSeed {
	t.Helper()

	s := db.NewSession()
	defer s.Close()

	anchor := time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC) // 09:30
	specs := []struct {
		title     string
		dayOffset int
		hasDates  bool
		index     int64
	}{
		{title: "shift-seed-a", dayOffset: 0, hasDates: true, index: 9201},
		{title: "shift-seed-b", dayOffset: 2, hasDates: true, index: 9202},
		{title: "shift-seed-c", dayOffset: 4, hasDates: true, index: 9203},
		{title: "shift-seed-undated", hasDates: false, index: 9204},
	}

	seeds := make([]shiftSeed, 0, len(specs))
	for _, spec := range specs {
		seed := shiftSeed{Title: spec.title, HasDates: spec.hasDates}
		task := &Task{
			Title:       spec.title,
			ProjectID:   1,
			Index:       spec.index,
			CreatedByID: 1,
		}
		if spec.hasDates {
			due := anchor.AddDate(0, 0, spec.dayOffset)
			task.DueDate = due
			task.StartDate = due.Add(-1*time.Hour - 30*time.Minute) // 08:00
			task.EndDate = due.Add(8*time.Hour + 15*time.Minute)    // 17:45

			seed.DueDate = task.DueDate
			seed.StartDate = task.StartDate
			seed.EndDate = task.EndDate
		}
		_, err := s.Insert(task)
		require.NoError(t, err)
		seed.ID = task.ID
		seeds = append(seeds, seed)
	}
	require.NoError(t, s.Commit())
	return seeds
}

func assertTaskDates(t *testing.T, s *xorm.Session, id int64, want shiftSeed) {
	t.Helper()
	got, err := GetTaskByIDSimple(s, id)
	require.NoError(t, err)
	if want.HasDates {
		assert.Equal(t, want.StartDate.Format(shiftTestTimeLayout), got.StartDate.Format(shiftTestTimeLayout), "start_date task %d", id)
		assert.Equal(t, want.DueDate.Format(shiftTestTimeLayout), got.DueDate.Format(shiftTestTimeLayout), "due_date task %d", id)
		assert.Equal(t, want.EndDate.Format(shiftTestTimeLayout), got.EndDate.Format(shiftTestTimeLayout), "end_date task %d", id)
	} else {
		assert.True(t, got.StartDate.IsZero(), "start_date task %d should stay null", id)
		assert.True(t, got.DueDate.IsZero(), "due_date task %d should stay null", id)
		assert.True(t, got.EndDate.IsZero(), "end_date task %d should stay null", id)
	}
}

// TestShiftDateByCalendarDays pins the calendar arithmetic contract: whole
// calendar days, wall clock and location preserved, DST-safe, zero stays zero.
func TestShiftDateByCalendarDays(t *testing.T) {
	t.Run("three anchors two days apart keep their gaps after +3", func(t *testing.T) {
		anchor := time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC)
		shifted := make([]time.Time, 3)
		for i := range shifted {
			original := anchor.AddDate(0, 0, 2*i)
			shifted[i] = shiftDateByCalendarDays(original, 3)
		}

		wantDays := []int{5, 7, 9} // March 5, 7, 9
		for i, got := range shifted {
			assert.Equal(t, 2026, got.Year())
			assert.Equal(t, time.March, got.Month())
			assert.Equal(t, wantDays[i], got.Day())
			assert.Equal(t, 9, got.Hour())
			assert.Equal(t, 30, got.Minute())
			assert.Equal(t, 0, got.Second())
		}
		// The relative intervals are untouched: every pair stays two days.
		assert.Equal(t, 48*time.Hour, shifted[1].Sub(shifted[0]))
		assert.Equal(t, 48*time.Hour, shifted[2].Sub(shifted[1]))
	})

	t.Run("spring-forward DST keeps local wall time", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)

		// 2026-03-07 09:00 EST (UTC-5); the US spring-forward happens the
		// next day at 02:00 local. Shifting one calendar day lands on
		// 2026-03-08 09:00 EDT (UTC-4): same wall clock, 23 absolute hours.
		before := time.Date(2026, 3, 7, 9, 0, 0, 0, ny)
		_, beforeOffset := before.Zone()
		require.Equal(t, -5*3600, beforeOffset)

		after := shiftDateByCalendarDays(before, 1)
		assert.Equal(t, "2026-03-08 09:00:00", after.Format(shiftTestTimeLayout))
		_, afterOffset := after.Zone()
		assert.Equal(t, -4*3600, afterOffset, "the shifted date must carry the post-transition offset")
		assert.Equal(t, 23*time.Hour, after.Sub(before))

		// Crossing the transition with a three-day move behaves the same way.
		three := shiftDateByCalendarDays(time.Date(2026, 3, 5, 9, 0, 0, 0, ny), 3)
		assert.Equal(t, "2026-03-08 09:00:00", three.Format(shiftTestTimeLayout))
		assert.Equal(t, 71*time.Hour, three.Sub(time.Date(2026, 3, 5, 9, 0, 0, 0, ny)))
	})

	t.Run("fall-back DST keeps local wall time", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)

		// 2026-10-31 09:00 EDT (UTC-4); clocks fall back on 2026-11-01.
		before := time.Date(2026, 10, 31, 9, 0, 0, 0, ny)
		after := shiftDateByCalendarDays(before, 1)
		assert.Equal(t, "2026-11-01 09:00:00", after.Format(shiftTestTimeLayout))
		_, offset := after.Zone()
		assert.Equal(t, -5*3600, offset, "the shifted date must carry the post-transition standard offset")
		assert.Equal(t, 25*time.Hour, after.Sub(before))
	})

	t.Run("fixed-offset zones keep the exact offset", func(t *testing.T) {
		loc := time.FixedZone("IST", 5*3600+30*60)
		before := time.Date(2026, 3, 7, 9, 0, 0, 0, loc)
		after := shiftDateByCalendarDays(before, 1)
		assert.Equal(t, "2026-03-08 09:00:00 +0530", after.Format("2006-01-02 15:04:05 -0700"))
		_, offset := after.Zone()
		assert.Equal(t, 5*3600+30*60, offset)
		assert.Equal(t, 24*time.Hour, after.Sub(before))
	})

	t.Run("zero time stays zero", func(t *testing.T) {
		assert.True(t, shiftDateByCalendarDays(time.Time{}, 3).IsZero())
		assert.True(t, shiftDateByCalendarDays(time.Time{}, -3).IsZero())
	})

	t.Run("negative shift crosses year boundary", func(t *testing.T) {
		got := shiftDateByCalendarDays(time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC), -1)
		assert.Equal(t, "2025-12-31 00:30:00", got.Format(shiftTestTimeLayout))
	})

	t.Run("leap day is handled as a calendar day", func(t *testing.T) {
		assert.Equal(t, "2024-02-29 12:00:00",
			shiftDateByCalendarDays(time.Date(2024, 2, 28, 12, 0, 0, 0, time.UTC), 1).Format(shiftTestTimeLayout))
		assert.Equal(t, "2024-03-01 12:00:00",
			shiftDateByCalendarDays(time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC), 1).Format(shiftTestTimeLayout))
	})

	t.Run("shiftTaskDatesByCalendarDays skips unset fields in place", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		task := &Task{
			DueDate:   time.Date(2026, 3, 7, 9, 0, 0, 0, ny),
			StartDate: time.Time{},
			EndDate:   time.Date(2026, 3, 2, 17, 45, 0, 0, time.UTC),
		}
		shiftTaskDatesByCalendarDays(task, 3)
		assert.Equal(t, "2026-03-10 09:00:00", task.DueDate.Format(shiftTestTimeLayout))
		assert.True(t, task.StartDate.IsZero())
		assert.Equal(t, "2026-03-05 17:45:00", task.EndDate.Format(shiftTestTimeLayout))
	})
}

// TestPlanBulkDateShifts verifies the pre-write plan the bulk loop applies,
// including DST-zone inputs and the request/task-level validation.
func TestPlanBulkDateShifts(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	t.Run("plans DST-safe shifts per task and field", func(t *testing.T) {
		existing := map[int64]Task{
			1: {DueDate: time.Date(2026, 3, 7, 9, 0, 0, 0, ny)},
			2: {StartDate: time.Date(2026, 10, 31, 9, 0, 0, 0, ny), EndDate: time.Time{}},
		}
		plans, err := planBulkDateShifts(existing, []int64{1, 2}, 1)
		require.NoError(t, err)

		assert.Equal(t, "2026-03-08 09:00:00", plans[1].DueDate.Format(shiftTestTimeLayout))
		_, offset := plans[1].DueDate.Zone()
		assert.Equal(t, -4*3600, offset)

		assert.Equal(t, "2026-11-01 09:00:00", plans[2].StartDate.Format(shiftTestTimeLayout))
		assert.True(t, plans[2].EndDate.IsZero())
	})

	t.Run("out of range days are rejected", func(t *testing.T) {
		_, err := planBulkDateShifts(nil, nil, MaxBulkDateShiftDays+1)
		var invalid ErrBulkDateShiftInvalid
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, MaxBulkDateShiftDays+1, invalid.Days)

		_, err = planBulkDateShifts(nil, nil, -MaxBulkDateShiftDays-1)
		require.ErrorAs(t, err, &invalid)
	})

	t.Run("date outside the supported year range is rejected with task and field", func(t *testing.T) {
		existing := map[int64]Task{
			7: {DueDate: time.Date(9999, 12, 31, 23, 59, 0, 0, time.UTC)},
		}
		_, err := planBulkDateShifts(existing, []int64{7}, 10)
		var invalid ErrBulkDateShiftInvalid
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, int64(7), invalid.TaskID)
		assert.Equal(t, "due_date", invalid.Field)
	})
}

// TestBulkTask_ShiftDates exercises the full BulkTask model path against the
// sqlite fixtures, including the three-tasks-two-days-apart interval check,
// null preservation, field composition, validation and failure rollback.
func TestBulkTask_ShiftDates(t *testing.T) {
	u := &user.User{ID: 1}

	t.Run("three tasks two days apart shift three days and keep intervals", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		seeds := seedBulkShiftTasks(t)
		require.Len(t, seeds, 4)

		s := db.NewSession()
		defer s.Close()

		ids := []int64{seeds[0].ID, seeds[1].ID, seeds[2].ID, seeds[3].ID}
		bt := &BulkTask{
			TaskIDs:          ids,
			ShiftDatesByDays: 3, // standalone shift: no fields/values needed
		}

		allowed, err := bt.CanUpdate(s, u)
		require.NoError(t, err)
		require.True(t, allowed)

		require.NoError(t, bt.Update(s, u))
		require.NoError(t, s.Commit())

		require.Len(t, bt.Tasks, 4)

		want := []shiftSeed{
			{HasDates: true, StartDate: time.Date(2026, 3, 5, 8, 0, 0, 0, time.UTC), DueDate: time.Date(2026, 3, 5, 9, 30, 0, 0, time.UTC), EndDate: time.Date(2026, 3, 5, 17, 45, 0, 0, time.UTC)},
			{HasDates: true, StartDate: time.Date(2026, 3, 7, 8, 0, 0, 0, time.UTC), DueDate: time.Date(2026, 3, 7, 9, 30, 0, 0, time.UTC), EndDate: time.Date(2026, 3, 7, 17, 45, 0, 0, time.UTC)},
			{HasDates: true, StartDate: time.Date(2026, 3, 9, 8, 0, 0, 0, time.UTC), DueDate: time.Date(2026, 3, 9, 9, 30, 0, 0, time.UTC), EndDate: time.Date(2026, 3, 9, 17, 45, 0, 0, time.UTC)},
			{HasDates: false},
		}

		readS := db.NewSession()
		defer readS.Close()

		var dueTimes []time.Time
		for i, seed := range seeds {
			assertTaskDates(t, readS, seed.ID, want[i])

			// The response tasks carry the same shifted dates in input order.
			returned := bt.Tasks[i]
			require.NotNil(t, returned)
			assert.Equal(t, want[i].StartDate.Format(shiftTestTimeLayout), returned.StartDate.Format(shiftTestTimeLayout))
			assert.Equal(t, want[i].DueDate.Format(shiftTestTimeLayout), returned.DueDate.Format(shiftTestTimeLayout))
			assert.Equal(t, want[i].EndDate.Format(shiftTestTimeLayout), returned.EndDate.Format(shiftTestTimeLayout))

			if want[i].HasDates {
				got, err := GetTaskByIDSimple(readS, seed.ID)
				require.NoError(t, err)
				dueTimes = append(dueTimes, got.DueDate)
			}
		}

		// The original two-day spacing survives the uniform three-day move.
		require.Len(t, dueTimes, 3)
		assert.Equal(t, 48*time.Hour, dueTimes[1].Sub(dueTimes[0]))
		assert.Equal(t, 48*time.Hour, dueTimes[2].Sub(dueTimes[1]))

		// The undated task's columns are SQL NULL, not zero dates.
		db.AssertExists(t, "tasks", map[string]interface{}{
			"id":         seeds[3].ID,
			"due_date":   nil,
			"start_date": nil,
			"end_date":   nil,
		}, false)
	})

	t.Run("shift composes with named non-date fields", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		seeds := seedBulkShiftTasks(t)

		s := db.NewSession()
		defer s.Close()

		bt := &BulkTask{
			TaskIDs:          []int64{seeds[0].ID},
			Fields:           []string{"title", "priority"},
			Values:           &Task{Title: "rescheduled title", Priority: 7},
			ShiftDatesByDays: 3,
		}
		allowed, err := bt.CanUpdate(s, u)
		require.NoError(t, err)
		require.True(t, allowed)
		require.NoError(t, bt.Update(s, u))
		require.NoError(t, s.Commit())

		readS := db.NewSession()
		defer readS.Close()
		got, err := GetTaskByIDSimple(readS, seeds[0].ID)
		require.NoError(t, err)
		assert.Equal(t, "rescheduled title", got.Title)
		assert.Equal(t, int64(7), got.Priority)
		assert.Equal(t, "2026-03-05 08:00:00", got.StartDate.Format(shiftTestTimeLayout))
		assert.Equal(t, "2026-03-05 09:30:00", got.DueDate.Format(shiftTestTimeLayout))
		assert.Equal(t, "2026-03-05 17:45:00", got.EndDate.Format(shiftTestTimeLayout))

		db.AssertExists(t, "tasks", map[string]interface{}{"id": seeds[0].ID, "title": "rescheduled title", "priority": 7}, false)
	})

	t.Run("out of range shift is rejected and writes nothing", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		seeds := seedBulkShiftTasks(t)

		s := db.NewSession()
		defer s.Close()

		bt := &BulkTask{
			TaskIDs:          []int64{seeds[0].ID, seeds[1].ID, seeds[2].ID},
			ShiftDatesByDays: MaxBulkDateShiftDays + 1,
		}

		allowed, err := bt.CanUpdate(s, u)
		require.Error(t, err)
		assert.False(t, allowed)
		var invalid ErrBulkDateShiftInvalid
		require.ErrorAs(t, err, &invalid)

		// Update re-validates for callers that bypass CanUpdate.
		err = bt.Update(s, u)
		require.ErrorAs(t, err, &invalid)
		assert.Empty(t, bt.Tasks)
		require.NoError(t, s.Rollback())

		readS := db.NewSession()
		defer readS.Close()
		for i := 0; i < 3; i++ {
			assertTaskDates(t, readS, seeds[i].ID, seeds[i])
		}
	})

	t.Run("illegal shifted date rejects the whole batch", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)

		// One task carries a date at the far edge of the DATETIME range; a
		// ten-day shift pushes it into year 10000, which the planner rejects.
		edge := shiftSeed{
			Title:    "shift-seed-edge",
			HasDates: true,
			DueDate:  time.Date(9999, 12, 31, 23, 59, 0, 0, time.UTC),
		}
		seedSession := db.NewSession()
		edgeTask := &Task{
			Title:       edge.Title,
			ProjectID:   1,
			Index:       9205,
			CreatedByID: 1,
			DueDate:     edge.DueDate,
		}
		_, err := seedSession.Insert(edgeTask)
		require.NoError(t, err)
		require.NoError(t, seedSession.Commit())
		seedSession.Close()
		edge.ID = edgeTask.ID

		// Two healthy two-day-spaced tasks ride in the same batch so the
		// injection proves the entire batch is aborted, not just the bad row.
		healthy := seedBulkShiftTasks(t)

		s := db.NewSession()
		defer s.Close()
		ids := []int64{healthy[0].ID, healthy[1].ID, healthy[2].ID, edge.ID}
		bt := &BulkTask{TaskIDs: ids, ShiftDatesByDays: 10}

		allowed, err := bt.CanUpdate(s, u)
		require.NoError(t, err)
		require.True(t, allowed)

		err = bt.Update(s, u)
		var invalid ErrBulkDateShiftInvalid
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, edge.ID, invalid.TaskID)
		assert.Equal(t, "due_date", invalid.Field)
		assert.Empty(t, bt.Tasks)
		require.NoError(t, s.Rollback())

		readS := db.NewSession()
		defer readS.Close()
		assertTaskDates(t, readS, edge.ID, edge)
		for i := 0; i < 3; i++ {
			assertTaskDates(t, readS, healthy[i].ID, healthy[i])
		}
	})

	t.Run("one unauthorized task injects failure and rolls back the shift", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		seeds := seedBulkShiftTasks(t)

		s := db.NewSession()
		defer s.Close()

		// Task 14 belongs to project 5 (owned by user 5); user 1 has no write
		// access to it. It is injected as the fourth id in a batch of the three
		// two-day-spaced tasks.
		ids := []int64{seeds[0].ID, seeds[1].ID, seeds[2].ID, 14}
		bt := &BulkTask{TaskIDs: ids, ShiftDatesByDays: 3}

		allowed, err := bt.CanUpdate(s, u)
		require.NoError(t, err)
		assert.False(t, allowed, "CanUpdate fans the write check across every involved project")

		// Drive Update directly, mirroring the handler after its CanUpdate gate;
		// the write-lock pass rejects task 14 before the update loop writes.
		err = bt.Update(s, u)
		require.ErrorIs(t, err, ErrGenericForbidden{})
		assert.Empty(t, bt.Tasks)
		require.NoError(t, s.Rollback())

		readS := db.NewSession()
		defer readS.Close()

		// All three spaced tasks keep their original dates and intervals.
		for i := 0; i < 3; i++ {
			assertTaskDates(t, readS, seeds[i].ID, seeds[i])
		}
		var dues []time.Time
		for i := 0; i < 3; i++ {
			got, err := GetTaskByIDSimple(readS, seeds[i].ID)
			require.NoError(t, err)
			dues = append(dues, got.DueDate)
		}
		assert.Equal(t, 48*time.Hour, dues[1].Sub(dues[0]))
		assert.Equal(t, 48*time.Hour, dues[2].Sub(dues[1]))

		// The injected forbidden task is untouched as well.
		task14, err := GetTaskByIDSimple(readS, 14)
		require.NoError(t, err)
		assert.Equal(t, "task #14 basic other project", task14.Title)
		assert.True(t, task14.DueDate.IsZero())
	})
}

// TestAppendUniqueFields covers the field-list helper used to add the three
// date columns to a shift request without duplicating caller-supplied names.
func TestAppendUniqueFields(t *testing.T) {
	assert.Equal(t, []string{"title", "due_date", "start_date", "end_date"},
		appendUniqueFields([]string{"title"}, bulkDateFields...))
	assert.Equal(t, []string{"due_date", "title", "start_date"},
		appendUniqueFields([]string{"due_date", "title"}, "due_date", "start_date"))
	assert.Equal(t, []string{}, appendUniqueFields(nil))
}
