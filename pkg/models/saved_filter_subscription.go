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
	"time"

	"code.vikunja.io/api/pkg/user"

	"xorm.io/xorm"
)

// SavedFilterSubscription is an opt-in for filter-hit notifications on a saved
// filter. A row means "notify me when a task I can read first enters the filter
// result". Subscriptions are per user and independent of filter ownership: the
// hit engine evaluates the filter with the subscriber's own permissions, so a
// subscriber only ever learns about tasks they are allowed to see.
type SavedFilterSubscription struct {
	// The unique numeric id of this subscription.
	ID int64 `xorm:"autoincr not null unique pk" json:"id" readOnly:"true" doc:"The unique, numeric id of this filter subscription."`
	// The saved filter this subscription is for.
	FilterID int64 `xorm:"bigint not null unique(sfsub_filter_user)" json:"filter_id" readOnly:"true" doc:"The id of the saved filter whose hits the user subscribes to."`
	// The user who subscribed.
	UserID int64 `xorm:"bigint not null index unique(sfsub_filter_user)" json:"user_id" readOnly:"true" doc:"The id of the subscribed user."`

	// The subscribed user, populated only by list endpoints.
	User *user.User `xorm:"-" json:"user,omitempty" readOnly:"true" doc:"The subscribed user; populated by the subscription list."`

	// A timestamp when this subscription was created. You cannot change this value.
	Created time.Time `xorm:"created not null" json:"created" readOnly:"true" doc:"A timestamp when this subscription was created."`
	// A timestamp when this subscription was last updated. You cannot change this value.
	Updated time.Time `xorm:"updated not null" json:"updated" readOnly:"true" doc:"A timestamp when this subscription was last updated."`
}

// TableName returns the table name for saved filter subscriptions.
func (*SavedFilterSubscription) TableName() string {
	return "saved_filter_subscriptions"
}

// SavedFilterVersion is an immutable snapshot of a saved filter's conditions.
// Every edit that changes the filter expression mints the next version; hit
// baselines and per-task edge state are scoped to a version, so editing the
// conditions recomputes the baseline instead of replaying notifications for
// tasks that already match.
type SavedFilterVersion struct {
	// The unique numeric id of this version.
	ID int64 `xorm:"autoincr not null unique pk" json:"id" readOnly:"true" doc:"The unique, numeric id of this filter version."`
	// The saved filter this version belongs to.
	FilterID int64 `xorm:"bigint not null unique(sfver_filter_version)" json:"filter_id" readOnly:"true" doc:"The id of the saved filter this version belongs to."`
	// The per-filter, monotonically increasing version number, starting at 1.
	Version int64 `xorm:"bigint not null unique(sfver_filter_version)" json:"version" readOnly:"true" doc:"The per-filter version number, starting at 1."`
	// The filter query and collection options as they were when this version was created.
	Filters *TaskCollection `xorm:"JSON not null" json:"filters" readOnly:"true" doc:"The filter conditions snapshot of this version."`
	// The user who created this version (the filter owner for condition edits).
	CreatedByID int64 `xorm:"bigint not null" json:"created_by_id" readOnly:"true" doc:"The id of the user who created this version."`

	// A timestamp when this version was created. You cannot change this value.
	Created time.Time `xorm:"created not null" json:"created" readOnly:"true" doc:"A timestamp when this version was created."`
}

// TableName returns the table name for saved filter versions.
func (*SavedFilterVersion) TableName() string {
	return "saved_filter_versions"
}

// SavedFilterHitState is the durable edge state of one
// (subscription, filter version, task) triple. Inside records whether the task
// currently belongs to the subscriber's permission-scoped filter result.
//
// The state machine is what makes the notification sequence exact:
//   - absent/Inside=false -> Inside=true is an entry transition and emits one
//     notification;
//   - a repeated event or a restart re-evaluates to the same Inside=true row and
//     emits nothing;
//   - Inside=true -> false on leave (condition change, done, permission loss)
//     re-arms the edge, so a later re-entry notifies again.
//
// The unique key doubles as the concurrency claim: two reconcilers racing the
// same transition cannot both insert a state row.
type SavedFilterHitState struct {
	// The unique numeric id of this state row.
	ID int64 `xorm:"autoincr not null unique pk" json:"-"`
	// The subscription this state belongs to.
	SubscriptionID int64 `xorm:"bigint not null unique(sfhit_sub_ver_task)" json:"-"`
	// Denormalized filter id for sweep and access-loss queries.
	FilterID int64 `xorm:"bigint not null index" json:"-"`
	// Denormalized subscriber id for access-loss queries.
	UserID int64 `xorm:"bigint not null index" json:"-"`
	// The filter version this state was computed against.
	VersionID int64 `xorm:"bigint not null unique(sfhit_sub_ver_task)" json:"-"`
	// The task whose membership is tracked.
	TaskID int64 `xorm:"bigint not null unique(sfhit_sub_ver_task)" json:"-"`
	// Whether the task is currently inside the subscriber's visible result set.
	Inside bool `xorm:"bool not null default false" json:"-"`
	// When the entry transition that produced the last notification happened.
	NotifiedAt *time.Time `xorm:"datetime null" json:"-"`

	Created time.Time `xorm:"created not null" json:"-"`
	Updated time.Time `xorm:"updated not null" json:"-"`
}

// TableName returns the table name for saved filter hit states.
func (*SavedFilterHitState) TableName() string {
	return "saved_filter_hit_states"
}

// filterDefinitionSignature identifies the membership-defining parts of a
// filter collection. Sorting and paging options do not change which tasks match,
// so editing only those must not mint a new version.
func filterDefinitionSignature(fc *TaskCollection) string {
	if fc == nil {
		return ""
	}
	return fc.Filter + "\x00" + fc.FilterTimezone + "\x00" +
		boolString(fc.FilterIncludeNulls) + "\x00" + fc.Search
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func maxSavedFilterVersion(s *xorm.Session, filterID int64) (int64, error) {
	v := &SavedFilterVersion{}
	has, err := s.Where("filter_id = ?", filterID).
		OrderBy("version DESC").
		Get(v)
	if err != nil {
		return 0, err
	}
	if !has {
		return 0, nil
	}
	return v.Version, nil
}

// CreateSavedFilterVersion appends the next version for a filter and snapshots
// the given collection as that version's conditions.
func CreateSavedFilterVersion(s *xorm.Session, filter *SavedFilter, createdByID int64) (*SavedFilterVersion, error) {
	maxVersion, err := maxSavedFilterVersion(s, filter.ID)
	if err != nil {
		return nil, err
	}

	version := &SavedFilterVersion{
		FilterID:    filter.ID,
		Version:     maxVersion + 1,
		Filters:     filter.Filters,
		CreatedByID: createdByID,
	}
	if _, err := s.Insert(version); err != nil {
		return nil, err
	}
	return version, nil
}

// EnsureSavedFilterVersion returns the filter's newest version, creating
// version 1 from the current conditions when none exists. This covers filters
// created before the hit-notification feature and rows written by fixtures.
func EnsureSavedFilterVersion(s *xorm.Session, filter *SavedFilter) (*SavedFilterVersion, error) {
	version := &SavedFilterVersion{}
	has, err := s.Where("filter_id = ?", filter.ID).
		OrderBy("version DESC").
		Get(version)
	if err != nil {
		return nil, err
	}
	if has {
		return version, nil
	}
	return CreateSavedFilterVersion(s, filter, filter.OwnerID)
}

// SubscribeToSavedFilter opts userID in to hit notifications for filterID. The
// call is idempotent: an existing subscription is returned unchanged. A fresh
// (or version-less) subscription gets a baseline of the tasks currently matching
// as the subscriber can see them; baseline members are recorded as inside but
// never notified, so subscribing never replays the current queue.
func SubscribeToSavedFilter(s *xorm.Session, filterID, userID int64) (subscription *SavedFilterSubscription, err error) {
	filter, err := GetSavedFilterSimpleByID(s, filterID)
	if err != nil {
		return nil, err
	}

	// Validate the subscriber exists; the matching queries scope by this id anyway.
	if _, err := user.GetUserByID(s, userID); err != nil {
		return nil, err
	}

	subscription = &SavedFilterSubscription{}
	has, err := s.
		Where("filter_id = ? AND user_id = ?", filterID, userID).
		Get(subscription)
	if err != nil {
		return nil, err
	}
	if !has {
		subscription = &SavedFilterSubscription{
			FilterID: filterID,
			UserID:   userID,
		}
		if _, err := s.Insert(subscription); err != nil {
			return nil, err
		}
	}

	version, err := EnsureSavedFilterVersion(s, filter)
	if err != nil {
		return nil, err
	}

	if err := establishVersionBaseline(s, subscription, filter, version); err != nil {
		return nil, err
	}

	return subscription, nil
}

// UnsubscribeFromSavedFilter removes the subscription and all of its edge
// state. It is idempotent: unsubscribing a user without a row is a no-op.
func UnsubscribeFromSavedFilter(s *xorm.Session, filterID, userID int64) error {
	subscription := &SavedFilterSubscription{}
	has, err := s.
		Where("filter_id = ? AND user_id = ?", filterID, userID).
		Get(subscription)
	if err != nil {
		return err
	}
	if !has {
		return nil
	}

	if _, err := s.
		Where("subscription_id = ?", subscription.ID).
		Delete(&SavedFilterHitState{}); err != nil {
		return err
	}
	_, err = s.ID(subscription.ID).Delete(&SavedFilterSubscription{})
	return err
}

// GetSavedFilterSubscription returns the caller's subscription for a filter,
// or ErrSavedFilterSubscriptionNotFound when the user is not subscribed.
func GetSavedFilterSubscription(s *xorm.Session, filterID, userID int64) (*SavedFilterSubscription, error) {
	subscription := &SavedFilterSubscription{}
	has, err := s.
		Where("filter_id = ? AND user_id = ?", filterID, userID).
		Get(subscription)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrSavedFilterSubscriptionNotFound{FilterID: filterID, UserID: userID}
	}
	return subscription, nil
}

// ListSavedFilterSubscriptions returns every subscription for a filter, with
// the subscriber users loaded. The caller (route handler) is responsible for
// checking that the filter owner may list them.
func ListSavedFilterSubscriptions(s *xorm.Session, filterID int64) (subscriptions []*SavedFilterSubscription, err error) {
	subscriptions = []*SavedFilterSubscription{}
	if err = s.
		Where("filter_id = ?", filterID).
		OrderBy("id ASC").
		Find(&subscriptions); err != nil {
		return nil, err
	}

	userIDs := make([]int64, 0, len(subscriptions))
	for _, sub := range subscriptions {
		userIDs = append(userIDs, sub.UserID)
	}
	if len(userIDs) == 0 {
		return subscriptions, nil
	}

	usersByID, err := user.GetUsersByIDs(s, userIDs)
	if err != nil {
		return nil, err
	}
	for _, sub := range subscriptions {
		if u, ok := usersByID[sub.UserID]; ok {
			sub.User = u
		}
	}
	return subscriptions, nil
}

// RebaselineSavedFilterSubscriptionsForVersion records the current matches of
// every subscription to a filter as the new version's baseline without
// sending notifications. Called when filter conditions are edited and a new
// version is minted inside the same transaction.
func RebaselineSavedFilterSubscriptionsForVersion(s *xorm.Session, filter *SavedFilter, version *SavedFilterVersion) error {
	subscriptions := []*SavedFilterSubscription{}
	if err := s.
		Where("filter_id = ?", filter.ID).
		OrderBy("id ASC").
		Find(&subscriptions); err != nil {
		return err
	}

	for _, subscription := range subscriptions {
		if _, err := user.GetUserByID(s, subscription.UserID); err != nil {
			if user.IsErrUserDoesNotExist(err) {
				continue
			}
			return err
		}
		if err := establishVersionBaseline(s, subscription, filter, version); err != nil {
			return err
		}
	}
	return nil
}

// DeleteSavedFilterHitData removes all subscription, version and edge state
// for a deleted filter.
func DeleteSavedFilterHitData(s *xorm.Session, filterID int64) error {
	if _, err := s.Where("filter_id = ?", filterID).Delete(&SavedFilterHitState{}); err != nil {
		return err
	}
	if _, err := s.Where("filter_id = ?", filterID).Delete(&SavedFilterVersion{}); err != nil {
		return err
	}
	if _, err := s.Where("filter_id = ?", filterID).Delete(&SavedFilterSubscription{}); err != nil {
		return err
	}
	return nil
}
