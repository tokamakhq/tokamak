package model

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
)

// DiscoveredModel is one upstream model a provider's sync listed. It is
// never routable: an administrator maps it to an offering or ignores it.
type DiscoveredModel struct {
	ID              uint
	ProviderID      uint
	UpstreamModelID string
	// Raw is the upstream's own description of the model, capped at
	// MaxDiscoveredRawBytes (see CapDiscoveredRaw).
	Raw            json.RawMessage
	ReportedPrice  *Pricing
	ReportedLimits *TokenLimits
	// SuggestedModelPublicID is NormalizeModelKey of the upstream id: a
	// suggestion for the admin, never a mapping.
	SuggestedModelPublicID *string
	// ProviderModelID is the offering the row is mapped to, once mapped.
	ProviderModelID *uint
	FirstSeenAt     time.Time
	LastSeenAt      time.Time
	IgnoredAt       *time.Time
	// AcknowledgedCostVersionID is the synced cost version an admin last
	// decided on, so the same price change is not shown again.
	AcknowledgedCostVersionID *uint
}

// InboxView is one of the three Discovery inbox queries.
type InboxView string

const (
	// InboxViewNew lists rows that are neither mapped nor ignored.
	InboxViewNew InboxView = "new"
	// InboxViewPriceChanged lists mapped rows whose newest synced cost
	// version differs from the cost in effect and is not yet acknowledged.
	InboxViewPriceChanged InboxView = "price_changed"
	// InboxViewGone lists mapped rows whose offering missed two or more full
	// syncs in a row.
	InboxViewGone InboxView = "gone"
)

// Valid reports whether v is one of the three views.
func (v InboxView) Valid() bool {
	return v == InboxViewNew || v == InboxViewPriceChanged || v == InboxViewGone
}

// GoneAfterMissedSyncs is the missed_syncs count at which a mapped row shows
// in InboxViewGone.
const GoneAfterMissedSyncs = 2

// InboxRow is a discovered row with what the inbox shows next to it. The
// offering and cost fields are set only for a mapped row.
type InboxRow struct {
	DiscoveredModel
	// MissedSyncs and PausedAt are the mapped offering's.
	MissedSyncs int
	PausedAt    *time.Time
	// EffectiveCost is the cost in effect for the mapped offering; nil when
	// it has none.
	EffectiveCost *CostVersion
	// NewestSyncedCost is the newest synced cost version of the mapped
	// offering; nil when sync never reported one.
	NewestSyncedCost *CostVersion
}

// DiscoveryRepository stores discovered upstream models.
type DiscoveryRepository interface {
	// Upsert inserts new rows and, for existing (provider, upstream id) rows,
	// refreshes raw, reported price and limits, the suggestion and
	// last_seen_at. It never changes first_seen_at or an admin's mapping,
	// ignore or acknowledgement. An oversized or invalid raw payload is
	// replaced (CapDiscoveredRaw); it never fails the batch.
	Upsert(ctx context.Context, rows []DiscoveredModel) error
	ListByProvider(ctx context.Context, providerID uint) ([]DiscoveredModel, error)
	// ListSightings returns the provider's rows that are evidence a sync saw
	// one of the offerings q names: a row mapped to one of q.OfferingIDs,
	// a row with one of q.UpstreamIDs, or a row suggesting one of
	// q.ModelKeys. Only ProviderModelID, UpstreamModelID,
	// SuggestedModelPublicID and LastSeenAt are read.
	ListSightings(ctx context.Context, providerID uint, q SightingQuery) ([]DiscoveredModel, error)
	// FindByID returns one row; a missing row is a not-found error.
	FindByID(ctx context.Context, id uint) (*DiscoveredModel, error)
	// ListView returns one inbox view, for one provider or (nil) all.
	ListView(ctx context.Context, view InboxView, providerID *uint) ([]InboxRow, error)
	// SetMapped maps the row only while it is unmapped (an ignored row may
	// be mapped), and reports whether it did, so two concurrent maps of one
	// row never both win. A missing row is a not-found error.
	SetMapped(ctx context.Context, id, providerModelID uint) (bool, error)
	// MapIfOpen maps the row only while it is neither mapped nor ignored, and
	// reports whether it did, so sync never overwrites an admin's map or
	// ignore made after it read the row.
	MapIfOpen(ctx context.Context, id, providerModelID uint) (bool, error)
	// UnmapOffering clears the mapping of every row mapped to the offering,
	// so a row for an upstream id the offering no longer forwards shows as
	// new or gone rather than as the offering.
	UnmapOffering(ctx context.Context, providerModelID uint) error
	// SetIgnored marks the row ignored with one conditional UPDATE (WHERE
	// ignored_at IS NULL). It reports false, with no error, when the row was
	// already ignored: the first ignore's timestamp is kept. A missing row is
	// a not-found error.
	SetIgnored(ctx context.Context, id uint) (bool, error)
	SetAcknowledgedCost(ctx context.Context, id, costVersionID uint) error
}

// SightingQuery names the offerings whose sightings a sync rechecks under a
// model's lock (DiscoveryRepository.ListSightings): their ids, upstream ids
// and model keys.
type SightingQuery struct {
	OfferingIDs []uint
	UpstreamIDs []string
	ModelKeys   []string
}

// Empty reports whether q names no offering.
func (q SightingQuery) Empty() bool {
	return len(q.OfferingIDs) == 0 && len(q.UpstreamIDs) == 0 && len(q.ModelKeys) == 0
}

// MaxDiscoveredRawBytes is the largest raw payload a discovered row keeps,
// measured as PostgreSQL stores jsonb before compression.
const MaxDiscoveredRawBytes = 65536

// CapDiscoveredRaw returns the payload to store for a raw upstream
// description, given the size PostgreSQL measures for it (storedSize; pass
// len(raw) when unknown). An empty payload becomes {}. An invalid or oversized
// one becomes {"invalid_json": true, "bytes": N} or {"truncated": true,
// "bytes": N}, where N is the original length, and is logged once.
func CapDiscoveredRaw(providerID uint, upstreamModelID string, raw json.RawMessage, storedSize int) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	if !json.Valid(raw) {
		log.Warn().Uint("provider_id", providerID).Str("upstream_model_id", upstreamModelID).Int("bytes", len(raw)).
			Msg("model discovery: raw payload is not valid JSON; stored a marker instead")
		return json.RawMessage(fmt.Sprintf(`{"invalid_json":true,"bytes":%d}`, len(raw)))
	}
	if len(raw) > MaxDiscoveredRawBytes || storedSize > MaxDiscoveredRawBytes {
		log.Warn().Uint("provider_id", providerID).Str("upstream_model_id", upstreamModelID).
			Int("bytes", len(raw)).Int("stored_bytes", storedSize).
			Msg("model discovery: raw payload over the size cap; stored a marker instead")
		return json.RawMessage(fmt.Sprintf(`{"truncated":true,"bytes":%d}`, len(raw)))
	}
	return raw
}
