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

package utils

import "time"

// nowFunc is the single indirection behind Now, so tests can advance a
// deterministic, controllable clock instead of sleeping for real deadlines.
var nowFunc = time.Now

// Now returns the current time. Production code that needs to reason about
// deadlines or expiry must call this instead of time.Now directly, which
// keeps the behaviour testable through SetNowFuncForTests.
func Now() time.Time {
	return nowFunc()
}

// SetNowFuncForTests replaces the clock behind Now and returns a restore
// function. Tests typically defer the returned function:
//
//	defer utils.SetNowFuncForTests(func() time.Time { return fixed })()
//
// The override is process-global: tests using it must not run in parallel.
func SetNowFuncForTests(f func() time.Time) (restore func()) {
	previous := nowFunc
	nowFunc = f
	return func() { nowFunc = previous }
}
