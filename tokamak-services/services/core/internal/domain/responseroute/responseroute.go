// Package responseroute remembers which provider produced a Responses-API
// object, so a later request that names that id (retrieve, delete, cancel,
// list input items) can be forwarded to the same provider.
//
// It is routing state, not content: nothing about the request or the response
// is kept, only the id the upstream minted and the provider row it came from.
// Tokamak forwards the Responses dialect byte-for-byte; the provider holds the
// state the dialect implies (previous_response_id, stored responses), and this
// index is the one fact core needs to route a follow-up to the right place.
package responseroute

import (
	"context"
	"time"
)

// Route is one remembered response id.
type Route struct {
	ResponseID     string
	ProviderID     uint
	UserID         uint
	OrganizationID *uint
	// ModelPublicID is the catalog model that produced the response (migration
	// the schema); empty on routes recorded before it. `tokamak/auto` keeps a
	// continuation on it.
	ModelPublicID string
	// OrgCredentialID is the organization's own key that minted the response
	// (bring your own key); ProviderID is then 0. The object
	// lives in that organization's upstream account, so follow-ups go there.
	OrgCredentialID *int64
	CreatedAt       time.Time
}

// Repository stores and resolves routes. A route is keyed by (response id,
// user): ids are minted by providers, not by core, so two providers — or two
// accounts on one provider — may legitimately hand out the same id, and one
// caller's route must never shadow another's.
type Repository interface {
	// Save records a route. Saving the same (id, user) twice is a no-op.
	Save(ctx context.Context, r Route) error
	// Find returns (nil, nil) when the caller has no route for the id.
	Find(ctx context.Context, responseID string, userID uint) (*Route, error)
	// Prune deletes routes created before the instant and reports how many. A
	// provider keeps a stored response for a bounded time (OpenAI: 30 days), so
	// routes older than that only ever resolve to the provider's own 404.
	Prune(ctx context.Context, before time.Time) (int64, error)
}
