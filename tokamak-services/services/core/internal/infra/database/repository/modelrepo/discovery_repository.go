package modelrepo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// DiscoveryRepository stores what providers' syncs listed, with plain
// GORM on the transaction-aware handle.
type DiscoveryRepository struct {
	db *transaction.Database
}

var _ domainmodel.DiscoveryRepository = (*DiscoveryRepository)(nil)

func NewDiscoveryRepository(db *transaction.Database) *DiscoveryRepository {
	return &DiscoveryRepository{db: db}
}

func (r *DiscoveryRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// Upsert writes one statement for the batch. A later row with the same
// (provider, upstream id) wins, because one INSERT ... ON CONFLICT cannot
// touch a row twice. A stored row is updated only by a sighting at least as
// recent as its last_seen_at: a sync that listed earlier but writes later
// (another replica, a stalled request) never moves last_seen_at backwards or
// replaces a newer listing's payload and price, which the stale-miss and
// stale-price checks rely on.
func (r *DiscoveryRepository) Upsert(ctx context.Context, rows []domainmodel.DiscoveredModel) error {
	if len(rows) == 0 {
		return nil
	}
	rows, err := r.capRaw(ctx, rows)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	type key struct {
		provider uint
		upstream string
	}
	index := map[key]int{}
	batch := make([]*dbschema.ProviderDiscoveredModel, 0, len(rows))
	for _, m := range rows {
		if m.FirstSeenAt.IsZero() {
			m.FirstSeenAt = now
		}
		if m.LastSeenAt.IsZero() {
			m.LastSeenAt = now
		}
		row, err := dbschema.NewSchemaProviderDiscoveredModel(m)
		if err != nil {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to encode discovered model", err, "2d499c81-b436-472a-be4c-40bab08dff14")
		}
		row.ID = 0
		k := key{m.ProviderID, m.UpstreamModelID}
		if i, seen := index[k]; seen {
			batch[i] = row
			continue
		}
		index[k] = len(batch)
		batch = append(batch, row)
	}
	// One lock order for every batch: the statement locks the rows it
	// updates in the order of its VALUES, so two syncs listing the same ids
	// in different orders would otherwise each lock one row and wait for the
	// other's (a deadlock).
	slices.SortFunc(batch, func(a, b *dbschema.ProviderDiscoveredModel) int {
		if c := cmp.Compare(a.ProviderID, b.ProviderID); c != 0 {
			return c
		}
		return strings.Compare(a.UpstreamModelID, b.UpstreamModelID)
	})
	defer domainmodel.NoteCatalogWrite()
	err = r.conn(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "provider_id"}, {Name: "upstream_model_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"raw", "reported_price", "reported_limits", "suggested_model_public_id", "last_seen_at"}),
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "provider_discovered_models.last_seen_at <= excluded.last_seen_at"},
		}},
	}).Create(&batch).Error
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to upsert discovered models", err, "6d1d4818-ca80-44e6-9e94-d2215ddcedb9")
	}
	return nil
}

// capRaw replaces oversized or invalid raw payloads with a marker. The size
// that counts is the one the column check measures, the uncompressed jsonb
// size, which can exceed the text length; PostgreSQL measures it for every
// payload in one query. A NUL escape is valid JSON that jsonb cannot store
// and would fail that one query, and so the whole batch; it is replaced
// first (replaceNULEscapes).
func (r *DiscoveryRepository) capRaw(ctx context.Context, rows []domainmodel.DiscoveredModel) ([]domainmodel.DiscoveredModel, error) {
	out := make([]domainmodel.DiscoveredModel, len(rows))
	copy(out, rows)
	var measure []string
	var at []int
	for i := range out {
		if json.Valid(out[i].Raw) {
			out[i].Raw = replaceNULEscapes(out[i].Raw)
		}
		raw := out[i].Raw
		if len(raw) > 0 && len(raw) <= domainmodel.MaxDiscoveredRawBytes && json.Valid(raw) {
			measure = append(measure, string(raw))
			at = append(at, i)
		}
	}
	stored := make([]int, len(out))
	for i := range out {
		stored[i] = len(out[i].Raw)
	}
	if len(measure) > 0 {
		var sizes []struct {
			Ord  int
			Size int
		}
		if err := r.conn(ctx).Raw(`SELECT ord, pg_column_size(r::jsonb) AS size FROM unnest(?::text[]) WITH ORDINALITY AS t(r, ord)`,
			pq.StringArray(measure)).Scan(&sizes).Error; err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to measure discovered payloads", err, "c1208efe-808e-46fa-91f3-235fcab47f7a")
		}
		for _, s := range sizes {
			if s.Ord >= 1 && s.Ord <= len(at) {
				stored[at[s.Ord-1]] = s.Size
			}
		}
	}
	for i := range out {
		out[i].Raw = domainmodel.CapDiscoveredRaw(out[i].ProviderID, out[i].UpstreamModelID, out[i].Raw, stored[i])
	}
	return out, nil
}

// replaceNULEscapes rewrites every \u0000 escape inside a JSON string of raw,
// valid JSON, as \ufffd (the replacement character, same length).
// PostgreSQL's jsonb has no representation for U+0000. An escaped backslash
// followed by the text u0000 is left alone. raw is returned as is when it
// has no such escape.
func replaceNULEscapes(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`\u`)) {
		return raw
	}
	var out []byte
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '"':
			inString = !inString
		case inString && c == '\\' && i+1 < len(raw):
			if raw[i+1] == 'u' && i+5 < len(raw) && string(raw[i+2:i+6]) == "0000" {
				if out == nil {
					out = append(make([]byte, 0, len(raw)), raw[:i]...)
				}
				out = append(out, `\ufffd`...)
				i += 5
				continue
			}
			// Any other escape, \" and \\ included, is copied whole.
			if out != nil {
				out = append(out, c, raw[i+1])
			}
			i++
			continue
		}
		if out != nil {
			out = append(out, c)
		}
	}
	if out == nil {
		return raw
	}
	return out
}

func (r *DiscoveryRepository) ListByProvider(ctx context.Context, providerID uint) ([]domainmodel.DiscoveredModel, error) {
	var rows []dbschema.ProviderDiscoveredModel
	if err := r.conn(ctx).Where("provider_id = ?", providerID).Order("upstream_model_id").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to list discovered models", err, "9b51d13b-adba-467c-bd5a-9caf70180d76")
	}
	out := make([]domainmodel.DiscoveredModel, 0, len(rows))
	for i := range rows {
		m, err := rows[i].EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode discovered model", err, "cd3aa87d-0891-4cbf-892b-6fdc447fe98c")
		}
		out = append(out, m)
	}
	return out, nil
}

// sightingColumns are the columns a stale-sighting check reads; the raw
// payload and reported price are not decoded.
var sightingColumns = []string{"provider_model_id", "upstream_model_id", "suggested_model_public_id", "last_seen_at"}

// ListSightings reads only the provider's rows that name an offering of q:
// mapped to one of its ids, with one of its upstream ids, or suggesting one
// of its model keys, and only the columns sightedAfter needs.
func (r *DiscoveryRepository) ListSightings(ctx context.Context, providerID uint, q domainmodel.SightingQuery) ([]domainmodel.DiscoveredModel, error) {
	if q.Empty() {
		return nil, nil
	}
	var rows []dbschema.ProviderDiscoveredModel
	if err := r.conn(ctx).Select(sightingColumns).
		Where("provider_id = ?", providerID).
		Where(r.conn(ctx).Where("provider_model_id IN ?", nonEmptyUints(q.OfferingIDs)).
			Or("upstream_model_id IN ?", nonEmptyStrings(q.UpstreamIDs)).
			Or("suggested_model_public_id IN ?", nonEmptyStrings(q.ModelKeys))).
		Order("upstream_model_id").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to list sightings", err, "4c7e1a92-6b3d-4f08-9e25-d1a8b7c3f064")
	}
	out := make([]domainmodel.DiscoveredModel, 0, len(rows))
	for _, row := range rows {
		out = append(out, domainmodel.DiscoveredModel{ProviderID: providerID, ProviderModelID: row.ProviderModelID,
			UpstreamModelID: row.UpstreamModelID, SuggestedModelPublicID: row.SuggestedModelPublicID, LastSeenAt: row.LastSeenAt})
	}
	return out, nil
}

// nonEmptyUints and nonEmptyStrings keep an IN list valid when empty: no id
// is 0 and no stored id or key is empty, so the placeholder matches nothing.
func nonEmptyUints(v []uint) []uint {
	if len(v) == 0 {
		return []uint{0}
	}
	return v
}

func nonEmptyStrings(v []string) []string {
	if len(v) == 0 {
		return []string{""}
	}
	return v
}

func (r *DiscoveryRepository) FindByID(ctx context.Context, id uint) (*domainmodel.DiscoveredModel, error) {
	var rows []dbschema.ProviderDiscoveredModel
	if err := r.conn(ctx).Where("id = ?", id).Limit(1).Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read discovered model", err, "31260e03-8968-49e0-a536-b7113a4e5531")
	}
	if len(rows) == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "discovered model not found", nil, "ddc16cac-e8b3-4df8-bbce-dfe23828afbc")
	}
	m, err := rows[0].EtoD()
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode discovered model", err, "4b24aca4-520e-465b-aec2-2e3b4f8a003d")
	}
	return &m, nil
}

// inboxScan is one row of the inbox query: the discovered row, its offering's
// sync state, the cost in force before sync (eff_*), the newest synced cost
// (syn_*) and the price-changed view's fallback baselines.
type inboxScan struct {
	dbschema.ProviderDiscoveredModel
	PmMissedSyncs    *int
	PmPausedAt       *time.Time
	EffID            *uint
	EffPrice         datatypes.JSON
	EffSource        *string
	EffEffectiveFrom *time.Time
	EffSupersededAt  *time.Time
	EffCreatedBy     *uint
	EffReason        *string
	SynID            *uint
	SynPrice         datatypes.JSON
	SynEffectiveFrom *time.Time
	SynSupersededAt  *time.Time
	SynCreatedBy     *uint
	SynReason        *string
	// AckPrice is the acknowledged cost version's price; PrevPrice the
	// synced version before the newest. They are the price-changed view's
	// baselines when the offering has no manual or legacy cost.
	AckPrice  datatypes.JSON
	PrevPrice datatypes.JSON
}

// inboxQuery joins each discovered row to its live offering; the cost in
// force before sync (eff: open manual, else open legacy, else, only when the
// offering has neither, open synced); the newest synced cost version (syn);
// the acknowledged version's price (ack) and the synced version before syn
// (prev).
const inboxQuery = `
SELECT d.*,
       pm.missed_syncs AS pm_missed_syncs, pm.paused_at AS pm_paused_at,
       eff.id AS eff_id, eff.price AS eff_price, eff.source AS eff_source,
       eff.effective_from AS eff_effective_from, eff.superseded_at AS eff_superseded_at,
       eff.created_by AS eff_created_by, eff.reason AS eff_reason,
       syn.id AS syn_id, syn.price AS syn_price,
       syn.effective_from AS syn_effective_from, syn.superseded_at AS syn_superseded_at,
       syn.created_by AS syn_created_by, syn.reason AS syn_reason,
       ack.price AS ack_price, prev.price AS prev_price
  FROM provider_discovered_models d
  LEFT JOIN provider_models pm ON pm.id = d.provider_model_id AND pm.deleted_at IS NULL
  LEFT JOIN LATERAL (
        SELECT c.* FROM offering_costs c
         WHERE c.provider_model_id = d.provider_model_id AND c.superseded_at IS NULL
         ORDER BY CASE c.source WHEN 'manual' THEN 0 WHEN 'legacy' THEN 1 ELSE 2 END
         LIMIT 1) eff ON true
  LEFT JOIN LATERAL (
        SELECT c.* FROM offering_costs c
         WHERE c.provider_model_id = d.provider_model_id AND c.source = 'synced'
         ORDER BY c.effective_from DESC, c.id DESC
         LIMIT 1) syn ON true
  LEFT JOIN offering_costs ack ON ack.id = d.acknowledged_cost_version_id
  LEFT JOIN LATERAL (
        SELECT c.price FROM offering_costs c
         WHERE c.provider_model_id = d.provider_model_id AND c.source = 'synced' AND c.id <> syn.id
         ORDER BY c.effective_from DESC, c.id DESC
         LIMIT 1) prev ON true
 WHERE (?::bigint IS NULL OR d.provider_id = ?::bigint)
   AND %s
 ORDER BY d.provider_id, d.upstream_model_id`

// ListView runs one inbox view. "Price changed" lists a mapped row whose
// newest synced version is unacknowledged and prices differently, by
// domainmodel.PricingHash (the hash sync uses), from a baseline: the manual or
// legacy cost in force when there is one (so a synced cost on a backfilled
// offering still shows); else the acknowledged version; else the synced
// version before it.
func (r *DiscoveryRepository) ListView(ctx context.Context, view domainmodel.InboxView, providerID *uint) ([]domainmodel.InboxRow, error) {
	var where string
	switch view {
	case domainmodel.InboxViewNew:
		where = `d.provider_model_id IS NULL AND d.ignored_at IS NULL`
	case domainmodel.InboxViewPriceChanged:
		where = `pm.id IS NOT NULL AND syn.id IS NOT NULL AND syn.id IS DISTINCT FROM d.acknowledged_cost_version_id`
	case domainmodel.InboxViewGone:
		where = fmt.Sprintf(`pm.id IS NOT NULL AND pm.missed_syncs >= %d`, domainmodel.GoneAfterMissedSyncs)
	default:
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "unknown inbox view", nil, "290257f9-9de6-46b5-8f78-dead1275c317")
	}
	var scans []inboxScan
	if err := r.conn(ctx).Raw(fmt.Sprintf(inboxQuery, where), providerID, providerID).Scan(&scans).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read discovery inbox", err, "4a79e86e-55b6-4c2c-9955-4ca810e936eb")
	}
	out := make([]domainmodel.InboxRow, 0, len(scans))
	for i := range scans {
		row, err := scans[i].toDomain()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode discovery inbox row", err, "245f4ffb-1ac7-400f-87ac-7763c62a8414")
		}
		if view == domainmodel.InboxViewPriceChanged {
			changed, err := scans[i].priceChanged(row)
			if err != nil {
				return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode discovery inbox baseline", err, "9d2e6b14-5a7f-4c38-8e0b-71f3a6c9d425")
			}
			if !changed {
				continue
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// priceChanged reports whether the row's newest synced cost prices
// differently from its baseline (see ListView). With no baseline (the only
// synced version, never acknowledged, on an offering with no other cost)
// there is nothing to compare, so no change.
func (s *inboxScan) priceChanged(row domainmodel.InboxRow) (bool, error) {
	if row.NewestSyncedCost == nil {
		return false, nil
	}
	var baseline []domainmodel.PriceLine
	switch {
	case row.EffectiveCost != nil && row.EffectiveCost.Source != domainmodel.CostSourceSynced:
		baseline = row.EffectiveCost.Price.Lines
	case len(s.AckPrice) > 0:
		p, err := decodeCostPrice(s.AckPrice)
		if err != nil {
			return false, err
		}
		baseline = p.Lines
	case len(s.PrevPrice) > 0:
		p, err := decodeCostPrice(s.PrevPrice)
		if err != nil {
			return false, err
		}
		baseline = p.Lines
	default:
		return false, nil
	}
	return domainmodel.PricingHash(row.NewestSyncedCost.Price.Lines) != domainmodel.PricingHash(baseline), nil
}

func decodeCostPrice(raw datatypes.JSON) (domainmodel.Pricing, error) {
	c := dbschema.OfferingCost{Price: raw, Source: string(domainmodel.CostSourceSynced)}
	v, err := c.EtoD()
	if err != nil {
		return domainmodel.Pricing{}, err
	}
	return v.Price, nil
}

func (s *inboxScan) toDomain() (domainmodel.InboxRow, error) {
	d, err := s.EtoD()
	if err != nil {
		return domainmodel.InboxRow{}, err
	}
	row := domainmodel.InboxRow{DiscoveredModel: d, PausedAt: s.PmPausedAt}
	if s.PmMissedSyncs != nil {
		row.MissedSyncs = *s.PmMissedSyncs
	}
	if s.EffID != nil {
		v := dbschema.OfferingCost{ID: *s.EffID, Price: s.EffPrice, SupersededAt: s.EffSupersededAt, CreatedBy: s.EffCreatedBy}
		v.ProviderModelID = derefUint(d.ProviderModelID)
		v.Source, v.Reason = derefStr(s.EffSource), derefStr(s.EffReason)
		if s.EffEffectiveFrom != nil {
			v.EffectiveFrom = *s.EffEffectiveFrom
		}
		cv, err := v.EtoD()
		if err != nil {
			return domainmodel.InboxRow{}, err
		}
		row.EffectiveCost = &cv
	}
	if s.SynID != nil {
		v := dbschema.OfferingCost{ID: *s.SynID, Price: s.SynPrice, SupersededAt: s.SynSupersededAt, CreatedBy: s.SynCreatedBy,
			Source: string(domainmodel.CostSourceSynced), Reason: derefStr(s.SynReason)}
		v.ProviderModelID = derefUint(d.ProviderModelID)
		if s.SynEffectiveFrom != nil {
			v.EffectiveFrom = *s.SynEffectiveFrom
		}
		cv, err := v.EtoD()
		if err != nil {
			return domainmodel.InboxRow{}, err
		}
		row.NewestSyncedCost = &cv
	}
	return row, nil
}

// SetMapped is one conditional UPDATE: a concurrent map of the same row
// blocks on the row lock and then finds it mapped.
func (r *DiscoveryRepository) SetMapped(ctx context.Context, id, providerModelID uint) (bool, error) {
	defer domainmodel.NoteCatalogWrite()
	res := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).
		Where("id = ? AND provider_model_id IS NULL", id).
		UpdateColumn("provider_model_id", providerModelID)
	if res.Error != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update discovered model", res.Error, "7fa1cfb5-1e61-432f-b6d0-aa759685ca7e")
	}
	if res.RowsAffected == 1 {
		return true, nil
	}
	var n int64
	if err := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).Where("id = ?", id).Count(&n).Error; err != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read discovered model", err, "3a8c51e2-7d04-4f9b-b6e1-0c92d57a4f18")
	}
	if n == 0 {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "discovered model not found", nil, "61794e2c-5be0-44ec-930c-8237247b2ea4")
	}
	return false, nil
}

// MapIfOpen is one conditional UPDATE, so an admin's map or ignore that
// lands after sync read the row is never overwritten.
func (r *DiscoveryRepository) MapIfOpen(ctx context.Context, id, providerModelID uint) (bool, error) {
	defer domainmodel.NoteCatalogWrite()
	res := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).
		Where("id = ? AND provider_model_id IS NULL AND ignored_at IS NULL", id).
		UpdateColumn("provider_model_id", providerModelID)
	if res.Error != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to map discovered model", res.Error, "f6f877c6-f694-4679-be30-4644e601caa5")
	}
	return res.RowsAffected == 1, nil
}

// UnmapOffering is one UPDATE; it may match no row.
func (r *DiscoveryRepository) UnmapOffering(ctx context.Context, providerModelID uint) error {
	defer domainmodel.NoteCatalogWrite()
	res := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).
		Where("provider_model_id = ?", providerModelID).
		UpdateColumn("provider_model_id", nil)
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to unmap discovered models", res.Error, "9d4c2b7e-6a15-4f83-b0e9-27c5a1d8f364")
	}
	return nil
}

// SetIgnored is one conditional UPDATE, so a concurrent ignore of the same
// row waits for the first's row lock and then matches nothing: zero rows on
// a row that exists is an ignore already done (false), never a second
// timestamp.
func (r *DiscoveryRepository) SetIgnored(ctx context.Context, id uint) (bool, error) {
	defer domainmodel.NoteCatalogWrite()
	res := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).
		Where("id = ? AND ignored_at IS NULL", id).
		UpdateColumn("ignored_at", time.Now().UTC())
	if res.Error != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update discovered model", res.Error, "e788702c-7a6a-4ad4-89c8-85bb60022769")
	}
	if res.RowsAffected == 1 {
		return true, nil
	}
	var n int64
	if err := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).Where("id = ?", id).Count(&n).Error; err != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read discovered model", err, "4c7e19a2-3b85-4d60-9f1e-a2d8c6b05e37")
	}
	if n == 0 {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "discovered model not found", nil, "cb3bda07-c452-4920-98b4-e6bcbc87db9d")
	}
	return false, nil
}

func (r *DiscoveryRepository) SetAcknowledgedCost(ctx context.Context, id, costVersionID uint) error {
	return r.set(ctx, id, map[string]any{"acknowledged_cost_version_id": costVersionID},
		"be2abd95-650c-474a-a615-8391ea46ae5e", "045ff2cd-56d0-49c4-97f6-f89461abc975")
}

func (r *DiscoveryRepository) set(ctx context.Context, id uint, cols map[string]any, dbErrUUID, notFoundUUID string) error {
	defer domainmodel.NoteCatalogWrite()
	res := r.conn(ctx).Model(&dbschema.ProviderDiscoveredModel{}).Where("id = ?", id).UpdateColumns(cols)
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update discovered model", res.Error, dbErrUUID)
	}
	if res.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "discovered model not found", nil, notFoundUUID)
	}
	return nil
}

func derefUint(p *uint) uint {
	if p == nil {
		return 0
	}
	return *p
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
