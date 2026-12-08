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
	"code.vikunja.io/api/pkg/i18n"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"
)

func init() {
	notifications.Register(func() notifications.PersistedNotification {
		return &SavedFilterHitNotification{}
	})
}

// SavedFilterHitNotification is sent to a filter subscriber when a task they can
// read first enters the filter's current result set (or re-enters after leaving).
type SavedFilterHitNotification struct {
	// The filter whose result set the task entered.
	Filter *SavedFilter `json:"filter"`
	// The task that entered the result set.
	Task *Task `json:"task"`
	// The project the task belongs to; drives the notification feed's permission
	// filter so old hit notifications disappear after the subscriber loses access.
	Project *Project `json:"project"`
	// The recipient, used for mail rendering only; not persisted in the JSON payload.
	Target *user.User `json:"-"`
}

// Name returns the notification type name stored on the notifications row.
func (n *SavedFilterHitNotification) Name() string {
	return "filter.hit"
}

// SubjectID anchors the notification to the task it is about.
func (n *SavedFilterHitNotification) SubjectID() int64 {
	if n.Task != nil {
		return n.Task.ID
	}
	return 0
}

// ProjectID reports the task's project so the notification feed can hide rows
// whose project the recipient can no longer read. A fresh/empty payload fails
// closed with ProjectIDUnresolved, like the other project-scoped notifications.
func (n *SavedFilterHitNotification) ProjectID() int64 {
	return notificationProjectID(n.Task, n.Project)
}

// ToTitle returns the translated one-line title used in the notification feed
// and as the mail subject.
func (n *SavedFilterHitNotification) ToTitle(lang string) string {
	taskTitle, identifier, filterTitle := "", "", ""
	if n.Task != nil {
		taskTitle = n.Task.Title
		identifier = n.Task.GetFullIdentifier()
	}
	if n.Filter != nil {
		filterTitle = n.Filter.Title
	}
	return i18n.T(lang, "notifications.filter_hit.subject", taskTitle, identifier, filterTitle)
}

// ToMail renders the hit notification email.
func (n *SavedFilterHitNotification) ToMail(lang string) *notifications.Mail {
	if n.Target == nil {
		return nil
	}

	filterTitle := ""
	if n.Filter != nil {
		filterTitle = n.Filter.Title
	}
	taskTitle := ""
	identifier := ""
	taskURL := ""
	if n.Task != nil {
		taskTitle = n.Task.Title
		identifier = n.Task.GetFullIdentifier()
		taskURL = n.Task.GetFrontendURL()
	}

	mail := notifications.NewMail().
		Greeting(i18n.T(lang, "notifications.greeting", n.Target.GetName())).
		Line(i18n.T(lang, "notifications.filter_hit.message",
			notifications.EscapeMarkdown(taskTitle),
			notifications.EscapeMarkdown(identifier),
			notifications.EscapeMarkdown(filterTitle))).
		Action(i18n.T(lang, "notifications.common.actions.open_task"), taskURL).
		IncludeLinkToSettings(lang)

	return mail
}

// ThreadID groups hit mails for the same task in the recipient's mail thread.
func (n *SavedFilterHitNotification) ThreadID() string {
	if n.Task == nil {
		return ""
	}
	return getThreadID(n.Task.ID)
}

// ToDB persists the notification payload; the registered factory re-hydrates it
// when the notification feed reads rows back.
func (n *SavedFilterHitNotification) ToDB() interface{} {
	return n
}
