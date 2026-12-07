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
	"errors"
	"fmt"
	"net/http"
	"time"

	"code.vikunja.io/api/pkg/web"
)

// MaxBulkDateShiftDays bounds the relative calendar-day shift accepted by a
// bulk task update. Roughly a century in either direction is far beyond any
// realistic schedule move while keeping shifted dates inside the DATETIME
// range of every supported database even for tasks already sitting near the
// year limits.
const MaxBulkDateShiftDays = 36500

// bulkDateShiftPlan holds the shifted date triple for one task, computed from
// the task's own stored dates before any row of the batch is written.
type bulkDateShiftPlan struct {
	DueDate   time.Time
	StartDate time.Time
	EndDate   time.Time
}

// shiftDateByCalendarDays moves d by days calendar days while preserving the
// wall-clock time and the location (timezone) d carries. The arithmetic goes
// through time.Date with the shifted day number instead of d.Add(24h*days),
// so crossing a DST transition keeps the local time of day: a 09:00 date on
// the day before a spring-forward stays 09:00 local afterwards (the absolute
// instant moves by 23 or 25 hours instead of exactly 24). The zero time is
// returned unchanged, which is how "this date field was never set" stays NULL.
func shiftDateByCalendarDays(d time.Time, days int) time.Time {
	if d.IsZero() {
		return time.Time{}
	}
	year, month, day := d.Date()
	hour, minute, second := d.Clock()
	return time.Date(year, month, day+days, hour, minute, second, d.Nanosecond(), d.Location())
}

// shiftTaskDatesByCalendarDays applies shiftDateByCalendarDays to every
// non-zero date field of t in place.
func shiftTaskDatesByCalendarDays(t *Task, days int) {
	if t == nil || days == 0 {
		return
	}
	t.DueDate = shiftDateByCalendarDays(t.DueDate, days)
	t.StartDate = shiftDateByCalendarDays(t.StartDate, days)
	t.EndDate = shiftDateByCalendarDays(t.EndDate, days)
}

// validateBulkDateShiftDays checks the requested shift range.
func validateBulkDateShiftDays(days int) error {
	if days < -MaxBulkDateShiftDays || days > MaxBulkDateShiftDays {
		return ErrBulkDateShiftInvalid{
			Days: days,
			Reason: fmt.Sprintf("shift_dates_by_days must be between %d and %d",
				-MaxBulkDateShiftDays, MaxBulkDateShiftDays),
		}
	}
	return nil
}

// planBulkDateShifts computes the shifted date triple for every unique task
// id from its locked stored task. It validates the shift range and that every
// resulting date is representable by the supported databases, so the caller
// can reject the whole batch before issuing the first UPDATE.
func planBulkDateShifts(existing map[int64]Task, ids []int64, days int) (map[int64]bulkDateShiftPlan, error) {
	if err := validateBulkDateShiftDays(days); err != nil {
		return nil, err
	}

	plans := make(map[int64]bulkDateShiftPlan, len(ids))
	for _, id := range ids {
		ot := existing[id]
		plan := bulkDateShiftPlan{
			DueDate:   shiftDateByCalendarDays(ot.DueDate, days),
			StartDate: shiftDateByCalendarDays(ot.StartDate, days),
			EndDate:   shiftDateByCalendarDays(ot.EndDate, days),
		}
		for field, shifted := range map[string]time.Time{
			"due_date":   plan.DueDate,
			"start_date": plan.StartDate,
			"end_date":   plan.EndDate,
		} {
			if shifted.IsZero() {
				continue
			}
			// MySQL DATETIME only covers years 1000..9999; the other supported
			// databases are wider, so this common bound keeps the batch portable.
			if y := shifted.Year(); y < 1 || y > 9999 {
				return nil, ErrBulkDateShiftInvalid{
					Days:   days,
					TaskID: id,
					Field:  field,
					Reason: fmt.Sprintf("shifting %s of task %d by %d calendar days yields unsupported year %d",
						field, id, days, y),
				}
			}
		}
		plans[id] = plan
	}
	return plans, nil
}

// ErrCodeBulkDateShiftInvalid holds the unique world-error code of this error.
const ErrCodeBulkDateShiftInvalid = 4043

// ErrBulkDateShiftInvalid is returned when a bulk date shift asks for an
// unsupported number of days or would produce a date that cannot be stored.
// Because the shift is planned and validated for every task before the update
// loop starts, the whole batch is rejected atomically: no task is modified.
type ErrBulkDateShiftInvalid struct {
	// Days is the requested shift in calendar days.
	Days int
	// TaskID is the task whose shifted date is invalid; 0 for a request-wide
	// problem such as an out-of-range shift value.
	TaskID int64
	// Field is the task date column ("due_date", "start_date" or "end_date")
	// that produced the invalid result.
	Field string
	// Reason is a human-readable explanation used as the API message.
	Reason string
}

// IsErrBulkDateShiftInvalid checks if an error is a ErrBulkDateShiftInvalid.
func IsErrBulkDateShiftInvalid(err error) bool {
	var e ErrBulkDateShiftInvalid
	return errors.As(err, &e)
}

func (err ErrBulkDateShiftInvalid) Error() string {
	if err.TaskID != 0 {
		return fmt.Sprintf("Cannot shift dates for task %d (%s): %s", err.TaskID, err.Field, err.Reason)
	}
	return "Invalid bulk date shift: " + err.Reason
}

func (err ErrBulkDateShiftInvalid) HTTPError() web.HTTPError {
	return web.HTTPError{
		HTTPCode: http.StatusBadRequest,
		Code:     ErrCodeBulkDateShiftInvalid,
		Message:  err.Error(),
	}
}
