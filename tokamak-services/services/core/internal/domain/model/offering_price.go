package model

import (
	"context"
	"errors"
	"time"
)

// CostSource says where an offering's cost version came from.
type CostSource string

const (
	// CostSourceLegacy is a cost copied from provider_models.pricing, by the
	// backfill or by a sell-price write before costs are edited separately.
	CostSourceLegacy CostSource = "legacy"
	// CostSourceSynced is the upstream price native sync reported.
	CostSourceSynced CostSource = "synced"
	// CostSourceManual is a cost an administrator set.
	CostSourceManual CostSource = "manual"
)

// Valid reports whether s is one of the three cost sources.
func (s CostSource) Valid() bool {
	return s == CostSourceLegacy || s == CostSourceSynced || s == CostSourceManual
}

// CostVersion is one version of what an offering costs to serve. Versions are
// append-only: at most one is open (SupersededAt nil) per offering and source.
// The cost in effect is the open manual version if there is one, otherwise
// the open synced version, otherwise the open legacy version.
type CostVersion struct {
	ID              uint
	ProviderModelID uint
	Price           Pricing
	Source          CostSource
	EffectiveFrom   time.Time
	SupersededAt    *time.Time
	// CreatedBy is the administrator's user id; nil means the system.
	CreatedBy *uint
	Reason    string
}

// SellPriceVersion is one version of what customers pay. A nil
// ProviderModelID is the model's default; a value is that offering's
// override. At most one version is open per model and offering-or-default.
type SellPriceVersion struct {
	ID              uint
	ModelCatalogID  uint
	ProviderModelID *uint
	Price           Pricing
	EffectiveFrom   time.Time
	SupersededAt    *time.Time
	CreatedBy       *uint
	Reason          string
}

// ErrNoOpenVersion is wrapped by CloseCost and CloseSell when there is no open
// version to close, so a caller can answer "nothing to close" (409) rather
// than a server error.
var ErrNoOpenVersion = errors.New("no open price version")

// ErrPriceVersionConflict is wrapped when another writer changed the same
// key's versions first (an open version it inserted, or a version it closed,
// that this write's snapshot did not see). Nothing was written; the caller
// may retry with a fresh read.
var ErrPriceVersionConflict = errors.New("price version changed concurrently")

// ErrPriceVersionIsolation is wrapped when an append or close is asked to
// run in a caller's transaction that is not READ COMMITTED. Nothing was
// written: an older snapshot could miss a version another writer appended
// and closed, and commit an overlapping one.
var ErrPriceVersionIsolation = errors.New("price versions need a READ COMMITTED transaction")

// OfferingPriceRepository stores cost and sell-price versions. It writes only
// these two tables; the caller keeps provider_models.pricing in step.
//
// Every append and close runs at READ COMMITTED: a transaction it starts is,
// and a caller's transaction at another level is refused with
// ErrPriceVersionIsolation before anything is written. Lock order, the same
// for every writer of the two tables: the caller's model and offering row
// locks; then the parent rows the version references (the model, then the
// offering), FOR KEY SHARE; then the key's advisory lock. A caller never
// takes a model or offering row lock after an append or close in the same
// transaction.
type OfferingPriceRepository interface {
	// AppendCost closes the open version with the same offering and source
	// and inserts v, in the caller's transaction (or its own). A zero
	// EffectiveFrom means now. v may not start before any earlier version of
	// the key starts or ends. It wraps ErrPriceVersionConflict when a
	// concurrent writer of the key wins.
	AppendCost(ctx context.Context, v CostVersion) (CostVersion, error)
	// CloseCost closes the open version for the offering and source. It wraps
	// ErrNoOpenVersion when there is none. by and reason are not stored on the
	// version (it keeps its creator's); they are logged with the close.
	CloseCost(ctx context.Context, providerModelID uint, source CostSource, by *uint, reason string) error
	// OpenCosts returns the open versions per offering id, at most one per
	// source. Offerings with none are absent.
	OpenCosts(ctx context.Context, providerModelIDs []uint) (map[uint][]CostVersion, error)
	// CostHistory returns every version for the offering, newest first.
	CostHistory(ctx context.Context, providerModelID uint) ([]CostVersion, error)

	// AppendSell closes the open version with the same model and
	// offering-or-default and inserts v, in the caller's transaction (or its
	// own). A zero EffectiveFrom means now.
	AppendSell(ctx context.Context, v SellPriceVersion) (SellPriceVersion, error)
	// CloseSell closes the open version for the model and offering (nil: the
	// default). It wraps ErrNoOpenVersion when there is none.
	CloseSell(ctx context.Context, modelCatalogID uint, providerModelID *uint, by *uint, reason string) error
	// OpenSells returns the open versions per model id: the default and every
	// override. Models with none are absent.
	OpenSells(ctx context.Context, modelCatalogIDs []uint) (map[uint][]SellPriceVersion, error)
	// SellHistory returns every version for the model, newest first.
	SellHistory(ctx context.Context, modelCatalogID uint) ([]SellPriceVersion, error)
}
