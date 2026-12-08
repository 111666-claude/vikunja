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
	"encoding/json"

	"code.vikunja.io/api/pkg/db"

	"github.com/ThreeDotsLabs/watermill/message"
)

// SavedFilterHitListener reconciles filter subscriptions when a task is created,
// updated or restored. All three event payloads carry the same {task, doer}
// shape, so one handler serves all three topics (registered per topic with the
// same Name via RegisterListeners).
type SavedFilterHitListener struct{}

// Name defines the listener name used in the watermill consumer id.
func (l *SavedFilterHitListener) Name() string {
	return "saved.filter.hit.reconcile"
}

// Handle evaluates the event's task against every relevant filter subscription.
// The reconciliation persists edge state and notifications in one transaction;
// returning an error rolls it back and lets the event bus retry, while a
// redelivered event after a committed transition finds the inside row and sends
// nothing.
func (l *SavedFilterHitListener) Handle(msg *message.Message) (err error) {
	event := &TaskUpdatedEvent{}
	if err = json.Unmarshal(msg.Payload, event); err != nil {
		return err
	}
	if event.Task == nil || event.Task.ID <= 0 {
		return nil
	}

	sess := db.NewSession()
	defer sess.Close()

	if _, err = ReconcileSavedFilterHitsForTasks(sess, []int64{event.Task.ID}); err != nil {
		_ = sess.Rollback()
		return err
	}
	return sess.Commit()
}
