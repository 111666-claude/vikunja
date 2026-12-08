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
	"net/http"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHumaSavedFilterSubscriptions covers the /api/v2/filters/{filter}/subscription
// contract: opt-in is idempotent, the owner can list subscribers, non-owners
// cannot list, lookup/delete follow the subscription state, and unknown filters
// map to 404. The notification sequence itself is covered by
// models.TestSavedFilterHitNotificationsScenario.
//
// Fixture saved filter #1 is owned by user1 (see pkg/db/fixtures/saved_filters.yml).
func TestHumaSavedFilterSubscriptions(t *testing.T) {
	e := setupTestingEnv(t, "")
	t.Cleanup(func() { _ = db.LoadFixtures() })

	ownerToken := humaTokenFor(t, &testuser1)
	subscriberToken := humaTokenFor(t, &testuser2)
	strangerToken := humaTokenFor(t, &user.User{ID: 3, Username: "user3", Issuer: "local"})

	const filterPath = "/api/v2/filters/1/subscription"
	const listPath = "/api/v2/filters/1/subscriptions"

	// Subscribing as user2 to user1's filter succeeds even though user2 is not
	// the filter owner: the hit engine scopes matches to the subscriber's own
	// project permissions.
	rec := humaRequest(t, e, http.MethodPut, filterPath, "", subscriberToken, "")
	require.Equal(t, http.StatusOK, rec.Code, "subscribe body: %s", rec.Body.String())

	var subscription models.SavedFilterSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subscription))
	assert.EqualValues(t, 1, subscription.FilterID)
	assert.EqualValues(t, 2, subscription.UserID)
	require.Positive(t, subscription.ID)
	subscriptionID := subscription.ID

	// The put is idempotent and returns the same row.
	rec = humaRequest(t, e, http.MethodPut, filterPath, "", subscriberToken, "")
	require.Equal(t, http.StatusOK, rec.Code, "idempotent subscribe body: %s", rec.Body.String())
	var again models.SavedFilterSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &again))
	assert.Equal(t, subscriptionID, again.ID)

	// The subscriber can read their own subscription.
	rec = humaRequest(t, e, http.MethodGet, filterPath, "", subscriberToken, "")
	require.Equal(t, http.StatusOK, rec.Code, "get own subscription body: %s", rec.Body.String())
	var got models.SavedFilterSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, subscriptionID, got.ID)

	// A user who never subscribed gets a 404 with the domain error code.
	rec = humaRequest(t, e, http.MethodGet, filterPath, "", strangerToken, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "stranger get body: %s", rec.Body.String())
	var problem v2ProblemJSON
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, models.ErrCodeSavedFilterSubscriptionNotFound, problem.Code)

	// The filter owner can list subscribers and gets the user payload.
	rec = humaRequest(t, e, http.MethodGet, listPath, "", ownerToken, "")
	require.Equal(t, http.StatusOK, rec.Code, "owner list body: %s", rec.Body.String())
	var subscribers []*models.SavedFilterSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subscribers))
	require.Len(t, subscribers, 1)
	assert.Equal(t, subscriptionID, subscribers[0].ID)
	require.NotNil(t, subscribers[0].User)
	assert.EqualValues(t, 2, subscribers[0].User.ID)

	// A non-owner cannot list the filter's subscribers.
	rec = humaRequest(t, e, http.MethodGet, listPath, "", strangerToken, "")
	assert.Equal(t, http.StatusForbidden, rec.Code, "non-owner list body: %s", rec.Body.String())

	// Subscribing to a filter that does not exist is a 404 domain error.
	rec = humaRequest(t, e, http.MethodPut, "/api/v2/filters/999999/subscription", "", subscriberToken, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "missing filter subscribe body: %s", rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, models.ErrCodeSavedFilterDoesNotExist, problem.Code)

	// Unsubscribe removes the row; the endpoint is idempotent.
	rec = humaRequest(t, e, http.MethodDelete, filterPath, "", subscriberToken, "")
	assert.Equal(t, http.StatusNoContent, rec.Code, "unsubscribe body: %s", rec.Body.String())

	rec = humaRequest(t, e, http.MethodGet, filterPath, "", subscriberToken, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "subscription must be gone after delete: %s", rec.Body.String())

	rec = humaRequest(t, e, http.MethodDelete, filterPath, "", subscriberToken, "")
	assert.Equal(t, http.StatusNoContent, rec.Code, "idempotent unsubscribe body: %s", rec.Body.String())
}
