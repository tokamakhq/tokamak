package creditgate

import (
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
)

// ── Small adapters the producers share ──────────────────────────────────────
//
// They live here rather than being inlined at five call sites because each one
// encodes a rule that is easy to get subtly wrong, and getting it wrong in one
// producer and not the others is exactly the drift the single gate exists to
// prevent.

// OptionalTokens turns a handler's "0 means unset" token count into the gate's
// explicit optional.
//
// The distinction is load-bearing: nil means the CALLER declared no limit, and the
// ceiling calculator then injects the documented per-dialect default (4096) or
// clamps to the catalog's max_completion_tokens. Zero passed as a VALUE would be a
// declared limit of zero, which bounds nothing and would be refused 422.
func OptionalTokens(v int) *int64 {
	if v <= 0 {
		return nil
	}
	out := int64(v)
	return &out
}

// OptionalTokensPtr is OptionalTokens for a handler that already holds a pointer
// (the Responses dialect's *int fields).
func OptionalTokensPtr(v *int) *int64 {
	if v == nil {
		return nil
	}
	return OptionalTokens(*v)
}

// CatalogOf builds the priced shape from the rows a producer has already
// resolved, so the gate does not repeat a lookup the handler just did.
//
// THE TOKEN LIMITS COME FROM BOTH ROWS, and the precedence matters. The
// provider-model's own TokenLimits is an explicit per-provider override
// ("override provider top caps", per its field comment) and wins; the model
// catalog's ContextLength is the vendor-level fact and fills in what the override
// does not state. Reading only the catalog would ignore a provider that permits
// less, and reading only the override would leave the prompt side unbounded for
// every provider that does not set one.
//
// A nil return means "the gate should look it up itself", which is what the
// Responses streaming path needs: it gates before any provider is selected.
func CatalogOf(pm *domainmodel.ProviderModel, catalog *domainmodel.ModelCatalog) *pricing.Catalog {
	if pm == nil {
		return nil
	}
	out := pricing.Catalog{Lines: pm.Pricing.Lines}
	if pm.TokenLimits != nil {
		out.MaxCompletionTokens = int64(pm.TokenLimits.MaxCompletionTokens)
		out.ContextLength = int64(pm.TokenLimits.ContextLength)
	}
	if out.ContextLength == 0 && catalog != nil && catalog.ContextLength != nil {
		out.ContextLength = int64(*catalog.ContextLength)
	}
	if !out.Priced() {
		// An unpriced row is not a catalog. Returning it would short-circuit the
		// gate's own lookup with an empty answer and refuse the request 422, when the
		// lookup might well have found a priced row for another provider.
		return nil
	}
	return &out
}

// OfferingPrices are the serving offering's prices from the offering
// versions (PRICE_SOURCE shadow or offerings): the sell catalog, one
// catalog per offering the router may pick (the hold covers the dearest),
// and the versions they came from.
type OfferingPrices struct {
	// Authoritative is PRICE_SOURCE=offerings: these prices admit and
	// settle the request. Otherwise they are only compared.
	Authoritative bool
	// Catalog is the serving offering's sell price with the row's limits;
	// no lines when the offering has no sell price.
	Catalog pricing.Catalog
	// Holds are the sell prices of the offerings the router may pick, each
	// with its own token limits: the hold is the highest ceiling over them,
	// whatever the serving price (a free serving offering included). A
	// candidate with no sell price is left out: it cannot be rated, and
	// admission refuses it if it serves.
	Holds []pricing.Catalog
	Ref   billingceiling.PriceRef
	// Prospective is, under PRICE_SOURCE=shadow, the sell price (with its
	// own limits) of the offering offerings would serve, which the shadow
	// hold is quoted at; no lines when offerings would serve none priced.
	// Catalog and Ref stay the served offering's own, for the settlement
	// comparison. Nil: the served offering is the prospective one.
	Prospective *pricing.Catalog
	// ProducerChanged is, under PRICE_SOURCE=shadow, set when Catalog and
	// Ref are not the versions of the upstream that served the request (a
	// remap, rebinding or removal its cached row did not see): the
	// settlement comparison counts unavailable.
	ProducerChanged bool
}

// OfferingPricesOf builds the gate's offering prices from a row the price
// source selected (domain/pricesource), nil when it carries none (legacy
// mode, or a synthetic row such as an organization key's).
func OfferingPricesOf(pm *domainmodel.ProviderModel) *OfferingPrices {
	if pm == nil || pm.Offering == nil {
		return nil
	}
	o := pm.Offering
	out := &OfferingPrices{
		Authoritative: o.Authoritative,
		Catalog:       limitsOf(pm.TokenLimits),
		Ref: billingceiling.PriceRef{
			OfferingID: pm.ID, SellVersionID: o.SellVersionID, SellOverride: o.SellOverride,
			CostVersionID: o.CostVersionID,
		},
	}
	if o.SellPriced {
		out.Catalog.Lines = o.Sell.Lines
	}
	for _, h := range o.Holds {
		if !h.SellPriced {
			continue
		}
		hold := limitsOf(h.TokenLimits)
		hold.Lines = h.Sell.Lines
		out.Holds = append(out.Holds, hold)
	}
	if !o.Authoritative {
		route := pricing.Catalog{}
		if r := o.Route; r != nil {
			route = limitsOf(r.TokenLimits)
			if r.SellPriced {
				route.Lines = r.Sell.Lines
			}
		}
		out.Prospective = &route
		out.ProducerChanged = o.ProducerChanged
	}
	return out
}

// limitsOf is a catalog carrying only an offering's own token limits.
func limitsOf(tl *domainmodel.TokenLimits) pricing.Catalog {
	out := pricing.Catalog{}
	if tl != nil {
		out.MaxCompletionTokens = int64(tl.MaxCompletionTokens)
		out.ContextLength = int64(tl.ContextLength)
	}
	return out
}

// observeShadowSettle counts the shadow comparison of the settled charge:
// the observed usage rated at the snapshot the request was admitted at
// (rated, used) against the offering snapshot (compared only). A fallback
// that served the request has its own snapshot, which the shadow did not
// price: it is counted unavailable, never skipped.
func observeShadowSettle(t Ticket, obs billingceiling.Observed, rated decimal.Decimal) {
	if !t.shadow {
		return
	}
	if len(t.servedSnapshot) > 0 || t.shadowProducerChanged {
		observeShadowSettleUnavailable(t)
		return
	}
	if len(t.shadowSnapshot) == 0 {
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageSettle, inferencemetrics.PriceResultOfferingUnpriced)
		return
	}
	shadow, err := billingceiling.RateFromSnapshot(t.shadowSnapshot, obs)
	if err != nil {
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageSettle, inferencemetrics.PriceResultError)
		return
	}
	inferencemetrics.ObservePriceShadowAmounts(inferencemetrics.PriceStageSettle, rated, shadow)
}

// observeShadowBypass is the settle comparison of a bypassed ticket (billing
// off, an exempt or unenrolled request), which has no rating snapshot of its
// own: the observed usage rated at the legacy snapshot admission compared
// (shadowLegacySnapshot) against the offering one. No usage, or no legacy
// snapshot, is unavailable. It only counts: a bypass is never charged.
func observeShadowBypass(t Ticket, obs SettleOutcome) {
	if !t.shadow {
		return
	}
	if !obs.UsageKnown || len(t.shadowLegacySnapshot) == 0 {
		observeShadowSettleUnavailable(t)
		return
	}
	observed := t.dialect.RatedUsage(observedOf(obs))
	legacy, err := billingceiling.RateFromSnapshot(t.shadowLegacySnapshot, observed)
	if err != nil {
		observeShadowSettleUnavailable(t)
		return
	}
	observeShadowSettle(t, observed, legacy)
}

// observeShadowSettleUnavailable counts a shadowed settlement the legacy
// side cannot rate (no usable snapshot, or a fallback's): an explicit
// unavailable, not silence.
func observeShadowSettleUnavailable(t Ticket) {
	if t.shadow {
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageSettle, inferencemetrics.PriceResultUnavailable)
	}
}
