package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/idgen"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/utils/httpclients/chat"
)

// CatalogSyncMode is what a provider sync writes, set by
// TOKAMAK_CORE_CATALOG_SYNC_MODE and read once at startup.
type CatalogSyncMode string

const (
	// CatalogSyncLegacy creates models and offerings from what a provider
	// lists, as sync always has. It is the default.
	CatalogSyncLegacy CatalogSyncMode = "legacy"
	// CatalogSyncInbox only records what a provider lists in the Discovery
	// inbox; an administrator publishes. See ProviderService.syncToInbox.
	CatalogSyncInbox CatalogSyncMode = "inbox"
)

// ParseCatalogSyncMode reads the setting trimmed and case-insensitively.
// Anything but "inbox" is legacy; an unknown value is logged.
func ParseCatalogSyncMode(value string) CatalogSyncMode {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case string(CatalogSyncInbox):
		return CatalogSyncInbox
	case "", string(CatalogSyncLegacy):
		return CatalogSyncLegacy
	default:
		log.Error().Str("value", value).Msg("unknown TOKAMAK_CORE_CATALOG_SYNC_MODE; provider sync stays in legacy mode")
		return CatalogSyncLegacy
	}
}

// CatalogTx runs fn in one database transaction. fn must use the context it
// is given, which carries the transaction. The transaction is READ
// COMMITTED, which the sync's rereads under a lock rely on (linkExisting);
// an implementation refuses an inherited transaction at another level with
// ErrCatalogTxIsolation, and reports a lock or statement that ran out of its
// time budget as ErrCatalogBusy.
type CatalogTx interface {
	Do(ctx context.Context, fn func(ctx context.Context) error) error
}

// ErrCatalogBusy is wrapped when a catalog sync transaction gave up waiting
// for a lock or a statement (its lock_timeout or statement_timeout). The
// transaction was rolled back; the next sync retries.
var ErrCatalogBusy = errors.New("catalog sync transaction timed out waiting for the database; retry")

// ErrCatalogTxIsolation is wrapped when CatalogTx.Do is asked to join a
// transaction that is not READ COMMITTED. Nothing was written.
var ErrCatalogTxIsolation = errors.New("catalog sync needs a READ COMMITTED transaction")

// SyncStamps records when a provider was last synced, so that overlapping
// syncs (several replicas, a restart, an admin sync next to the cron) count
// one missed sync per absence, not one per sync.
type SyncStamps interface {
	// ClaimMissCount stamps the provider's miss-count claim (and its
	// last_synced_at) with the database clock only if the previous claim is
	// unset or at least minGap old, and reports whether it did. Only a sync
	// that qualifies to count misses calls it, and only one that claims
	// counts them. The claim is kept apart from last_synced_at, so a sync
	// that does not qualify never postpones the next count.
	ClaimMissCount(ctx context.Context, providerID uint, minGap time.Duration) (bool, error)
	// Stamp sets last_synced_at to the database clock unconditionally; it
	// leaves the miss-count claim alone.
	Stamp(ctx context.Context, providerID uint) error
}

// MissedSyncMinGapFallback is the shortest time between two syncs of one
// provider that may each count a missed sync when the sync interval is not
// known. With a known interval the gap is half of it (missedSyncMinGap).
const MissedSyncMinGapFallback = 5 * time.Minute

// InboxSync holds what inbox-mode sync writes through. With Mode legacy (or
// the zero value) none of it is used.
type InboxSync struct {
	Mode      CatalogSyncMode
	Discovery DiscoveryRepository
	Prices    OfferingPriceRepository
	Offerings ProviderModelRepository
	Catalogs  ModelCatalogRepository
	Tx        CatalogTx
	// Stamps debounces missed-sync counting per provider.
	Stamps SyncStamps
	// SyncInterval is the periodic sync interval (MODEL_SYNC_INTERVAL_MINUTES);
	// zero when unknown.
	SyncInterval time.Duration
	// Invalidate clears the pricing caches after each committed model group
	// that appended a cost, paused or resumed.
	Invalidate func()
	// OfferingProblems answers, in the sync's transaction and with one read
	// of their versions, whether prices come from the offering versions
	// (PRICE_SOURCE=offerings; offerings false otherwise) and, if so, why
	// each of rows cannot be priced from its versions, keyed by row id (none:
	// it can, which is pricesource.Candidate's rule). Under offerings the
	// resume and pause decisions judge it instead of provider_models.pricing.
	// Nil: legacy.
	OfferingProblems func(ctx context.Context, rows []*ProviderModel) (problems map[uint][]string, offerings bool, err error)
	// Now and NewPublicID default to time.Now and idgen.
	Now         func() time.Time
	NewPublicID func() (string, error)
}

func (in InboxSync) now() time.Time {
	if in.Now != nil {
		return in.Now().UTC()
	}
	return time.Now().UTC()
}

// missedSyncMinGap is half the sync interval, or MissedSyncMinGapFallback
// when the interval is unknown.
func (in InboxSync) missedSyncMinGap() time.Duration {
	if in.SyncInterval > 0 {
		return in.SyncInterval / 2
	}
	return MissedSyncMinGapFallback
}

func (in InboxSync) newPublicID() (string, error) {
	if in.NewPublicID != nil {
		return in.NewPublicID()
	}
	return idgen.GenerateSecureID("pmdl", 16)
}

// CatalogSyncMode reports the mode this service syncs in.
func (s *ProviderService) CatalogSyncMode() CatalogSyncMode {
	if s.inbox.Mode == CatalogSyncInbox {
		return CatalogSyncInbox
	}
	return CatalogSyncLegacy
}

// SyncReasonReported is the reason recorded on a cost version sync appends.
const SyncReasonReported = "reported by provider sync"

// Column limits of provider_discovered_models, in characters (varchar).
const (
	maxDiscoveredUpstreamIDLen = 255
	maxSuggestedModelKeyLen    = 128
)

// PostgresStorableText reports whether PostgreSQL can store s in a text or
// varchar column: valid UTF-8 with no NUL byte.
func PostgresStorableText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// Column limits of provider_models for the free text an exact-match offering
// copies from a listing entry, in characters (varchar).
const (
	maxOfferingDisplayNameLen = 255
	maxOfferingCategoryLen    = 128
)

// storableText makes listing text fit a varchar(n) column: invalid UTF-8 and
// NUL bytes dropped (PostgresStorableText), surrounding space trimmed, then
// cut to at most n characters on a rune boundary.
func storableText(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", ""))
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:n]))
}

// jsonbStorable reports whether PostgreSQL's jsonb can store v: it has no
// representation for U+0000, which json.Marshal writes as \u0000.
func jsonbStorable(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && !bytes.Contains(b, []byte(`\u0000`))
}

// boundListingText makes the text an offering built from a discovered row
// (OfferingFromDiscovered: sync's exact match, an administrator's map)
// storable, so one long or malformed entry cannot abort the write: the
// display name and category are cut to their columns
// (storableText), the display name falling back to the model's, then the
// upstream id, when nothing is left, and provider flags or a reasoning config holding a NUL are
// dropped. The upstream id and model key need nothing: sync skips an id
// PostgreSQL cannot store or longer than its column, and the key is the
// model's public id.
func boundListingText(pm *ProviderModel, catalog *ModelCatalog) {
	pm.ModelDisplayName = storableText(pm.ModelDisplayName, maxOfferingDisplayNameLen)
	if pm.ModelDisplayName == "" {
		pm.ModelDisplayName = storableText(catalog.ModelDisplayName, maxOfferingDisplayNameLen)
	}
	if pm.ModelDisplayName == "" {
		pm.ModelDisplayName = storableText(pm.ProviderOriginalModelID, maxOfferingDisplayNameLen)
	}
	pm.Category = storableText(pm.Category, maxOfferingCategoryLen)
	if pm.ProviderFlags != nil && !jsonbStorable(pm.ProviderFlags) {
		pm.ProviderFlags = nil
	}
	if pm.ReasoningConfig != nil && !jsonbStorable(pm.ReasoningConfig) {
		pm.ReasoningConfig = nil
	}
}

// truncateBytes cuts s to at most n bytes, for a log line.
func truncateBytes(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// discoveredFromListing turns one listing entry into the discovered row sync
// stores. The raw payload is the upstream's own description, with its id
// (and display name and canonical slug, when only the parsed entry has them)
// so OfferingFromDiscovered can rebuild the entry from it.
func discoveredFromListing(provider *Provider, m chat.Model, now time.Time) DiscoveredModel {
	id := strings.TrimSpace(m.ID)
	raw := make(map[string]any, len(m.Raw)+3)
	for k, v := range m.Raw {
		raw[k] = v
	}
	for k, v := range map[string]string{"id": id, "display_name": m.DisplayName, "canonical_slug": m.CanonicalSlug} {
		if _, ok := raw[k]; !ok && v != "" {
			raw[k] = v
		}
	}
	payload, err := json.Marshal(raw)
	if err != nil {
		// CapDiscoveredRaw stores {} for an empty payload.
		payload = nil
	}
	d := DiscoveredModel{ProviderID: provider.ID, UpstreamModelID: id, Raw: payload, FirstSeenAt: now, LastSeenAt: now}
	if price := extractPricing(m.Raw["pricing"]); len(price.Lines) > 0 {
		// The reported price is stored in its own jsonb column, marshalled
		// apart from the sanitized raw payload, so it is validated on its
		// own: a line whose unit or currency holds U+0000, which jsonb
		// cannot store, would fail the provider's whole batch. Such a price
		// is dropped, never partly kept; the row itself, its id, raw payload
		// and limits are still recorded.
		if jsonbStorable(price) {
			d.ReportedPrice = &price
		} else {
			log.Warn().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).
				Str("upstream_model_id_escaped", strconv.QuoteToASCII(truncateBytes(id, maxDiscoveredUpstreamIDLen))).
				Msg("model discovery: dropped a reported price holding a NUL character, which PostgreSQL jsonb cannot store; the model is still recorded")
		}
	}
	d.ReportedLimits = extractTokenLimits(m.Raw)
	// A suggestion too long for its column is omitted, never truncated: a
	// cut key could name a different model. No offering's key is that long
	// (provider_models.model_public_id has the same limit), so nothing it
	// could match is lost.
	if key := NormalizeModelKey(provider.Kind, id); key != "" && utf8.RuneCountInString(key) <= maxSuggestedModelKeyLen {
		d.SuggestedModelPublicID = &key
	}
	return d
}

// syncToInbox is a sync of one provider in inbox mode. It:
//
//  1. upserts a discovered row for every model listed, setting last_seen_at;
//  2. links a new, unignored row to the provider's existing offering with
//     the same upstream id, or, when the provider has no offering of the
//     row's model key but a model has that public id, creates an inactive,
//     unpriced, unordered offering for it; a row whose key the provider
//     already offers under another upstream id waits for an explicit map;
//  3. appends a synced cost version for a mapped row whose reported price
//     differs from the offering's newest synced cost;
//  4. resets a listed offering's missed-sync count to 0 and resumes a
//     missed-sync pause (never an admin one), on every sync, including a
//     selection, unless the resume would route its model key to an
//     unbillable offering where a billable one was selected (then it
//     alerts instead; see resumeKeepsRoutedBillable), billable meaning at
//     the price admission charges, the model-wide rate of the key for an
//     offering with no legacy price (AdmissionBillable, ModelKeyRate);
//  5. last, and only when countMisses is set (not for native discovery,
//     whose list is the inventory narrowed by the price feed), the sync is
//     full (no selection), listed at least one model, and claimed the
//     provider's miss count (no other such sync of it in the last
//     missedSyncMinGap; a subset or unqualified sync stamps last_synced_at
//     only and does not count), counts a missed sync for each mapped offering not
//     listed, and for each unmapped offering whose upstream id and model key
//     are both unlisted, pausing it at GoneAfterMissedSyncs only when the
//     offering routing would then select for its model key exists and is
//     billable (otherwise it alerts instead; see pauseKeepsRoutedBillable). A
//     planned miss is dropped when, rechecked under the model's lock, a
//     discovered row shows a newer sync saw the offering after this sync's
//     listing time.
//
// Misses are counted model by model, each in its own transaction; a sync
// that fails partway keeps the misses it already committed, and the claim
// keeps a retry within the gap from counting them again.
//
// It never creates a model, an active offering or a sell price, never
// writes provider_models.pricing or active, and ignores auto-enable. Each
// model group's writes take the model locks the catalog admin service takes
// (LockKeyModels: its model and every model serving one of its keys,
// ascending), so a sync and an admin change to any model sharing a key
// serialize. It returns the offerings it created.
func (s *ProviderService) syncToInbox(ctx context.Context, provider *Provider, listedAt time.Time, models []chat.Model, selected *[]string, countMisses bool) ([]*ProviderModel, error) {
	in := s.inbox
	if in.Discovery == nil || in.Prices == nil || in.Offerings == nil || in.Catalogs == nil || in.Tx == nil || in.Stamps == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeInternal,
			"inbox-mode sync is not wired", nil, "01343249-a4b1-4e37-b4c7-504c9f62584e")
	}
	if listedAt.IsZero() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeInternal,
			"inbox-mode sync needs the time its listing started", nil, "6b1f0d2e-93a4-4c57-8e21-d4a7c3f95b08")
	}
	full := selected == nil
	models = filterModelsForSelection(provider.Kind, models, selected)
	// The listing's time is when its fetch started (ListingStart, read by the
	// caller before fetching), never when the response arrived: a listing
	// produced before a newer one but delayed past it keeps its older time,
	// so the stale-sighting checks under the model lock reject it.
	now := listedAt.UTC()

	listed := map[string]DiscoveredModel{}
	rows := make([]DiscoveredModel, 0, len(models))
	for _, m := range models {
		d := discoveredFromListing(provider, m, now)
		if d.UpstreamModelID == "" {
			continue
		}
		if !PostgresStorableText(d.UpstreamModelID) {
			// PostgreSQL text cannot hold a NUL byte or invalid UTF-8, so one
			// such id would fail the provider's whole batch. No offering can
			// forward it either: it is left out, the rest are recorded.
			log.Warn().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).
				Str("upstream_model_id_escaped", strconv.QuoteToASCII(truncateBytes(d.UpstreamModelID, maxDiscoveredUpstreamIDLen))).
				Msg("model discovery: skipped a listed model whose id holds a NUL byte or invalid UTF-8, which PostgreSQL cannot store")
			continue
		}
		if utf8.RuneCountInString(d.UpstreamModelID) > maxDiscoveredUpstreamIDLen {
			// It cannot be stored, and no offering's upstream id is that long
			// (provider_original_model_id has the same limit), so it is left
			// out rather than failing the provider's whole batch.
			log.Warn().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).
				Int("length", utf8.RuneCountInString(d.UpstreamModelID)).
				Msg("model discovery: skipped a listed model whose id is longer than 255 characters")
			continue
		}
		if _, dup := listed[d.UpstreamModelID]; dup {
			continue
		}
		listed[d.UpstreamModelID] = d
		rows = append(rows, d)
	}
	if err := in.Discovery.Upsert(ctx, rows); err != nil {
		return nil, err
	}
	discovered, err := in.Discovery.ListByProvider(ctx, provider.ID)
	if err != nil {
		return nil, err
	}
	offerings, err := in.Offerings.FindByFilter(ctx, ProviderModelFilter{ProviderID: &provider.ID}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the provider's offerings")
	}

	created, err := s.linkDiscovered(ctx, provider, discovered, offerings, listed)
	if err != nil {
		return nil, err
	}
	offerings = append(offerings, created...)

	countMisses = countMisses && full && len(rows) > 0
	if countMisses {
		claimed, err := in.Stamps.ClaimMissCount(ctx, provider.ID, in.missedSyncMinGap())
		if err != nil {
			return nil, err
		}
		if !claimed {
			log.Info().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).Dur("min_gap", in.missedSyncMinGap()).
				Msg("model discovery: the provider was synced moments ago; this sync counts no missed syncs")
		}
		countMisses = claimed
	}
	if !countMisses {
		// The stamp still records the sync; a claimed one was stamped above.
		if err := in.Stamps.Stamp(ctx, provider.ID); err != nil {
			return nil, err
		}
	}
	// Only so a caller that returns this provider (registration, the sync
	// endpoint) shows the sync. It is never persisted from here: the database
	// stamp above, on the database clock, is authoritative.
	provider.LastSyncedAt = &now

	work := planOfferingSync(discovered, offerings, listed, countMisses)
	outcome := inboxOutcome{}
	// Listed offerings first (costs, resets, resumes), misses last.
	for _, phase := range []bool{false, true} {
		for _, group := range work {
			if err := s.syncModelGroup(ctx, provider.ID, group.only(phase), now, &outcome); err != nil {
				outcome.report(provider, countMisses)
				return nil, err
			}
		}
	}
	outcome.report(provider, countMisses)

	refreshInboxGauge(ctx, in.Discovery)
	log.Info().Str("provider", provider.DisplayName).Int("listed", len(rows)).Int("offerings_created", len(created)).
		Int("costs_appended", outcome.costs).Int("paused", outcome.paused).Int("resumed", outcome.resumed).
		Bool("full", full).Bool("counted_misses", countMisses).Msg("model discovery: inbox sync done")
	return created, nil
}

// linkDiscovered maps each listed row that is neither mapped nor ignored to
// the unmapped offering of the provider whose stored upstream id, trimmed as
// the presence rule reads it (an exact stored id first), is the row's
// exactly. An existing offering is a concrete route to its own upstream id,
// so a row with a different id is never linked to it, even when both
// normalize to the same model key: linking would leave inference sending the
// old id while sync credited the new one's sightings and costs to it.
// Such a row stays in the inbox for an administrator to map. When the
// provider has no offering of the row's key, the row gets a new inactive
// offering of the model whose public id is that key, if such a model exists.
// Aliases are not considered. It updates discovered in place and returns the
// new offerings.
func (s *ProviderService) linkDiscovered(ctx context.Context, provider *Provider, discovered []DiscoveredModel, offerings []*ProviderModel, listed map[string]DiscoveredModel) ([]*ProviderModel, error) {
	in := s.inbox
	byKey := map[string][]*ProviderModel{}
	byUpstream := map[string]*ProviderModel{}
	for _, pm := range offerings {
		byKey[pm.ModelPublicID] = append(byKey[pm.ModelPublicID], pm)
		// Indexed by the trimmed stored id, as the presence rule
		// (offeringListed) reads it; an offering stored exactly as the id
		// wins over one whose stored value only trims to it.
		upstream := strings.TrimSpace(pm.ProviderOriginalModelID)
		if upstream == "" {
			continue
		}
		if taken := byUpstream[upstream]; taken == nil || (taken.ProviderOriginalModelID != upstream && pm.ProviderOriginalModelID == upstream) {
			byUpstream[upstream] = pm
		}
	}
	mapped := map[uint]bool{}
	for _, d := range discovered {
		if d.ProviderModelID != nil {
			mapped[*d.ProviderModelID] = true
		}
	}
	var pending []int
	keys := []string{}
	for i, d := range discovered {
		if _, ok := listed[d.UpstreamModelID]; !ok || d.ProviderModelID != nil || d.IgnoredAt != nil {
			continue
		}
		key := NormalizeModelKey(provider.Kind, d.UpstreamModelID)
		if pm := byUpstream[d.UpstreamModelID]; pm != nil {
			if mapped[pm.ID] {
				continue
			}
			ok, err := s.linkExisting(ctx, pm, d)
			if err != nil {
				return nil, err
			}
			if !ok {
				// An admin mapped or ignored the row, or remapped or moved
				// the offering, since they were read.
				continue
			}
			id := pm.ID
			discovered[i].ProviderModelID = &id
			mapped[pm.ID] = true
			continue
		}
		if key == "" || len(byKey[key]) > 0 {
			// The provider already offers the key under another upstream id:
			// a replacement waits for an explicit mapping.
			continue
		}
		pending = append(pending, i)
		keys = append(keys, key)
	}
	if len(pending) == 0 {
		return nil, nil
	}
	catalogs, err := in.Catalogs.FindByPublicIDs(ctx, keys)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read models for exact matches")
	}
	byPublicID := map[string]*ModelCatalog{}
	for _, c := range catalogs {
		if c != nil {
			byPublicID[c.PublicID] = c
		}
	}
	var created []*ProviderModel
	for n, i := range pending {
		catalog := byPublicID[keys[n]]
		if catalog == nil {
			continue
		}
		pm, err := s.createExactMatch(ctx, provider, catalog, discovered[i])
		if err != nil {
			return nil, err
		}
		if pm == nil {
			continue
		}
		id := pm.ID
		discovered[i].ProviderModelID = &id
		created = append(created, pm)
	}
	return created, nil
}

// linkExisting maps the open discovered row d to the existing offering pm,
// read before any lock, whose upstream id is d's. In one transaction it takes
// the lock the catalog admin service takes to change pm (the model's row lock,
// or the model-key lock for an offering with no model), so an admin remap of
// pm either commits before the link reads pm again or waits for the link to
// commit. Under the lock it rereads pm and links nothing when pm was deleted
// or now forwards another upstream id, carries another model key or belongs
// to another model: the row would name an id pm no longer forwards, and sync
// would credit its sightings and reported costs to pm. It relies on
// READ COMMITTED, the database default: the reread is a new statement, so it
// sees what a remap committed while the link waited for the lock. It reports
// whether it linked the row.
func (s *ProviderService) linkExisting(ctx context.Context, pm *ProviderModel, d DiscoveredModel) (bool, error) {
	in := s.inbox
	linked := false
	err := in.Tx.Do(ctx, func(ctx context.Context) error {
		linked = false
		if pm.ModelCatalogID != nil {
			if err := in.Catalogs.LockForUpdate(ctx, *pm.ModelCatalogID); err != nil {
				return err
			}
		} else if err := in.Offerings.LockByModelKey(ctx, pm.ModelPublicID); err != nil {
			return err
		}
		ids := []uint{pm.ID}
		rows, err := in.Offerings.FindByFilter(ctx, ProviderModelFilter{IDs: &ids}, nil)
		if err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the offering")
		}
		if len(rows) == 0 || rows[0] == nil {
			return nil
		}
		current := rows[0]
		// The raw stored id must be the one read before the lock (no remap
		// meanwhile) and, trimmed as the presence rule reads it, the row's.
		if current.ProviderOriginalModelID != pm.ProviderOriginalModelID || strings.TrimSpace(current.ProviderOriginalModelID) != d.UpstreamModelID ||
			current.ModelPublicID != pm.ModelPublicID || !sameModel(current.ModelCatalogID, pm.ModelCatalogID) {
			return nil
		}
		linked, err = in.Discovery.MapIfOpen(ctx, d.ID, pm.ID)
		return err
	})
	if err != nil {
		return false, err
	}
	return linked, nil
}

// sameModel reports whether two offering model ids name the same model, or
// both none.
func sameModel(a, b *uint) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// createExactMatch creates the inactive offering of catalog for a
// discovered row, under the model's lock, and maps the row to it. It
// returns nil, without error, when the model, reread under the lock, no
// longer has the public id sync matched (renamed meanwhile), when the
// provider already offers the model (a concurrent sync or admin got there
// first) or when a deleted offering still holds the (provider, key) slot.
func (s *ProviderService) createExactMatch(ctx context.Context, provider *Provider, catalog *ModelCatalog, d DiscoveredModel) (*ProviderModel, error) {
	in := s.inbox
	publicID, err := in.newPublicID()
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to generate the offering's public id")
	}
	var pm *ProviderModel
	err = in.Tx.Do(ctx, func(ctx context.Context) error {
		if err := in.Catalogs.LockForUpdate(ctx, catalog.ID); err != nil {
			return err
		}
		// The catalog was read before the lock. A draft renamed since has
		// moved to another public id, so this row no longer matches it
		// exactly; the mapping is left to an administrator.
		current, err := in.Catalogs.FindByID(ctx, catalog.ID)
		if err != nil {
			if platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
				return nil
			}
			return err
		}
		if current == nil || current.PublicID != catalog.PublicID {
			return nil
		}
		catalog = current
		key := catalog.PublicID
		existing, err := in.Offerings.FindByFilter(ctx, ProviderModelFilter{ProviderID: &provider.ID, ModelPublicID: &key}, nil)
		if err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check the provider's offerings")
		}
		if len(existing) > 0 {
			return nil
		}
		deleted, err := in.Offerings.HasDeletedOffering(ctx, provider.ID, key)
		if err != nil || deleted {
			return err
		}
		next := OfferingFromDiscovered(provider, catalog, d)
		next.PublicID = publicID
		if err := next.Validate(); err != nil {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), err, "ec61e33c-bec7-406a-a02f-aece534bc756")
		}
		if err := in.Offerings.Create(ctx, next); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to create the offering")
		}
		ok, err := in.Discovery.MapIfOpen(ctx, d.ID, next.ID)
		if err != nil {
			return err
		}
		if !ok {
			// An admin mapped or ignored the row meanwhile: undo the offering.
			return errDiscoveredTaken
		}
		pm = next
		return nil
	})
	if errors.Is(err, errDiscoveredTaken) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if pm != nil {
		log.Info().Uint("provider_id", provider.ID).Uint("model_id", catalog.ID).Uint("offering_id", pm.ID).
			Str("upstream_model_id", d.UpstreamModelID).Msg("model discovery: created an inactive offering for an exact match")
	}
	return pm, nil
}

// errDiscoveredTaken rolls back an exact-match offering whose discovered row
// an admin mapped or ignored while sync was creating it.
var errDiscoveredTaken = errors.New("discovered row mapped or ignored meanwhile")

// offeringSync is what one sync does to one mapped offering.
type offeringSync struct {
	offeringID uint
	// upstream and modelKey are the offering's provider_original_model_id
	// and model key the plan was made from; upstream is also the id of the
	// discovered row whose listing the plan used, which planOfferingSync
	// requires to be the same. Applied under the model lock only while the
	// offering still carries both: an admin remap meanwhile makes the
	// listing evidence another upstream id's.
	upstream, modelKey string
	listed             bool
	// reported is the price the listed row reported; nil when none.
	reported *Pricing
	// miss counts a missed sync (a full sync did not list the offering).
	miss bool
}

// modelGroup is the offerings of one model a sync touches. The model is
// ModelCatalogID, or, for an offering with no model row, the model key.
type modelGroup struct {
	modelID  *uint
	modelKey string
	items    []offeringSync
}

// only returns the group with only its missed (misses true) or only its
// listed offerings.
func (g modelGroup) only(misses bool) modelGroup {
	out := modelGroup{modelID: g.modelID, modelKey: g.modelKey}
	for _, it := range g.items {
		if it.miss == misses {
			out.items = append(out.items, it)
		}
	}
	return out
}

// planOfferingSync decides, per mapped offering of the provider, whether it
// was listed (and at what price) or missed, grouped by model in a stable
// order. countMisses is true only for a full sync that listed at least one
// model; only then is an offering no row maps to touched, and only to count
// a miss when the listing does not name it (offeringListed): its stored
// upstream id exactly, or its model key only for a row with no stored id.
func planOfferingSync(discovered []DiscoveredModel, offerings []*ProviderModel, listed map[string]DiscoveredModel, countMisses bool) []modelGroup {
	byID := map[uint]*ProviderModel{}
	for _, pm := range offerings {
		byID[pm.ID] = pm
	}
	state := map[uint]*offeringSync{}
	order := []uint{}
	for _, d := range discovered {
		if d.ProviderModelID == nil || byID[*d.ProviderModelID] == nil {
			continue
		}
		id := *d.ProviderModelID
		// The discovered rows and the offerings are two reads. A row is the
		// offering's listing evidence only while both name one upstream id:
		// an admin remap committed between the reads leaves the older read
		// mapping the old id's row to an offering the newer read shows
		// forwarding another id, and that row's price, sighting or absence
		// is not the offering's. The offering then falls to the miss rule
		// below, on its own upstream id and key. The stored id is
		// compared trimmed, as the presence rule (offeringListed) reads it.
		if d.UpstreamModelID != strings.TrimSpace(byID[id].ProviderOriginalModelID) {
			continue
		}
		st := state[id]
		if st == nil {
			st = &offeringSync{offeringID: id}
			state[id] = st
			order = append(order, id)
		}
		if row, ok := listed[d.UpstreamModelID]; ok {
			st.listed = true
			if st.reported == nil && row.ReportedPrice != nil {
				st.reported = row.ReportedPrice
			}
		}
	}
	if countMisses {
		// An offering no discovered row maps to (one the provider stopped
		// listing before inbox sync first ran, so it never got a row) still
		// misses when the listing does not name it (offeringListed): its
		// stored upstream id exactly, or, for a row with none, its model key.
		// Another entry normalizing to a remapped offering's key does not
		// keep it, as in legacy sync.
		listedKeys := map[string]bool{}
		for id, row := range listed {
			listedKeys[id] = true
			if row.SuggestedModelPublicID != nil {
				listedKeys[*row.SuggestedModelPublicID] = true
			}
		}
		for _, pm := range offerings {
			if state[pm.ID] != nil {
				continue
			}
			if offeringListed(pm,
				func(upstream string) bool { _, ok := listed[upstream]; return ok },
				func(key string) bool { return listedKeys[key] }) {
				continue
			}
			state[pm.ID] = &offeringSync{offeringID: pm.ID}
			order = append(order, pm.ID)
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	groups := []modelGroup{}
	index := map[string]int{}
	for _, id := range order {
		st := state[id]
		if !st.listed {
			if !countMisses {
				continue
			}
			st.miss = true
		}
		pm := byID[id]
		st.upstream, st.modelKey = pm.ProviderOriginalModelID, pm.ModelPublicID
		groupKey := "key:" + pm.ModelPublicID
		if pm.ModelCatalogID != nil {
			groupKey = "id:" + strconv.FormatUint(uint64(*pm.ModelCatalogID), 10)
		}
		i, ok := index[groupKey]
		if !ok {
			i = len(groups)
			index[groupKey] = i
			groups = append(groups, modelGroup{modelID: pm.ModelCatalogID, modelKey: pm.ModelPublicID})
		}
		groups[i].items = append(groups[i].items, *st)
	}
	return groups
}

// inboxOutcome counts what a sync changed, for the log line and metrics.
type inboxOutcome struct {
	costs, paused, resumed int
	// alerts are offerings sync left as they were because pausing or
	// resuming them would have left their model key routed to a missing or
	// unbillable offering (lastOfferingAlert.resume tells which).
	alerts []lastOfferingAlert
	// pausedIDs and resumedIDs are logged once the transaction commits.
	pausedIDs, resumedIDs []uint
}

type lastOfferingAlert struct {
	modelID    *uint
	modelKey   string
	offeringID uint
	missed     int
	// resume reports a listed offering left paused; otherwise a missed one
	// left running.
	resume bool
}

// report records the metrics and log lines of committed changes.
// When the sync counted misses, it also sets the provider's at-risk gauge to
// the number of offerings it left running or paused because the change would
// have left their model key routed to a missing or unbillable offering.
func (o *inboxOutcome) report(provider *Provider, countedMisses bool) {
	if countedMisses {
		catalogLastOfferingAtRisk.WithLabelValues(provider.PublicID).Set(float64(len(o.alerts)))
	}
	if o.paused > 0 {
		catalogOfferingPaused.WithLabelValues(PausedReasonMissedSyncs).Add(float64(o.paused))
		log.Warn().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).Interface("offering_ids", o.pausedIDs).
			Str("reason", PausedReasonMissedSyncs).Msg("model discovery: paused offerings the provider stopped listing")
	}
	if o.resumed > 0 {
		catalogOfferingResumed.Add(float64(o.resumed))
		log.Info().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).Interface("offering_ids", o.resumedIDs).
			Msg("model discovery: resumed offerings the provider lists again")
	}
	for _, a := range o.alerts {
		catalogLastOfferingGone.Inc()
		ev := log.Error().Uint("provider_id", provider.ID).Str("provider", provider.DisplayName).
			Uint("offering_id", a.offeringID).Str("model_public_id", a.modelKey).Int("missed_syncs", a.missed)
		if a.modelID != nil {
			ev = ev.Uint("model_id", *a.modelID)
		}
		if a.resume {
			ev.Msg("model discovery: the provider lists a paused offering again, but resuming it would route its model key to an offering with no billing price for every unit admission requires; left it paused")
			continue
		}
		ev.Msg("model discovery: the provider stopped listing an offering, but without it routing would send its model key to no offering or one with no billing price for every unit admission requires; left it running instead of pausing it")
	}
}

// syncModelGroup applies one model's share of a sync in one transaction,
// under the model's lock, reading the offerings again inside it so the
// last-offering check sees what an admin may just have changed. now is this
// sync's listing time.
func (s *ProviderService) syncModelGroup(ctx context.Context, providerID uint, g modelGroup, now time.Time, outcome *inboxOutcome) error {
	in := s.inbox
	if len(g.items) == 0 {
		return nil
	}
	keys := []string{}
	for _, it := range g.items {
		keys = append(keys, it.modelKey)
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var self uint
	if g.modelID != nil {
		self = *g.modelID
	}
	local := inboxOutcome{}
	group := func(ctx context.Context) error {
		local = inboxOutcome{}
		// Lock order, the catalog admin's (LockKeyModels): the row of the
		// group's model and of every other model with a row serving one of
		// the group's keys, FOR UPDATE in ascending id, before any other
		// lock; then, for a group with no model, the model key's offering
		// rows (LockByModelKey); then the providers of every row serving the
		// keys FOR SHARE (ReadKeyRouting). Inference resolves a key across
		// every listed model serving it, so the pause and resume decisions
		// read that whole candidate set, and an admin write to any of those
		// models (which takes the same locks) cannot change it until this
		// transaction ends.
		if err := LockKeyModels(ctx, in.Catalogs, self, func(ctx context.Context) ([]uint, error) {
			return ModelsServingKeys(ctx, in.Offerings, keys)
		}); err != nil {
			return err
		}
		filter := ProviderModelFilter{ModelPublicID: &g.modelKey}
		if g.modelID != nil {
			filter = ProviderModelFilter{ModelCatalogID: g.modelID}
		} else if err := in.Offerings.LockByModelKey(ctx, g.modelKey); err != nil {
			return err
		}
		siblings, err := in.Offerings.FindByFilter(ctx, filter, nil)
		if err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the model's offerings")
		}
		byID := map[uint]*ProviderModel{}
		for _, pm := range siblings {
			byID[pm.ID] = pm
		}
		// The routing of the group's keys, the one candidate set definition
		// the admin guard uses: every row serving each key whatever its
		// model, the listing of their models, and their providers' state
		// locked FOR SHARE in provider-id order, so a provider disable
		// committed before this read is seen and one after it waits for this
		// transaction (a provider update takes no model lock, so the two
		// cannot deadlock). The group's own rows stand for theirs (Adopt),
		// so a pause or resume below is seen by the next decision.
		rt, err := ReadKeyRouting(ctx, in.Offerings, in.Catalogs, s.providerRepo, keys)
		if err != nil {
			return err
		}
		rt.Adopt(siblings)
		priced := []uint{}
		for _, it := range g.items {
			if it.listed && it.reported != nil && byID[it.offeringID] != nil {
				priced = append(priced, it.offeringID)
			}
		}
		open := map[uint][]CostVersion{}
		if len(priced) > 0 {
			if open, err = in.Prices.OpenCosts(ctx, priced); err != nil {
				return err
			}
		}
		// A sync that started later and listed an offering may have reset
		// its count after this sync planned a miss for it, or appended the
		// price it reported, a newer one than this sync's. Its upsert stamped
		// the discovered rows with its later listing time (an upsert never
		// moves that time backwards), so a row seen after now voids the
		// planned miss and this sync's reported price, read here under the
		// model's lock.
		// The same rule guards a reset and a resume: a listing older than the
		// offering's latest sighting, or than the miss that paused it, must
		// not undo what the newer sync decided.
		// Only the rows naming this group's offerings are read
		// (sightingQuery), never every row of the provider.
		var seen []DiscoveredModel
		if len(priced) > 0 || slices.ContainsFunc(g.items, func(it offeringSync) bool {
			pm := byID[it.offeringID]
			return it.miss || (pm != nil && (pm.MissedSyncs != 0 || pm.PausedReason == PausedReasonMissedSyncs))
		}) {
			if q := sightingQuery(g.items, byID); !q.Empty() {
				if seen, err = in.Discovery.ListSightings(ctx, providerID, q); err != nil {
					return err
				}
			}
		}
		counts := map[uint]int{}
		var missed []uint
		for _, it := range g.items {
			pm := byID[it.offeringID]
			if pm == nil || pm.ProviderOriginalModelID != it.upstream || pm.ModelPublicID != it.modelKey {
				// Deleted, moved to another model, or remapped to another
				// upstream id or key since the plan was made: its sighting,
				// reported cost and miss were of what it no longer
				// forwards.
				continue
			}
			if it.miss && sightedAfter(seen, pm, now) {
				continue
			}
			if !it.miss {
				if it.reported != nil && !sightedAfter(seen, pm, now) && syncedCostDiffers(open[pm.ID], *it.reported) {
					if _, err := in.Prices.AppendCost(ctx, CostVersion{
						ProviderModelID: pm.ID, Price: *it.reported, Source: CostSourceSynced, Reason: SyncReasonReported,
					}); err != nil {
						return err
					}
					local.costs++
				}
				if staleSighting(seen, pm, now) {
					continue
				}
				if pm.MissedSyncs != 0 {
					counts[pm.ID] = 0
					pm.MissedSyncs = 0
				}
				if pm.PausedAt != nil && pm.PausedReason == PausedReasonMissedSyncs {
					keeps, err := in.resumeKeepsPriced(ctx, rt, pm)
					if err != nil {
						return err
					}
					if !keeps {
						local.alerts = append(local.alerts, lastOfferingAlert{modelID: g.modelID, modelKey: g.modelKey, offeringID: pm.ID, resume: true})
						continue
					}
					if err := in.Offerings.Resume(ctx, pm.ID); err != nil {
						return err
					}
					pm.PausedAt, pm.PausedReason = nil, ""
					local.resumed++
					local.resumedIDs = append(local.resumedIDs, pm.ID)
				}
				continue
			}
			pm.MissedSyncs++
			counts[pm.ID] = pm.MissedSyncs
			missed = append(missed, pm.ID)
			if pm.MissedSyncs < GoneAfterMissedSyncs || pm.PausedAt != nil {
				continue
			}
			keeps, err := in.pauseKeepsPriced(ctx, rt, pm)
			if err != nil {
				return err
			}
			if !keeps {
				local.alerts = append(local.alerts, lastOfferingAlert{modelID: g.modelID, modelKey: g.modelKey, offeringID: pm.ID, missed: pm.MissedSyncs})
				continue
			}
			at := now
			if err := in.Offerings.Pause(ctx, pm.ID, PausedReasonMissedSyncs, at); err != nil {
				return err
			}
			pm.PausedAt, pm.PausedReason = &at, PausedReasonMissedSyncs
			local.paused++
			local.pausedIDs = append(local.pausedIDs, pm.ID)
		}
		if len(counts) > 0 {
			if err := in.Offerings.SetMissedSyncs(ctx, counts); err != nil {
				return err
			}
		}
		// Each applied miss records its listing time, so an older listing
		// that names the offering and finishes later does not reset it
		// (staleSighting).
		return in.Offerings.SetMissListedAt(ctx, missed, now)
	}
	// A model that started serving one of the keys between the read that
	// chose the locks and the reread under them was not locked; the group is
	// rolled back and run again, which locks it in order.
	var err error
	for attempt := 1; ; attempt++ {
		err = in.Tx.Do(ctx, group)
		if !errors.Is(err, ErrKeyModelsChanged) || attempt == keyModelsAttempts {
			break
		}
	}
	if err != nil {
		return err
	}
	if local.paused > 0 || local.resumed > 0 {
		// The repository bumped the catalog version inside the transaction,
		// before commit, so a resolution read in between can have cached the
		// old state under the new version. Bump again now that the pause or
		// resume is visible, and clear the pricing caches, as the catalog
		// admin service does after its commits.
		NoteCatalogWrite()
	}
	if (local.costs > 0 || local.paused > 0 || local.resumed > 0) && in.Invalidate != nil {
		// Cleared after each committed group that wrote, not once at the
		// end of the sync: a later group's error then cannot leave a
		// committed cost (or pause, or resume) behind stale caches.
		in.Invalidate()
	}
	outcome.costs += local.costs
	outcome.paused += local.paused
	outcome.resumed += local.resumed
	outcome.alerts = append(outcome.alerts, local.alerts...)
	outcome.pausedIDs = append(outcome.pausedIDs, local.pausedIDs...)
	outcome.resumedIDs = append(outcome.resumedIDs, local.resumedIDs...)
	return nil
}

// keyModelsAttempts bounds how often a sync group is run again after a model
// started serving one of its keys while it took its locks
// (ErrKeyModelsChanged).
const keyModelsAttempts = 3

// resumeKeepsPriced is the resume decision: the legacy rule
// (resumeKeepsRoutedBillable) until PRICE_SOURCE=offerings; then a resume
// that makes pm routable needs pm priced from its own versions
// (OfferingProblems, the boot preflight's rule), and provider_models.pricing
// is not read.
func (in InboxSync) resumeKeepsPriced(ctx context.Context, rt *KeyRouting, pm *ProviderModel) (bool, error) {
	if in.OfferingProblems != nil {
		problems, offerings, err := in.OfferingProblems(ctx, []*ProviderModel{pm})
		if err != nil {
			return false, err
		}
		if offerings {
			routable := pm.Active && rt.Active[pm.ProviderID] && rt.Candidate(pm)
			return !routable || len(problems[pm.ID]) == 0, nil
		}
	}
	return resumeKeepsRoutedBillable(rt, pm), nil
}

// pauseKeepsPriced is the pause decision: the legacy rule
// (pauseKeepsRoutedBillable) until PRICE_SOURCE=offerings; then a pause
// must leave the key another offering to route to and, when the key had an
// offering priced from its versions, another priced one: inference routes
// only to those (pricesource.Candidate, D-6a1), so an unpriced sibling is
// no replacement. The key's candidates'
// versions are read in one statement in the sync's transaction.
func (in InboxSync) pauseKeepsPriced(ctx context.Context, rt *KeyRouting, pm *ProviderModel) (bool, error) {
	if in.OfferingProblems != nil {
		key := pm.ModelPublicID
		candidates := rt.Candidates(key)
		problems, offerings, err := in.OfferingProblems(ctx, candidates)
		if err != nil {
			return false, err
		}
		if offerings {
			if !pm.Eligible() || !rt.Active[pm.ProviderID] || !rt.Candidate(pm) {
				return true, nil
			}
			if rt.Routed(key, pm.ID) == nil {
				return false, nil
			}
			priced := func(except uint) bool {
				for _, row := range candidates {
					if row.ID != except && row.Eligible() && rt.Active[row.ProviderID] && len(problems[row.ID]) == 0 {
						return true
					}
				}
				return false
			}
			return !priced(0) || priced(pm.ID), nil
		}
	}
	return pauseKeepsRoutedBillable(rt, pm), nil
}

// pauseKeepsRoutedBillable reports whether sync may pause pm for missed
// syncs: pm serves nothing (not eligible: inactive, paused or on an inactive
// provider; or not a routing candidate, its model being a draft or retired),
// or the offering legacy routing would select for its model key without it
// exists and is billable. Routing selects among the key's whole inference
// candidate set (KeyRouting.Routed): the eligible rows of every listed model
// serving the key and of none, not only pm's model's, since legacy sync can
// attach one key to several models. Inference resolves a request by model
// key and admission refuses a request on the selected offering when its
// price misses a unit the request needs, without trying a sibling, so a
// billable sibling that routing does not select is no replacement.
//
// Billable is judged at the price admission charges (AdmissionBillable): the
// offering's own legacy price, else the model-wide rate of its key over
// every active row serving the key, whatever its provider's state, its
// paused state or its model (KeyRouting.RateRows). Pausing or resuming changes
// no row's active flag, so the rate is the same before and after.
func pauseKeepsRoutedBillable(rt *KeyRouting, pm *ProviderModel) bool {
	if !pm.Eligible() || !rt.Active[pm.ProviderID] || !rt.Candidate(pm) {
		return true
	}
	return AdmissionBillable(rt.Routed(pm.ModelPublicID, pm.ID), rt.RateRows(pm.ModelPublicID, 0))
}

// resumeKeepsRoutedBillable reports whether sync may resume pm, paused for
// missed syncs and listed again: the offering routing selects for its model
// key among the key's whole candidate set once pm serves again is billable,
// or the key had no billable selected offering before, so the resume breaks
// nothing that worked. Both are judged at the price admission charges, as
// for pauseKeepsRoutedBillable.
func resumeKeepsRoutedBillable(rt *KeyRouting, pm *ProviderModel) bool {
	key := pm.ModelPublicID
	rows := rt.RateRows(key, 0)
	if !AdmissionBillable(rt.Routed(key, pm.ID), rows) {
		return true
	}
	resumed := *pm
	resumed.PausedAt, resumed.PausedReason = nil, ""
	candidates := rt.Candidates(key)
	after := make([]*ProviderModel, 0, len(candidates))
	for _, other := range candidates {
		if other.ID == pm.ID {
			other = &resumed
		}
		after = append(after, other)
	}
	return AdmissionBillable(RoutedOffering(after, rt.Active, key, 0), rows)
}

// sightingQuery names the offerings of items, as read under the lock (byID),
// for ListSightings, with exactly the inputs sightedAfter's presence rule
// (offeringListed) compares: an offering's trimmed stored upstream id as an
// upstream id; for one with no stored id, its model key both as an upstream
// id and as a suggested key. Rows mapped to its id are read too, though only
// that evidence counts. An item whose offering is gone is left out; the loop
// skips it too.
func sightingQuery(items []offeringSync, byID map[uint]*ProviderModel) SightingQuery {
	q := SightingQuery{}
	add := func(list *[]string, v string) {
		if v != "" && !slices.Contains(*list, v) {
			*list = append(*list, v)
		}
	}
	for _, it := range items {
		pm := byID[it.offeringID]
		if pm == nil {
			continue
		}
		q.OfferingIDs = append(q.OfferingIDs, pm.ID)
		offeringListed(pm,
			func(upstream string) bool { add(&q.UpstreamIDs, upstream); return false },
			func(key string) bool { add(&q.UpstreamIDs, key); add(&q.ModelKeys, key); return false })
	}
	sort.Slice(q.OfferingIDs, func(i, j int) bool { return q.OfferingIDs[i] < q.OfferingIDs[j] })
	sort.Strings(q.UpstreamIDs)
	sort.Strings(q.ModelKeys)
	return q
}

// sightedAfter reports whether a discovered row seen after since shows the
// offering listed, by the one presence rule (offeringListed): its stored
// upstream id exactly, whatever offering the row is mapped to, or, for an
// offering with no stored upstream id, its model key (the row's upstream id
// or suggested key). A newer same-key row of another upstream id, or a row
// still mapped to it under an old upstream id, is not a sighting.
func sightedAfter(rows []DiscoveredModel, pm *ProviderModel, since time.Time) bool {
	for _, d := range rows {
		if !d.LastSeenAt.After(since) {
			continue
		}
		if offeringListed(pm,
			func(upstream string) bool { return d.UpstreamModelID == upstream },
			func(key string) bool {
				return d.UpstreamModelID == key || (d.SuggestedModelPublicID != nil && *d.SuggestedModelPublicID == key)
			}) {
			return true
		}
	}
	return false
}

// staleSighting reports whether this sync's listing of pm, at now, is older
// than what a newer sync already applied: a sighting after now, a missed
// sync whose listing started after now (LastMissListedAt, stamped when the
// miss was applied, the first one included), or a pause for missed syncs
// stamped after now. Such a listing must neither reset the miss count nor
// resume the offering.
func staleSighting(rows []DiscoveredModel, pm *ProviderModel, now time.Time) bool {
	if pm.LastMissListedAt != nil && pm.LastMissListedAt.After(now) {
		return true
	}
	if pm.PausedAt != nil && pm.PausedReason == PausedReasonMissedSyncs && pm.PausedAt.After(now) {
		return true
	}
	return sightedAfter(rows, pm, now)
}

// syncedCostDiffers reports whether reported differs, by the canonical
// price hash, from the offering's open synced cost (or there is none).
func syncedCostDiffers(open []CostVersion, reported Pricing) bool {
	for _, v := range open {
		if v.Source == CostSourceSynced {
			return PricingHash(v.Price.Lines) != PricingHash(reported.Lines)
		}
	}
	return true
}
