package billing

import (
	"context"
	"strconv"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// Dispute discovery (multi-provider plan §5.7)
// ─────────────────────────────────────────────────────────────────────────────
//
// A dispute whose OPENING webhook never arrived has no row in deposit_disputes
// to re-read, and a SUCCEEDED deposit is not in the nonterminal sweep — so
// nothing local can find it. A provider that can list disputes by update time
// (`Capabilities().DisputeListingByTime`) closes that gap with a closed-window
// pass run under the full-sweep lease. The window shrinks when a pass cannot
// finish it and grows back when it can; the watermark moves ONLY after a whole
// window was listed and every item settled.

const (
	// DisputeDiscoveryOverlap is re-listed on every pass so an item whose
	// `updated_at` landed just before the watermark is seen again. Every item is
	// idempotent, so seeing one twice costs nothing.
	DisputeDiscoveryOverlap = 24 * time.Hour
	// DisputeDiscoveryWindowStart is the initial and maximum window.
	DisputeDiscoveryWindowStart = 7 * 24 * time.Hour
	// DisputeDiscoveryWindowFloor is the smallest window. A floor window that still
	// exceeds a pass's page budget is an incident, not a loop.
	DisputeDiscoveryWindowFloor = time.Hour
)

// DiscoveredDispute is one item of a closed-window listing: the dispute's facts
// as the provider states them, and when the provider last updated it.
type DiscoveredDispute struct {
	Facts     ProviderDisputeFacts
	UpdatedAt time.Time
}

// DisputeDiscovery is what one closed-window listing produced.
type DisputeDiscovery struct {
	Disputes []DiscoveredDispute
	// Complete is true when the window was listed to its end within the pass's
	// page budget. False means the caller must NOT advance its watermark: the
	// window has items nobody saw.
	Complete bool
	Pages    int
}

// DisputeDiscoverer is the optional adapter surface behind
// `Capabilities().DisputeListingByTime`. An adapter that declares the capability
// and lacks the method is a wiring error the pass logs and skips.
type DisputeDiscoverer interface {
	// DiscoverDisputes lists every dispute updated inside [from, to], paging to
	// the pass's budget. It assumes nothing about item order.
	DiscoverDisputes(ctx context.Context, from, to time.Time) (DisputeDiscovery, error)
}

// DisputeDiscoveryWatermark is one provider's row in
// dispute_discovery_watermarks. UpdatedAt is how far discovery has completely
// listed; Window is the current closed window (the halving rule's state);
// AdvancedAt is when UpdatedAt last moved, which is what the stuck alert reads.
type DisputeDiscoveryWatermark struct {
	Provider   ProviderName
	UpdatedAt  time.Time
	Window     time.Duration
	AdvancedAt *time.Time
}

// DisputeDiscoveryStore persists the watermark. It is discovered on the deposit
// store like the other optional ports; a store without it disables the pass.
type DisputeDiscoveryStore interface {
	ReadDisputeDiscoveryWatermark(ctx context.Context, provider ProviderName) (DisputeDiscoveryWatermark, bool, error)
	// PutDisputeDiscoveryWatermark upserts the row in its own transaction. The
	// caller advances UpdatedAt only after every item of the window settled.
	PutDisputeDiscoveryWatermark(ctx context.Context, wm DisputeDiscoveryWatermark) error
}

// EventTypeDisputeDiscovered is the inbox event type of a dispute the discovery
// pass listed and could not attribute. It is Tokamak's own type, not a
// provider's: the drain classifies it itself (Kind dispute, the ids below) and
// then does exactly what it does for a provider's dispute event — re-reads the
// dispute through the event's adapter and attributes it. The payload is
// [DisputeDiscoveredPayload]; nothing in it is trusted.
const EventTypeDisputeDiscovered = "tokamak.dispute.discovered"

// DisputeDiscoveredPayload is the stored body of an EventTypeDisputeDiscovered
// event: the ids the drain resolves through, and when the provider updated it.
type DisputeDiscoveredPayload struct {
	DisputeID       string    `json:"dispute_id"`
	PaymentIntentID string    `json:"payment_intent_id,omitempty"`
	ChargeID        string    `json:"charge_id,omitempty"`
	Status          string    `json:"status,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
	Source          string    `json:"source"`
}

// DisputeDiscoveryEventID is the inbox key a discovered dispute that resolves to
// no deposit is recorded under: the bare id `discovery:<dispute id>:<updated_at
// unix ms>` qualified by [ProviderKey] exactly as every other inbox key is
// (MP-3) — bare for Stripe, `<provider>:` otherwise. It appears in the ops
// stuck list and is replayable, the same disposition B4a gives an
// unattributable withdrawal.
func DisputeDiscoveryEventID(provider ProviderName, disputeID string, updatedAt time.Time) string {
	return ProviderKey(provider, "discovery:"+disputeID+":"+strconv.FormatInt(updatedAt.UnixMilli(), 10))
}

// ─────────────────────────────────────────────────────────────────────────────
// Operator candidates (plan §5.5 / §8)
// ─────────────────────────────────────────────────────────────────────────────

// ReconcileCandidate is the provider object an operator FOUND during review of
// a parked, object-less deposit: a hosted session for a provider that has them,
// or a payment intent for one that does not. At most one is set. Neither is
// trusted — each is re-read through this deployment's credential and must carry
// the deposit's product binding before anything is written.
type ReconcileCandidate struct {
	SessionID       string
	PaymentIntentID string
}

// Empty reports whether the operator offered nothing.
func (c ReconcileCandidate) Empty() bool { return c.SessionID == "" && c.PaymentIntentID == "" }

// BindProviderCustomerCommand is the operator's answer to a PARKED customer
// binding (plan §5.5): the provider customer id found at the provider for a
// wallet whose create ended ambiguously past the retry budget. The service
// verifies the id through the adapter's own lookup before the store binds it.
type BindProviderCustomerCommand struct {
	SubjectID  string
	Provider   ProviderName
	CustomerID string
	Actor      string
	OnBehalfOf string
	Reason     string
	Now        time.Time
}

// ProviderCustomerBinder is the store half of the verb.
type ProviderCustomerBinder interface {
	// BindParkedProviderCustomer moves a `parked` row to `bound` with the supplied
	// id and writes the audit row in the same transaction. A row that is not
	// parked is refused: a `creating` row recovers on its own and a `bound` one
	// is write-once.
	BindParkedProviderCustomer(ctx context.Context, cmd BindProviderCustomerCommand) error
}
