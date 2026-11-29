package offeringprice

import (
	"context"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
)

// PreviewWindow is how far back a price preview re-rates usage.
const PreviewWindow = 30 * 24 * time.Hour

// UsageRow is one recorded request a price preview re-rates.
type UsageRow struct {
	// ChosenOfferingID is the offering the routing decision chose; nil when
	// the row has no decision and was matched by model and provider instead.
	ChosenOfferingID *uint
	// ProviderID is the provider a decision-less row was matched by.
	ProviderID *uint
	// ModelKey is the model a decision-less row was recorded under: the
	// routing key of the fallback pair it matched.
	ModelKey string
	// AmbiguousProvider marks a decision-less row whose provider display
	// name more than one provider serving its key carries, so the provider
	// that served it is unknown.
	AmbiguousProvider bool
	OrganizationID    *int64
	// Source is the row's token_usage.source: what recorded it, and so the
	// billing dialect settlement rated it under (UsageDialect).
	Source string
	// UsageReported is the row's token_usage.usage_reported: false when the
	// upstream reported no usage (an upstream failure), which settlement
	// does not rate; nil on a row recorded before the column.
	UsageReported *bool

	PromptTokens       int64
	CompletionTokens   int64
	CacheReadTokens    int64
	CacheWriteTokens   int64
	CacheWrite1hTokens int64

	// RecordedUSD is the row's estimated_cost_usd. It is the customer charge
	// only when Settled; otherwise it is an analytics estimate that may never
	// be charged (billing bypassed or not enabled, a shadow or free
	// settlement, a settlement still pending).
	RecordedUSD decimal.Decimal
	// Settled reports that the settle transaction sealed the row
	// (token_usage.settled_at), so RecordedUSD is its settled charge.
	Settled bool
}

// FallbackKey is one (provider, model key) pair whose decision-less usage
// rows a preview reads: the provider and the routing key of an affected
// offering. An offering's key can differ from its model's public id, so each
// offering contributes its own.
type FallbackKey struct {
	ProviderID uint
	ModelKey   string
}

// UsageReader reads the usage a preview re-rates: rows whose routing
// decision chose one of the offerings, plus decision-less rows recorded
// under one of the fallback pairs' model keys by that pair's provider.
type UsageReader interface {
	UsageForOfferings(ctx context.Context, offeringIDs []uint, fallbacks []FallbackKey, since time.Time) ([]UsageRow, error)
}

// PreviewOffering is one offering of the model. Preview takes every offering
// of the model, not only the affected ones, so it can tell whether a
// decision-less row of a provider has one price to re-rate at.
type PreviewOffering struct {
	OfferingID uint
	ProviderID uint
	// ModelKey is the offering's routing key (provider_models.model_public_id),
	// the model a decision-less usage row of it was recorded under.
	ModelKey string
	// Old is the sell price in effect (no lines when not priced); New the
	// proposed one, equal to Old for an offering the change leaves alone.
	Old domainmodel.Pricing
	New domainmodel.Pricing
	// Unaffected marks an offering the proposed price does not apply to. Its
	// usage is not re-rated; it only decides whether its provider's
	// decision-less rows under its key are ambiguous.
	Unaffected bool
}

// PreviewResult compares the window's usage at the old and the new price.
type PreviewResult struct {
	Since time.Time
	Rows  int
	// ChargedTotal sums the settled charges of the rated rows that carry
	// one (Settled), SettledRows of them; EstimatedTotal sums the
	// estimated_cost_usd of the others, an analytics estimate, never a
	// charge.
	ChargedTotal   decimal.Decimal
	SettledRows    int
	EstimatedTotal decimal.Decimal
	OldTotal       decimal.Decimal
	NewTotal       decimal.Decimal
	Difference     decimal.Decimal
	Organizations  int
	// FallbackRows were matched by model and provider, not by a routing
	// decision; FallbackShare is their share of Rows.
	FallbackRows  int
	FallbackShare float64
	// AmbiguousFallbackRows have no routing decision and either a provider
	// serving their model key through several offerings, affected or not,
	// at different old or new prices, or a provider display name that
	// several providers serving the key share, so no one price applies.
	// They are left out of Rows and every total.
	AmbiguousFallbackRows int
	// VoiceRows are Realtime turns and speech requests (VoiceTurnSource).
	// Their token columns hold text, audio and image tokens summed, and the
	// split by class is not stored, so they cannot be re-rated at either
	// price: they are left out of Rows and every total.
	VoiceRows int
	// UnrateableRows are rows the rater refuses at the old or the new price
	// (billingceiling.RateLines fails on their stored counts, e.g. more 1h
	// cache writes than cache writes). They are left out of Rows and every
	// total instead of failing the preview.
	UnrateableRows int
	// UnreportedRows are rows recorded with usage_reported = false: the
	// upstream reported no usage, so settlement rated nothing and their
	// zero token counts are no measurement. They are left out of Rows and
	// every total.
	UnreportedRows int
	// UnknownDialectRows are rows whose source names no billing dialect
	// (UsageDialect), so which of their counts settlement rated cannot be
	// recovered. They are left out of Rows and every total.
	UnknownDialectRows int
	// UnratedUnits are the units the affected offerings' old or new prices
	// charge that stored usage cannot reconstruct (images, web searches,
	// reasoning units, voice classes). Re-rating counts them as zero, so the
	// totals leave out whatever those units cost.
	UnratedUnits []domainmodel.PriceUnit
}

// VoiceTurnSource reports whether a usage row's source is a Realtime turn
// ("realtime") or a speech request ("speech"), the sources the Realtime
// meter records. Those rows store each token column as the sum over text,
// audio and image, which settlement rated per class.
func VoiceTurnSource(source string) bool {
	return source == "realtime" || source == "speech"
}

// UsageDialect is the billing dialect settlement rated a usage row under,
// recovered from the row's source, the one column that records which
// endpoint served it. Each source is written by one handler:
//
//	"proxy", ""                    chat, messages, responses (text dialects,
//	                               which rate every token count alike; ""
//	                               is a row from before the column default)
//	"passthrough"                  a byte-for-byte forward
//	"image"                        the Images API (handlers/image)
//	"transcription"                an HTTP transcription (handlers/audio)
//	"realtime_transcribe"          a realtime transcribed item
//	"web_search", "web_fetch"      POST /v1/web_search, /v1/web_fetch
//
// Realtime turns and speech (VoiceTurnSource) are not here: their token
// columns cannot be re-rated at all. Any other source reports false: its
// dialect, and so which counts settlement charged, is unknown.
func UsageDialect(source string) (billingceiling.Dialect, bool) {
	switch source {
	case "proxy", "":
		return billingceiling.DialectOpenAIChat, true
	case "passthrough":
		return billingceiling.DialectPassthrough, true
	case "image":
		return billingceiling.DialectImages, true
	case "transcription", "realtime_transcribe":
		return billingceiling.DialectTranscription, true
	case "web_search", "web_fetch":
		return billingceiling.DialectWebTools, true
	}
	return "", false
}

// reconstructable are the units a usage row carries enough to re-rate: its
// token counts and, one per row, the request itself.
var reconstructable = map[domainmodel.PriceUnit]bool{
	domainmodel.Per1KPromptTokens:          true,
	domainmodel.Per1KCompletionTokens:      true,
	domainmodel.Per1KCacheReadTokens:       true,
	domainmodel.Per1KCacheCreationTokens:   true,
	domainmodel.Per1KCacheCreation1hTokens: true,
	domainmodel.PerRequest:                 true,
}

// unratedUnits lists, sorted, the units the affected offerings price that
// usage cannot reconstruct.
func unratedUnits(offerings []PreviewOffering) []domainmodel.PriceUnit {
	seen := map[domainmodel.PriceUnit]bool{}
	out := []domainmodel.PriceUnit{}
	for _, o := range offerings {
		if o.Unaffected {
			continue
		}
		for _, lines := range [][]domainmodel.PriceLine{o.Old.Lines, o.New.Lines} {
			for _, l := range lines {
				if !reconstructable[l.Unit] && !seen[l.Unit] {
					seen[l.Unit] = true
					out = append(out, l.Unit)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Previewer re-rates recent usage at a proposed sell price.
type Previewer struct {
	usage UsageReader
	now   func() time.Time
}

// NewPreviewer returns a previewer reading the given usage.
func NewPreviewer(usage UsageReader) *Previewer {
	return &Previewer{usage: usage, now: time.Now}
}

// Preview re-rates the last PreviewWindow of usage served by the affected
// offerings, once at each offering's old price and once at its new one, with
// the rater settlement uses. Each row counts as one request; units usage
// cannot reconstruct are reported in UnratedUnits, Realtime and speech
// rows, whose tokens are not split by class, in VoiceRows, rows without
// reported usage in UnreportedRows, rows whose billing dialect is unknown in
// UnknownDialectRows, and rows the rater refuses in UnrateableRows. Each row
// is rated on the counts settlement rates under its dialect (RatedUsage). offerings is every offering of the model; the
// ones marked Unaffected only decide ambiguity.
func (p *Previewer) Preview(ctx context.Context, offerings []PreviewOffering) (PreviewResult, error) {
	since := p.now().UTC().Add(-PreviewWindow)
	res := PreviewResult{Since: since, UnratedUnits: unratedUnits(offerings)}
	// A (provider, routing key) pair is ambiguous when two of its offerings
	// differ in old or new price: its decision-less rows have no one price,
	// whichever offering is being previewed. A decision-less row records the
	// key it was requested under, so offerings of one provider under other
	// keys do not make it ambiguous.
	first := map[FallbackKey]PreviewOffering{}
	ambiguous := map[FallbackKey]bool{}
	for _, o := range offerings {
		k := FallbackKey{ProviderID: o.ProviderID, ModelKey: o.ModelKey}
		f, seen := first[k]
		if !seen {
			first[k] = o
		} else if !samePrices(f, o) {
			ambiguous[k] = true
		}
	}
	byOffering := map[uint]PreviewOffering{}
	byPair := map[FallbackKey]PreviewOffering{}
	offeringIDs := make([]uint, 0, len(offerings))
	fallbacks := make([]FallbackKey, 0, len(offerings))
	seenFallback := map[FallbackKey]bool{}
	for _, o := range offerings {
		if o.Unaffected {
			continue
		}
		byOffering[o.OfferingID] = o
		offeringIDs = append(offeringIDs, o.OfferingID)
		if k := (FallbackKey{ProviderID: o.ProviderID, ModelKey: o.ModelKey}); !seenFallback[k] {
			seenFallback[k] = true
			byPair[k] = o
			fallbacks = append(fallbacks, k)
		}
	}
	if len(offeringIDs) == 0 {
		return res, nil
	}
	rows, err := p.usage.UsageForOfferings(ctx, offeringIDs, fallbacks, since)
	if err != nil {
		return PreviewResult{}, err
	}
	orgs := map[int64]bool{}
	for _, row := range rows {
		var o PreviewOffering
		var ok bool
		fallback := false
		switch {
		case row.ChosenOfferingID != nil:
			o, ok = byOffering[*row.ChosenOfferingID]
		case row.ProviderID != nil:
			k := FallbackKey{ProviderID: *row.ProviderID, ModelKey: row.ModelKey}
			if ambiguous[k] || row.AmbiguousProvider {
				res.AmbiguousFallbackRows++
				continue
			}
			o, ok = byPair[k]
			fallback = true
		}
		if !ok {
			continue
		}
		// Settlement rates nothing for a row whose upstream reported no
		// usage, so neither price charges it.
		if row.UsageReported != nil && !*row.UsageReported {
			res.UnreportedRows++
			continue
		}
		if VoiceTurnSource(row.Source) {
			res.VoiceRows++
			continue
		}
		dialect, known := UsageDialect(row.Source)
		if !known {
			res.UnknownDialectRows++
			continue
		}
		// The counts settlement rated under the row's dialect: an Images,
		// transcription or web tool row is rated on its whole-unit lines
		// only, whatever token counts it stored.
		obs := dialect.RatedUsage(billingceiling.Observed{
			PromptTokens:       row.PromptTokens,
			CompletionTokens:   row.CompletionTokens,
			CacheReadTokens:    row.CacheReadTokens,
			CacheWriteTokens:   row.CacheWriteTokens,
			CacheWrite1hTokens: row.CacheWrite1hTokens,
			// Each usage row is one request, so a per_request price re-rates.
			Requests: 1,
		})
		// A row the rater refuses (stored counts it cannot reconcile, such
		// as more 1h cache writes than cache writes) is counted and left out,
		// not allowed to fail the whole preview.
		oldAmount, err := billingceiling.RateLines(o.Old.Lines, obs)
		if err != nil {
			res.UnrateableRows++
			continue
		}
		newAmount, err := billingceiling.RateLines(o.New.Lines, obs)
		if err != nil {
			res.UnrateableRows++
			continue
		}
		res.Rows++
		res.OldTotal = res.OldTotal.Add(oldAmount)
		res.NewTotal = res.NewTotal.Add(newAmount)
		if row.Settled {
			res.ChargedTotal = res.ChargedTotal.Add(row.RecordedUSD)
			res.SettledRows++
		} else {
			res.EstimatedTotal = res.EstimatedTotal.Add(row.RecordedUSD)
		}
		if fallback {
			res.FallbackRows++
		}
		if row.OrganizationID != nil {
			orgs[*row.OrganizationID] = true
		}
	}
	res.Difference = res.NewTotal.Sub(res.OldTotal)
	res.Organizations = len(orgs)
	if res.Rows > 0 {
		res.FallbackShare = float64(res.FallbackRows) / float64(res.Rows)
	}
	return res, nil
}

// samePrices reports whether two offerings re-rate a row identically.
func samePrices(a, b PreviewOffering) bool {
	return domainmodel.PricingHash(a.Old.Lines) == domainmodel.PricingHash(b.Old.Lines) &&
		domainmodel.PricingHash(a.New.Lines) == domainmodel.PricingHash(b.New.Lines)
}
