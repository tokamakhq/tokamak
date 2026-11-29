package billingceiling

import (
	"encoding/json"
	"fmt"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
)

// ── Rating OBSERVED usage (ADR-0002 AT-27's rated_actual) ───────────────────
//
// Compute prices a BOUND: it inflates the prompt estimate, injects or clamps an
// output limit, multiplies by the choice count, and answers with a ceiling the
// request cannot exceed. Rating is the opposite job — it prices what actually
// happened — and every one of those adjustments is wrong for it.
//
// So this is a separate entry point rather than a Compute call with the safety
// margin switched off, and the three differences are the reason:
//
//   - NO INFLATION. The prompt figure is now a FACT the provider reported, not a
//     heuristic, so inflating it would charge for tokens nobody consumed.
//   - NO INJECTION AND NO CLAMP. The output figure is what was produced. Clamping
//     it to the catalog's maximum would UNDER-charge a provider that exceeded its
//     own declared limit, and the platform would absorb the difference silently.
//   - THE PROMPT SIDE IS PRICED PER TOKEN CLASS, not at the maximum rate. Compute
//     takes max(prompt, cache-write, cache-read) because at admission nobody knows
//     how the prompt will split, and a bound has to cover the dearest case. At
//     settlement the split IS known, so each class is priced at its own rate —
//     using the maximum here would charge cache reads at the cache-write price on
//     every request that used a cache.
//
// # Why it rates from the SNAPSHOT and not from a catalog
//
// AT-40 freezes `pricing_version` on the attempt at admission and forbids a matrix
// or catalog change from retroactively re-rating it. The snapshot carries the
// price LINES the ceiling was computed from, so rating from it is rating at the
// frozen version by construction — where a catalog lookup would rate at whatever
// the catalog says now. That difference is not theoretical: the ceiling the
// settlement is validated against (AT-20) was computed at the frozen version, so a
// charge computed at a newer one can exceed it for reasons that have nothing to do
// with the request, and AZ-29 would trip the breaker on a route that is priced
// correctly.

// Observed is the usage a provider actually reported.
//
// The four token classes are SEPARATE because they have separate rates and the
// split is known at settlement. Collapsing them into one "prompt tokens" figure
// would price cache reads — typically a tenth of the prompt rate — at the full
// rate, which over-charges every cached request.
type Observed struct {
	PromptTokens     int64
	CompletionTokens int64
	CacheReadTokens  int64
	// CacheWriteTokens is EVERY cache write, whatever its TTL.
	CacheWriteTokens int64
	// CacheWrite1hTokens is the part of CacheWriteTokens written with a one-hour
	// TTL. It is a SUBSET, not a fifth class, so the four classes above still sum
	// to the whole prompt side; the rest of CacheWriteTokens is the default
	// five-minute write. A report with no TTL split leaves it zero, which prices
	// every write as 5m.
	CacheWrite1hTokens int64

	// Requests, Images, WebSearches and ReasoningUnits are the whole-unit counts.
	// They are what HAPPENED, so an image request that produced two images is rated
	// for two even if it was authorized for ten.
	Requests       int64
	Images         int64
	WebSearches    int64
	ReasoningUnits int64

	// The realtime classes, each DISJOINT from the text figures above: in a
	// realtime report PromptTokens is uncached text input, CacheReadTokens
	// cached text, CompletionTokens text output (reasoning included), and
	// these carry the audio and image parts.
	AudioInputTokens     int64
	AudioCacheReadTokens int64
	AudioOutputTokens    int64
	ImageInputTokens     int64
	ImageCacheReadTokens int64

	// AudioInputSeconds is a transcription's billed duration, in the whole
	// seconds upstream reports.
	AudioInputSeconds int64
}

// RatedUsage is the part of a request's observed usage that settlement rates
// under the request's dialect: the whole-unit dialects (Images, a
// transcription, a web tool call) are rated on their whole-unit lines only,
// so their token figures are zeroed. Their ceiling bounds no token unit
// (unitSet), so a catalog row that also carries token lines would, rated in
// full, settle every request above its own ceiling. The token figures stay
// on the usage row for analytics; only rating drops them. Settlement and the
// catalog price preview both rate through it, so they cannot disagree on
// which counts a dialect charges.
func (d Dialect) RatedUsage(obs Observed) Observed {
	switch d {
	case DialectImages, DialectTranscription, DialectWebTools:
		obs.PromptTokens, obs.CompletionTokens = 0, 0
		obs.CacheReadTokens, obs.CacheWriteTokens, obs.CacheWrite1hTokens = 0, 0, 0
	default:
		// values not listed above need no handling here
	}
	return obs
}

// RateFromSnapshot prices observed usage at the price lines the snapshot froze.
//
// It returns an error rather than a zero amount when the snapshot cannot be read
// or carries a unit this build cannot price. A zero would be indistinguishable
// from "the provider reported nothing", which is a DIFFERENT fact with a different
// settlement (AT-28l), and the caller's correct response to an unratable snapshot
// is to record that it has no rated figure — not to record a rated figure of zero.
func RateFromSnapshot(snapshot []byte, obs Observed) (decimal.Decimal, error) {
	if len(snapshot) == 0 {
		return decimal.Zero, fmt.Errorf(
			"billingceiling: the attempt carries no pricing snapshot, so there is nothing to rate " +
				"the observed usage against at the version it was admitted under (AT-40)")
	}
	var snap snapshotDTO
	if err := json.Unmarshal(snapshot, &snap); err != nil {
		return decimal.Zero, fmt.Errorf("billingceiling: decode the pricing snapshot: %w", err)
	}
	if snap.Version != snapshotVersion {
		return decimal.Zero, fmt.Errorf(
			"billingceiling: the pricing snapshot is at version %d and this build speaks %d; "+
				"rating it would apply a schema this build has not been taught",
			snap.Version, snapshotVersion)
	}
	if len(snap.Lines) == 0 {
		return decimal.Zero, fmt.Errorf(
			"billingceiling: the pricing snapshot carries no price lines, so the observed usage " +
				"cannot be rated at the frozen version")
	}

	return RateLines(linesFromDTO(snap.Lines), obs)
}

// RateLines prices observed usage at the given price lines, exactly as
// RateFromSnapshot prices it at a snapshot's frozen lines. It is the rater for
// a caller that holds a price rather than an admitted attempt: the catalog's
// price preview re-rates past usage at a current and a proposed price.
func RateLines(priceLines []domainmodel.PriceLine, obs Observed) (decimal.Decimal, error) {
	lines, problem := collapse(priceLines)
	if problem != "" {
		return decimal.Zero, fmt.Errorf("billingceiling: %s", problem)
	}

	if obs.CacheWrite1hTokens < 0 || obs.CacheWrite1hTokens > obs.CacheWriteTokens {
		return decimal.Zero, fmt.Errorf(
			"billingceiling: the observed usage reports %d one-hour cache-write tokens out of %d "+
				"cache-write tokens in all; the 1h figure is part of that total, so the split "+
				"cannot be rated", obs.CacheWrite1hTokens, obs.CacheWriteTokens)
	}

	total := decimal.Zero
	// EACH TOKEN CLASS AT ITS OWN RATE. A class the catalog does not price is
	// priced at zero here and NOT an error, which is the one place this function is
	// deliberately lenient — and the leniency is bounded: the ceiling refused the
	// admission outright if a unit the request CONSUMES was unpriced (see
	// missingRequiredUnits), so a missing line at settlement means the request did
	// not consume that class or the catalog genuinely charges nothing for it.
	for _, f := range []struct {
		unit   domainmodel.PriceUnit
		tokens int64
	}{
		{domainmodel.Per1KPromptTokens, obs.PromptTokens},
		{domainmodel.Per1KCompletionTokens, obs.CompletionTokens},
		{domainmodel.Per1KCacheReadTokens, obs.CacheReadTokens},
		{domainmodel.Per1KCacheCreationTokens, obs.CacheWriteTokens - obs.CacheWrite1hTokens},
	} {
		if rate, ok := lines[f.unit]; ok {
			total = total.Add(perThousand(rate, f.tokens))
		}
	}
	// ONE-HOUR CACHE WRITES AT THEIR OWN RATE, AND NEVER AT ZERO. A snapshot frozen
	// before the catalog carried a 1h line (every snapshot admitted before the 1h
	// lines are added, and any model that never gets one) prices them at the
	// ordinary cache-write rate instead. The ceiling already bounded them at least
	// that high, because it prices the prompt side at the maximum of the input
	// rates, so the fallback cannot push a settlement past its ceiling. Pricing
	// them at zero, the leniency the loop above gives an absent class, would make
	// every 1h write on such a model free.
	if obs.CacheWrite1hTokens > 0 {
		if rate, ok := lines[domainmodel.Per1KCacheCreation1hTokens]; ok {
			total = total.Add(perThousand(rate, obs.CacheWrite1hTokens))
		} else if rate, ok := lines[domainmodel.Per1KCacheCreationTokens]; ok {
			total = total.Add(perThousand(rate, obs.CacheWrite1hTokens))
		}
	}
	// THE VOICE CLASSES, and an absent cached or image line falls back to the
	// matching uncached input rate rather than to zero, for the same reason the
	// 1h cache write does: the ceiling priced the input side at the dearest
	// rate present, so the fallback cannot push a settlement past its ceiling,
	// while zero would make that class free on any catalog that omits it.
	for _, f := range []struct {
		tokens   int64
		units    []domainmodel.PriceUnit
		fallback string
	}{
		{obs.AudioInputTokens, []domainmodel.PriceUnit{domainmodel.Per1KAudioInputTokens}, "audio input"},
		{obs.AudioCacheReadTokens, []domainmodel.PriceUnit{domainmodel.Per1KAudioCacheReadTokens, domainmodel.Per1KAudioInputTokens}, "cached audio"},
		{obs.AudioOutputTokens, []domainmodel.PriceUnit{domainmodel.Per1KAudioOutputTokens}, "audio output"},
		{obs.ImageInputTokens, []domainmodel.PriceUnit{domainmodel.Per1KImageInputTokens, domainmodel.Per1KPromptTokens}, "image input"},
		{obs.ImageCacheReadTokens, []domainmodel.PriceUnit{domainmodel.Per1KImageCacheReadTokens, domainmodel.Per1KImageInputTokens, domainmodel.Per1KPromptTokens}, "cached image"},
	} {
		if f.tokens <= 0 {
			continue
		}
		rated := false
		for _, u := range f.units {
			if rate, ok := lines[u]; ok {
				total = total.Add(perThousand(rate, f.tokens))
				rated = true
				break
			}
		}
		if !rated {
			return decimal.Zero, fmt.Errorf(
				"billingceiling: the observed usage reports %d %s tokens and the pricing snapshot "+
					"carries no line that prices them; settling them at zero would make them free",
				f.tokens, f.fallback)
		}
	}
	if obs.AudioInputSeconds > 0 {
		if rate, ok := lines[domainmodel.Per1KAudioInputSeconds]; ok {
			total = total.Add(perThousand(rate, obs.AudioInputSeconds))
		}
	}
	for _, f := range []struct {
		unit  domainmodel.PriceUnit
		count int64
	}{
		{domainmodel.PerRequest, obs.Requests},
		{domainmodel.PerImage, obs.Images},
		{domainmodel.PerWebSearch, obs.WebSearches},
		{domainmodel.PerInternalReasoning, obs.ReasoningUnits},
	} {
		if rate, ok := lines[f.unit]; ok {
			total = total.Add(perUnit(rate, f.count))
		}
	}

	// ROUNDED THE SAME WAY A CEILING IS, and the direction matters differently
	// here. atCanonicalScale rounds UP, which for a ceiling means the bound can
	// never be exceeded by the rounding error. For a rated cost it means the
	// platform never under-states what the provider charged — the error lands on
	// the customer by at most 1e-12 of a dollar, and landing it the other way would
	// accumulate as unrecoverable platform loss across every request. The exponent
	// pinning matters as much: a value carrying more than 12 digits would be
	// refused by the settlement's own conversion.
	return atCanonicalScale(total), nil
}

// linesFromDTO turns the snapshot's canonical lines back into price lines.
//
// It goes through the same domain type Compute was given, so a unit this build
// cannot price is rejected by collapse rather than silently skipped — which is the
// property that makes an unratable snapshot an ERROR here instead of a total that
// quietly omits a charge.
func linesFromDTO(in []lineDTO) []domainmodel.PriceLine {
	out := make([]domainmodel.PriceLine, 0, len(in))
	for _, l := range in {
		out = append(out, domainmodel.PriceLine{
			Unit:     domainmodel.PriceUnit(l.Unit),
			Amount:   domainmodel.MicroUSD(l.Amount),
			Currency: l.Currency,
		})
	}
	return out
}
