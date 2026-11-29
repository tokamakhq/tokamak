package pricing

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	domainmodel "tokamak/core/internal/domain/model"
)

// ── The full catalog read, for admission ────────────────────────────────────
//
// Rate collapses a model's pricing into four token prices, which is everything an
// analytics cost figure needs. It is NOT everything a CEILING needs, and the gap
// is not a rounding error:
//
//   - per_image and per_request lines are absent from Rate entirely, so an image
//     model — which typically carries NO token line at all — would be priced at
//     zero. A zero ceiling is refused as unboundable (AZ-27), so every image
//     request would 422; if it were instead admitted, every image would be free.
//   - per_web_search and per_internal_reasoning are likewise absent, so a request
//     that consumes them would be bounded below its real cost, and the difference
//     would be platform loss on every request until AZ-29's breaker took the route
//     offline.
//   - token LIMITS are not on Rate at all, and they are what AZ-27's clamp clamps
//     to.
//
// So admission reads the catalog rows' own content. This file is that read, with
// the same in-process cache DBSource already uses for Rate, because the read is on
// the pre-flight path of every request.

// Catalog is a model's full priced shape.
type Catalog struct {
	// Lines are the raw price lines, so the ceiling calculator can decide which
	// units a request consumes rather than being handed a pre-collapsed answer.
	Lines []domainmodel.PriceLine

	// MaxCompletionTokens and ContextLength are the provider limits AZ-27 clamps
	// to. Zero means the catalog declares none.
	MaxCompletionTokens int64
	ContextLength       int64
}

// Priced reports whether the catalog carries any line at all.
func (c Catalog) Priced() bool { return len(c.Lines) > 0 }

// CatalogSource resolves a model key to its full priced shape.
//
// THREE OUTCOMES, NOT TWO, and the third is the one admission cannot do without.
// "This model is not priced" and "I could not read the price catalog" produce the
// same absence and mean opposite things: the first is AZ-27's 422 (the caller's
// request cannot be safely priced, and no retry will change that), the second is a
// retryable 503. Collapsing them answered a non-retryable "your request is
// invalid" for a database outage — and cached that answer, so the outage outlived
// itself.
type CatalogSource interface {
	LookupCatalog(model string) (Catalog, bool, error)
}

// LookupCatalog implements CatalogSource over the provider-model rows.
//
// WHEN SEVERAL ACTIVE ROWS PRICE ONE MODEL, EVERY FIGURE IS THE MAXIMUM ACROSS
// THEM, and that is the only correct resolution for a ceiling. FindByModelKey
// returns one row per provider serving the model, and at admission the serving
// provider is not always known yet — the Responses streaming path gates before it
// has resolved one at all. Picking the first row would produce a bound that is
// wrong whenever the request lands on a dearer provider, and "wrong" here means
// rated_actual exceeds authorized_amount, the excess is platform loss, and AZ-29
// trips the breaker. The maximum bounds every candidate.
//
// The token LIMITS take the maximum too, and that direction is right for the same
// reason: a larger declared max_completion_tokens is a weaker clamp, so taking the
// maximum keeps the clamp valid for the provider that permits the most output. A
// minimum would clamp the request below what the serving provider would actually
// accept, silently truncating a generation the customer asked for.
func (d *DBSource) LookupCatalog(model string) (Catalog, bool, error) {
	if d == nil || d.service == nil {
		// No lookup wired. Not an error: a build with no catalog source genuinely
		// prices nothing, and admission's 422 is the right answer.
		return Catalog{}, false, nil
	}
	now := time.Now()

	d.catalogMu.RLock()
	entry, ok := d.catalogCache[model]
	d.catalogMu.RUnlock()
	if ok && entry.expiryAt.After(now) {
		return entry.catalog, entry.found, nil
	}

	gen := d.gen.Load()
	cat, found, err := d.resolveCatalog(model)
	if err != nil {
		// A READ FAILURE IS NOT CACHED. Caching it would make a momentary database
		// blip answer 503 for the whole TTL, and — before the error return existed —
		// answer a non-retryable 422 for that long.
		return Catalog{}, false, err
	}

	d.catalogMu.Lock()
	if d.catalogCache == nil {
		d.catalogCache = map[string]cachedCatalog{}
	}
	// The generation fence (DBSource.gen): a price read before an
	// invalidation answers this lookup but is not cached after it.
	if d.gen.Load() == gen {
		d.catalogCache[model] = cachedCatalog{catalog: cat, found: found, expiryAt: now.Add(d.cacheTTL)}
	}
	d.catalogMu.Unlock()
	return cat, found, nil
}

type cachedCatalog struct {
	catalog  Catalog
	found    bool
	expiryAt time.Time
}

func (d *DBSource) resolveCatalog(model string) (Catalog, bool, error) {
	// Background context, matching Lookup: this is a short read on a sync hot path
	// and the cache keeps it off almost every request.
	rows, err := d.rows(context.Background(), model)
	if err != nil {
		log.Warn().Err(err).Str("model", model).
			Msg("pricing.DBSource: catalog lookup failed; admission will answer a retryable 503 " +
				"rather than telling the caller their request shape is unbillable")
		return Catalog{}, false, fmt.Errorf("pricing: read the catalog for %q: %w", model, err)
	}

	var out Catalog
	any := false
	for _, row := range rows {
		if row == nil || !row.Active {
			continue
		}
		any = true
		if row.TokenLimits != nil {
			if v := int64(row.TokenLimits.MaxCompletionTokens); v > out.MaxCompletionTokens {
				out.MaxCompletionTokens = v
			}
			if v := int64(row.TokenLimits.ContextLength); v > out.ContextLength {
				out.ContextLength = v
			}
		}
	}
	if !any {
		return Catalog{}, false, nil
	}
	// The lines are the model-wide rate of the key, the one definition the
	// catalog admin's routed-offering guard and price preview judge an unpriced
	// offering by (domainmodel.ModelKeyRate). billingceiling canonicalises
	// (sorts) the lines before hashing them in any case.
	out.Lines = domainmodel.ModelKeyRate(rows).Lines
	return out, true, nil
}

var _ CatalogSource = (*DBSource)(nil)
