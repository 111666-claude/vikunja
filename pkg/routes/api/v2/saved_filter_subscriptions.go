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

package apiv2

import (
	"context"
	"net/http"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterSavedFilterSubscriptionRoutes wires the optional filter-level hit
// notifications onto the Huma API. Subscribing establishes a baseline of the
// tasks currently matching as the subscriber can see them; only later
// outside->inside transitions produce notifications.
func RegisterSavedFilterSubscriptionRoutes(api huma.API) {
	tags := []string{"filters"}

	Register(api, huma.Operation{
		OperationID: "filters-subscription-put",
		Summary:     "Subscribe to a saved filter's hit notifications",
		Description: "Opts the authenticated user in to notifications when a task they can read first enters the saved filter's result set (and again after it leaves and re-enters). The call is idempotent. On subscribe the current matches are recorded as the baseline and do not notify; subsequent condition edits mint a new filter version and recompute the baseline. Only tasks the subscriber currently has read access to are ever matched or notified.",
		Method:      http.MethodPut,
		Path:        "/filters/{filter}/subscription",
		Tags:        tags,
	}, savedFilterSubscriptionPut)

	Register(api, huma.Operation{
		OperationID: "filters-subscription-get",
		Summary:     "Get the caller's filter subscription",
		Description: "Returns the authenticated user's subscription to the saved filter, or 404 when they are not subscribed.",
		Method:      http.MethodGet,
		Path:        "/filters/{filter}/subscription",
		Tags:        tags,
	}, savedFilterSubscriptionGet)

	Register(api, huma.Operation{
		OperationID: "filters-subscription-delete",
		Summary:     "Unsubscribe from a saved filter's hit notifications",
		Description: "Removes the authenticated user's filter subscription and its edge state. Idempotent: unsubscribing without a subscription succeeds.",
		Method:      http.MethodDelete,
		Path:        "/filters/{filter}/subscription",
		Tags:        tags,
	}, savedFilterSubscriptionDelete)

	Register(api, huma.Operation{
		OperationID: "filters-subscriptions-list",
		Summary:     "List subscribers of a saved filter",
		Description: "Returns all users subscribed to the filter's hit notifications. Only the filter owner may list its subscribers.",
		Method:      http.MethodGet,
		Path:        "/filters/{filter}/subscriptions",
		Tags:        tags,
	}, savedFilterSubscriptionsList)
}

func init() { AddRouteRegistrar(RegisterSavedFilterSubscriptionRoutes) }

type savedFilterSubscriptionPath struct {
	FilterID int64 `path:"filter" doc:"The numeric id of the saved filter."`
}

func savedFilterSubscriptionPut(ctx context.Context, in *savedFilterSubscriptionPath) (*singleBody[models.SavedFilterSubscription], error) {
	s := db.NewSession()
	defer s.Close()

	u, err := authUserFromCtx(ctx, s)
	if err != nil {
		_ = s.Rollback()
		return nil, err
	}

	subscription, err := models.SubscribeToSavedFilter(s, in.FilterID, u.ID)
	if err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.SavedFilterSubscription]{Body: subscription}, nil
}

func savedFilterSubscriptionGet(ctx context.Context, in *savedFilterSubscriptionPath) (*singleBody[models.SavedFilterSubscription], error) {
	s := db.NewSession()
	defer s.Close()

	u, err := authUserFromCtx(ctx, s)
	if err != nil {
		return nil, err
	}

	subscription, err := models.GetSavedFilterSubscription(s, in.FilterID, u.ID)
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[models.SavedFilterSubscription]{Body: subscription}, nil
}

func savedFilterSubscriptionDelete(ctx context.Context, in *savedFilterSubscriptionPath) (*emptyBody, error) {
	s := db.NewSession()
	defer s.Close()

	u, err := authUserFromCtx(ctx, s)
	if err != nil {
		_ = s.Rollback()
		return nil, err
	}

	if err := models.UnsubscribeFromSavedFilter(s, in.FilterID, u.ID); err != nil {
		_ = s.Rollback()
		return nil, translateDomainError(err)
	}
	if err := s.Commit(); err != nil {
		return nil, translateDomainError(err)
	}
	return &emptyBody{}, nil
}

func savedFilterSubscriptionsList(ctx context.Context, in *savedFilterSubscriptionPath) (*singleBody[[]*models.SavedFilterSubscription], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	s := db.NewSession()
	defer s.Close()

	filter := &models.SavedFilter{ID: in.FilterID}
	canRead, _, err := filter.CanRead(s, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRead {
		return nil, errReadForbidden(a)
	}

	subscriptions, err := models.ListSavedFilterSubscriptions(s, in.FilterID)
	if err != nil {
		return nil, translateDomainError(err)
	}
	return &singleBody[[]*models.SavedFilterSubscription]{Body: &subscriptions}, nil
}
