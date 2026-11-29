// Package catalogadmin is the administration of models, their provider
// offerings, sell prices, costs and the discovery inbox. Every write
// runs in one transaction and, only once it commits, clears the resolution
// and pricing caches and writes an audit entry.
package catalogadmin

import (
	"context"

	domainmodel "tokamak/core/internal/domain/model"
)

// Repos are the repositories a unit of work writes through. Inside
// UnitOfWork.Do they act in the transaction the context carries.
type Repos struct {
	Offerings domainmodel.ProviderModelRepository
	Prices    domainmodel.OfferingPriceRepository
	Discovery domainmodel.DiscoveryRepository
	Catalogs  domainmodel.ModelCatalogRepository
}

// UnitOfWork runs fn in one transaction. fn must use the context it is
// given, which carries the transaction; an error from fn rolls it back.
type UnitOfWork interface {
	Do(ctx context.Context, fn func(ctx context.Context, r Repos) error) error
}

// Entry is one audit record.
type Entry struct {
	ActorID    string
	Action     string
	Resource   string
	ResourceID string
	Payload    any
}

// AuditSink records admin actions. It is best-effort: a failed write is
// logged by the sink and never undoes the change.
type AuditSink interface {
	Log(ctx context.Context, e Entry)
}

// Invalidate clears the pricing caches (the pricing invalidation hook).
type Invalidate func()

// ProviderReader reads providers by id. A deleted provider is absent.
type ProviderReader interface {
	GetByIDs(ctx context.Context, ids []uint) (map[uint]*domainmodel.Provider, error)
	// ActiveForShare reads whether each provider is active, locking the rows
	// FOR SHARE for the caller's transaction.
	ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error)
}

// AliasResolver reports whether a string is a model alias.
type AliasResolver interface {
	Resolve(ctx context.Context, requested string) (string, bool, error)
}
