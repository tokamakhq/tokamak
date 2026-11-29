package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"unicode/utf8"

	"github.com/lib/pq"

	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/routingcost"
)

// tables qualifies table names with the validated schema.
type tables struct{ schema string }

func (t tables) pm() string  { return t.schema + ".provider_models" }
func (t tables) mc() string  { return t.schema + ".model_catalogs" }
func (t tables) oc() string  { return t.schema + ".offering_costs" }
func (t tables) msp() string { return t.schema + ".model_sell_prices" }
func (t tables) pv() string  { return t.schema + ".providers" }

// row is one offering of the key being processed.
type row struct {
	id            uint
	kind          string
	catalogID     *uint
	catalogAlive  bool // the linked catalog exists and is not soft-deleted
	pricing       domainmodel.Pricing
	pricingSource string
	active        bool
	position      *int
	displayName   string
	// backfilled: offerings_backfilled_at is set, so this command processed
	// the row. Completion is never read from position, which the catalog
	// admin writes too (a reorder, a map).
	backfilled bool
	// routable: inference can select the row today, by the catalog admin's
	// rule (catalogadmin.EligibleOfferings: active, not paused, on an active
	// provider).
	routable bool
}

func (r row) priced() bool { return len(r.pricing.Lines) > 0 }

type keyState struct {
	key  string
	rows []row // id order
	// locked are the model rows locked FOR UPDATE before the key's rows
	// (lockCatalogs).
	locked map[uint]bool
}

// errCatalogsMoved is returned when a row of the key, or the model with the
// key's public id, is not among the models lockCatalogs locked: a link,
// remap or model create committed between the two locks. The transaction is
// rolled back and the key retried (processKey), never written with a model
// it does not hold the lock of.
var errCatalogsMoved = errors.New("a row of the key changed model while the key was being locked")

// lockCatalogs locks FOR UPDATE, in id order, every model the key's rows are
// linked to and the model with the key's public id, the one unlinked rows are
// linked to. It runs before loadKey locks the rows: the catalog admin takes a
// model's row lock before its offerings' rows, and a sell price, cost or link
// written here needs the model row (a sell version's foreign key takes FOR
// KEY SHARE on it), so taking the model locks first is the one order both
// follow; the reverse deadlocked with an admin sell edit.
//
// A dry run (prelocked) already holds every model lockAllCatalogs found, and
// the locks of the keys it ran before: a wait here could close a cycle with
// a transaction holding a model created since, so it takes the models with
// NOWAIT and fails instead of waiting.
func lockCatalogs(ctx context.Context, tx *sql.Tx, t tables, key string, prelocked bool) (map[uint]bool, error) {
	wait := ""
	if prelocked {
		wait = " NOWAIT"
	}
	return lockCatalogIDs(ctx, tx, fmt.Sprintf(`
		SELECT id FROM %s
		 WHERE public_id = $1
		    OR id IN (SELECT model_catalog_id FROM %s WHERE model_public_id = $1 AND deleted_at IS NULL)
		 ORDER BY id
		   FOR UPDATE%s`, t.mc(), t.pm(), wait), key)
}

// lockAllCatalogs locks every model FOR UPDATE, in id order, for a dry run.
// A dry run keeps one transaction, and every lock it takes, across all keys,
// so ordering the model locks within each key orders nothing across the run:
// holding a model of an earlier key while waiting on a lower-id one of a
// later key deadlocked with an admin edit locking them in id order. Taken
// before the first key, the whole model set is locked in the catalog admin's
// order, before any offering row; the dry run blocks model edits until it
// rolls back.
func lockAllCatalogs(ctx context.Context, tx *sql.Tx, t tables) error {
	_, err := lockCatalogIDs(ctx, tx, fmt.Sprintf(`SELECT id FROM %s ORDER BY id FOR UPDATE`, t.mc()))
	return err
}

// lockCatalogIDs runs a locking SELECT of model ids and returns the ids.
func lockCatalogIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[uint]bool, error) {
	rs, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	locked := map[uint]bool{}
	for rs.Next() {
		var id uint
		if err := rs.Scan(&id); err != nil {
			return nil, err
		}
		locked[id] = true
	}
	return locked, rs.Err()
}

// unprocessed: no row of the key was backfilled yet.
func (k keyState) unprocessed() bool {
	return !slices.ContainsFunc(k.rows, func(r row) bool { return r.backfilled })
}

// processed: every row of the key was backfilled.
func (k keyState) processed() bool {
	return !slices.ContainsFunc(k.rows, func(r row) bool { return !r.backfilled })
}

// loadKey locks the key's models (lockCatalogs; prelocked on a dry run),
// then reads and locks the key's live rows, in id order. A row linked to a model that was not locked
// returns errCatalogsMoved.
func loadKey(ctx context.Context, tx *sql.Tx, t tables, key string, prelocked bool) (keyState, error) {
	locked, err := lockCatalogs(ctx, tx, t, key, prelocked)
	if err != nil {
		return keyState{}, err
	}
	k, err := loadRows(ctx, tx, t, key)
	if err != nil {
		return keyState{}, err
	}
	k.locked = locked
	for _, r := range k.rows {
		if r.catalogID != nil && !locked[*r.catalogID] {
			return keyState{}, errCatalogsMoved
		}
	}
	return k, nil
}

// loadRows reads and locks the key's live rows, in id order. A provider is
// read without a lock: a row's routability decides only which price seeds a
// model's default, and every row keeps its own price as an override where
// that default differs, so a provider toggled meanwhile changes no charge.
func loadRows(ctx context.Context, tx *sql.Tx, t tables, key string) (keyState, error) {
	rs, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT pm.id, pm.provider_id, pm.kind, pm.model_catalog_id, mc.id IS NOT NULL, pm.pricing, pm.pricing_source,
		       pm.active, pm.paused_at, pm.route_position, pm.model_display_name,
		       pm.offerings_backfilled_at IS NOT NULL, COALESCE(p.active, false)
		  FROM %s pm
		  LEFT JOIN %s mc ON mc.id = pm.model_catalog_id AND mc.deleted_at IS NULL
		  LEFT JOIN %s p ON p.id = pm.provider_id AND p.deleted_at IS NULL
		 WHERE pm.model_public_id = $1 AND pm.deleted_at IS NULL
		 ORDER BY pm.id
		   FOR UPDATE OF pm`, t.pm(), t.mc(), t.pv()), key)
	if err != nil {
		return keyState{}, err
	}
	defer rs.Close()
	k := keyState{key: key}
	var offerings []*domainmodel.ProviderModel
	providerActive := map[uint]bool{}
	for rs.Next() {
		var r row
		var providerID uint
		var catalogID sql.NullInt64
		var position sql.NullInt64
		var pausedAt sql.NullTime
		var pricing []byte
		var active bool
		if err := rs.Scan(&r.id, &providerID, &r.kind, &catalogID, &r.catalogAlive, &pricing, &r.pricingSource,
			&r.active, &pausedAt, &position, &r.displayName, &r.backfilled, &active); err != nil {
			return keyState{}, err
		}
		providerActive[providerID] = active
		pm := &domainmodel.ProviderModel{ID: r.id, ProviderID: providerID, Active: r.active}
		if pausedAt.Valid {
			pm.PausedAt = &pausedAt.Time
		}
		offerings = append(offerings, pm)
		if catalogID.Valid {
			id := uint(catalogID.Int64) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
			r.catalogID = &id
		}
		if position.Valid {
			p := int(position.Int64)
			r.position = &p
		}
		if len(pricing) > 0 {
			// A malformed document prices nothing, as the runtime's reader
			// treats it.
			_ = json.Unmarshal(pricing, &r.pricing)
		}
		k.rows = append(k.rows, r)
	}
	if err := rs.Err(); err != nil {
		return keyState{}, err
	}
	for _, pm := range catalogadmin.EligibleOfferings(offerings, providerActive) {
		k.rows[slices.IndexFunc(k.rows, func(r row) bool { return r.id == pm.ID })].routable = true
	}
	return k, nil
}

// rank orders rows the way the runtime picks among them: LegacySelect applied
// repeatedly, each pick removed, starting from id order so a tie goes the way
// the model-key lookup (also id order) sends it.
func rank(rows []row) []row {
	remaining := slices.Clone(rows)
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].id < remaining[j].id })
	out := make([]row, 0, len(rows))
	for len(remaining) > 0 {
		candidates := make([]*domainmodel.ProviderModel, len(remaining))
		for i, r := range remaining {
			candidates[i] = &domainmodel.ProviderModel{ID: r.id, Kind: domainmodel.ProviderKind(r.kind), Pricing: r.pricing}
		}
		pick := routingcost.LegacySelect(candidates)
		i := slices.Index(candidates, pick)
		out = append(out, remaining[i])
		remaining = slices.Delete(remaining, i, i+1)
	}
	return out
}

// borrowedMax is the per-unit maximum over the key's active priced rows: what
// admission's catalog lookup charges a request whose serving row is unpriced.
func borrowedMax(rows []row) domainmodel.Pricing {
	byUnit := map[domainmodel.PriceUnit]domainmodel.PriceLine{}
	for _, r := range rows {
		if !r.active {
			continue
		}
		for _, l := range r.pricing.Lines {
			if prior, seen := byUnit[l.Unit]; !seen || l.Amount > prior.Amount {
				byUnit[l.Unit] = l
			}
		}
	}
	out := domainmodel.Pricing{Lines: make([]domainmodel.PriceLine, 0, len(byUnit))}
	for _, l := range byUnit {
		out.Lines = append(out.Lines, l)
	}
	sort.Slice(out.Lines, func(i, j int) bool { return out.Lines[i].Unit < out.Lines[j].Unit })
	return out
}

func samePrice(a, b domainmodel.Pricing) bool {
	return domainmodel.PricingHash(a.Lines) == domainmodel.PricingHash(b.Lines)
}

func priceJSON(p domainmodel.Pricing) string {
	if p.Lines == nil {
		p.Lines = []domainmodel.PriceLine{}
	}
	raw, _ := json.Marshal(p) // a slice of plain structs always marshals
	return string(raw)
}

// catalogRef names the model a row's sell prices belong to: an existing
// catalog by id, or the one this transaction creates for the key.
type catalogRef struct {
	id       uint
	publicID string // set when the catalog is created in this transaction
}

func (c catalogRef) valid() bool { return c.id != 0 || c.publicID != "" }

// expr is the SQL for the catalog id, using placeholder $n.
func (c catalogRef) expr(t tables, n int) string {
	if c.id != 0 {
		return fmt.Sprintf("$%d::integer", n)
	}
	return fmt.Sprintf("(SELECT id FROM %s WHERE public_id = $%d)", t.mc(), n)
}

func (c catalogRef) arg() any {
	if c.id != 0 {
		return int64(c.id) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
	return c.publicID
}

func (c catalogRef) String() string {
	if c.id != 0 {
		return fmt.Sprintf("model %d", c.id)
	}
	return fmt.Sprintf("model %q (new)", c.publicID)
}

// maxCatalogPublicID is the length of model_catalogs.public_id
// (varchar(64)), which the catalog admin's public id validation also
// enforces. provider_models.model_public_id holds up to 128 characters.
const maxCatalogPublicID = 64

// fitsCatalogPublicID reports whether key can be a model's public id:
// varchar counts characters, not bytes.
func fitsCatalogPublicID(key string) bool {
	return utf8.RuneCountInString(key) <= maxCatalogPublicID
}

// resolveCatalog plans the catalog for rows with none: the key's own catalog
// if it exists and is active, a new live one if no catalog holds the public
// id. An inactive or soft-deleted catalog with that id would hide or block
// the rows, so they are left unlinked and reported.
func resolveCatalog(ctx context.Context, tx *sql.Tx, t tables, k keyState, unlinked []row, out io.Writer) (catalogRef, []op, error) {
	if len(unlinked) == 0 {
		return catalogRef{}, nil, nil
	}
	if !fitsCatalogPublicID(k.key) {
		// No catalog can hold the key, so none matches it and creating one
		// would fail the insert and stop the run before the later keys. The
		// rows stay unlinked, as for an inactive catalog, and are reported;
		// the rest of the key (positions, costs) is still processed.
		fmt.Fprintf(out, "note: %s: the routing name is longer than a model id (%d characters); %d row(s) with no model stay unlinked and get no sell price\n",
			k.key, maxCatalogPublicID, len(unlinked))
		return catalogRef{}, nil, nil
	}
	var id uint
	var active sql.NullBool
	var deleted bool
	err := tx.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT id, active, deleted_at IS NOT NULL FROM %s WHERE public_id = $1`, t.mc()), k.key).Scan(&id, &active, &deleted)
	var ref catalogRef
	var ops []op
	switch {
	case err == sql.ErrNoRows:
		ref = catalogRef{publicID: k.key}
		name := unlinked[0].displayName
		if name == "" {
			name = k.key
		}
		params, _ := json.Marshal(domainmodel.SupportedParameters{})
		arch, _ := json.Marshal(domainmodel.Architecture{})
		ops = append(ops, op{
			desc: fmt.Sprintf("create live model %q", k.key),
			sql: fmt.Sprintf(`INSERT INTO %s (public_id, model_display_name, supported_parameters, architecture, active, lifecycle)
			                  VALUES ($1, $2, $3, $4, true, 'live')`, t.mc()),
			args: []any{k.key, name, string(params), string(arch)},
		})
	case err != nil:
		return catalogRef{}, nil, err
	case !k.locked[id]:
		// Created after lockCatalogs ran: not locked, so not written to.
		return catalogRef{}, nil, errCatalogsMoved
	case deleted || (active.Valid && !active.Bool):
		fmt.Fprintf(out, "note: %s: model %d is deleted or inactive; %d row(s) with no model stay unlinked and get no sell price\n",
			k.key, id, len(unlinked))
		return catalogRef{}, nil, nil
	default:
		ref = catalogRef{id: id}
	}
	for _, r := range unlinked {
		ops = append(ops, op{
			desc: fmt.Sprintf("link offering %d to %s", r.id, ref),
			sql:  fmt.Sprintf(`UPDATE %s SET model_catalog_id = %s WHERE id = $2`, t.pm(), ref.expr(t, 1)),
			args: []any{ref.arg(), int64(r.id)}, //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		})
	}
	return ref, ops, nil
}

// groupRows maps each row to the model its sell prices belong to. A row
// linked to a soft-deleted catalog, or left unlinked, has none.
func groupRows(rows []row, created catalogRef) map[uint]catalogRef {
	refs := map[uint]catalogRef{}
	for _, r := range rows {
		switch {
		case r.catalogID != nil && r.catalogAlive:
			refs[r.id] = catalogRef{id: *r.catalogID}
		case r.catalogID == nil && created.valid():
			refs[r.id] = created
		}
	}
	return refs
}

func positionOp(t tables, r row, pos int) op {
	return op{
		desc: fmt.Sprintf("offering %d: route_position %d", r.id, pos),
		sql:  fmt.Sprintf(`UPDATE %s SET route_position = $1 WHERE id = $2`, t.pm()),
		args: []any{pos, int64(r.id)}, //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
}

// markOps completes the key: every row is marked pricing_source manual, so
// native sync no longer rewrites a price the version tables now mirror, and
// stamped offerings_backfilled_at, the key's completion mark.
func markOps(t tables, rows []row) []op {
	var ops []op
	for _, r := range rows {
		if r.backfilled && r.pricingSource == string(domainmodel.PricingSourceManual) {
			continue
		}
		ops = append(ops, op{
			desc: fmt.Sprintf("offering %d: pricing_source manual, backfilled", r.id),
			sql: fmt.Sprintf(`UPDATE %s SET pricing_source = 'manual', offerings_backfilled_at = COALESCE(offerings_backfilled_at, now())
			                   WHERE id = $1`, t.pm()),
			args: []any{int64(r.id)}, //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		})
	}
	return ops
}

// lifecycleFor is the lifecycle a model's active flag implies, along the
// allowed transitions: an active model (or one with active unset, which the
// listing treats as active) is live; an inactive live model is retired; an
// inactive draft or retired model stays as it is. Nothing returns to draft,
// so draft is only ever the column default of a model that was never live.
func lifecycleFor(active sql.NullBool, current string) string {
	if !active.Valid || active.Bool {
		return string(domainmodel.LifecycleLive)
	}
	if current == string(domainmodel.LifecycleLive) {
		return string(domainmodel.LifecycleRetired)
	}
	return current
}

// lifecycleOps sets the lifecycle of existing catalogs from their active
// flag, where it differs.
func lifecycleOps(ctx context.Context, tx *sql.Tx, t tables, ids []uint) ([]op, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	arr := make([]int64, len(ids))
	for i, id := range ids {
		arr[i] = int64(id) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
	rs, err := tx.QueryContext(ctx, fmt.Sprintf(
		`SELECT id, active, lifecycle FROM %s WHERE id = ANY($1) AND deleted_at IS NULL ORDER BY id FOR UPDATE`, t.mc()), pq.Array(arr))
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var ops []op
	for rs.Next() {
		var id uint
		var active sql.NullBool
		var current string
		if err := rs.Scan(&id, &active, &current); err != nil {
			return nil, err
		}
		want := lifecycleFor(active, current)
		if want == current {
			continue
		}
		ops = append(ops, op{
			desc: fmt.Sprintf("model %d: lifecycle %s -> %s", id, current, want),
			sql:  fmt.Sprintf(`UPDATE %s SET lifecycle = $1 WHERE id = $2`, t.mc()),
			args: []any{want, int64(id)},
		})
	}
	return ops, rs.Err()
}

// planLifecycles is the reconcile pass over every model.
func planLifecycles(ctx context.Context, tx *sql.Tx, t tables) ([]op, error) {
	rs, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE deleted_at IS NULL ORDER BY id`, t.mc()))
	if err != nil {
		return nil, err
	}
	var ids []uint
	for rs.Next() {
		var id uint
		if err := rs.Scan(&id); err != nil {
			_ = rs.Close() //nolint:sqlclosecheck // closed on the error path; the success path closes after the loop
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rs.Err(); err != nil {
		_ = rs.Close()
		return nil, err
	}
	if err := rs.Close(); err != nil {
		return nil, err
	}
	return lifecycleOps(ctx, tx, t, ids)
}

func unlinkedRows(rows []row) []row {
	var out []row
	for _, r := range rows {
		if r.catalogID == nil {
			out = append(out, r)
		}
	}
	return out
}

// existingCatalogIDs lists the distinct live catalogs the rows link to.
func existingCatalogIDs(refs map[uint]catalogRef) []uint {
	var ids []uint
	for _, ref := range refs {
		if ref.id != 0 && !slices.Contains(ids, ref.id) {
			ids = append(ids, ref.id)
		}
	}
	slices.Sort(ids)
	return ids
}

// keyReport collects what a key's plan reports in the run summary.
type keyReport struct {
	// models records, per model the key's rows belong to, whether any of
	// them is priced and whether any is active and priced. The run combines
	// these across keys, so a model shared by keys is judged once.
	models map[catalogRef]modelPricing
}

type modelPricing struct {
	priced         bool
	routablePriced bool
}

func (r *keyReport) note(ref catalogRef, rows []row) {
	if r.models == nil {
		r.models = map[catalogRef]modelPricing{}
	}
	m := r.models[ref]
	m.priced = m.priced || slices.ContainsFunc(rows, row.priced)
	m.routablePriced = m.routablePriced || slices.ContainsFunc(rows, routablePriced)
	r.models[ref] = m
}

// routablePriced is the row a model's default sell price may be seeded
// from: priced, and one inference can select (row.routable).
func routablePriced(r row) bool { return r.routable && r.priced() }

// planKey plans one key: the first backfill of a key none of whose rows is
// backfilled, or a reconcile (reason) of one that was. Rows keep a position
// they already have (the backfill's, or the admin's from a reorder or map);
// the rest are ranked with LegacySelect among themselves and placed after
// the key's maximum, so on a first run of an unordered key every row is
// ranked from 1. Rows with no model are linked. Every priced row's cost and
// sell price is brought to its current pricing, unpriced rows get the
// current borrowed maximum, and every row is marked (markOps).
func planKey(ctx context.Context, tx *sql.Tx, t tables, k keyState, reason string, rep *keyReport, out io.Writer) ([]op, error) {
	maxPos := 0
	var placed, fresh []row
	for _, r := range k.rows {
		if r.position == nil {
			fresh = append(fresh, r)
			continue
		}
		placed = append(placed, r)
		if *r.position > maxPos {
			maxPos = *r.position
		}
	}
	created, ops, err := resolveCatalog(ctx, tx, t, k, unlinkedRows(k.rows), out)
	if err != nil {
		return nil, err
	}
	freshRanked := rank(fresh)
	for i, r := range freshRanked {
		ops = append(ops, positionOp(t, r, maxPos+1+i))
	}
	// The key's order: existing positions, then the new rows.
	sort.SliceStable(placed, func(i, j int) bool { return *placed[i].position < *placed[j].position })
	ranked := append(placed, freshRanked...)

	costs, err := planCosts(ctx, tx, t, k.key, ranked, reason, out)
	if err != nil {
		return nil, err
	}
	ops = append(ops, costs...)

	refs := groupRows(k.rows, created)
	sells, err := planSells(ctx, tx, t, k, ranked, refs, reason, rep, out)
	if err != nil {
		return nil, err
	}
	ops = append(ops, sells...)
	for _, r := range k.rows {
		if _, ok := refs[r.id]; !ok && r.catalogID != nil {
			fmt.Fprintf(out, "note: %s: offering %d is linked to a deleted model; no sell price\n", k.key, r.id)
		}
	}

	lc, err := lifecycleOps(ctx, tx, t, existingCatalogIDs(refs))
	if err != nil {
		return nil, err
	}
	ops = append(ops, lc...)
	return append(ops, markOps(t, k.rows)...), nil
}

// planCosts gives each priced row an open cost version equal to its
// pricing, so cost keeps equal to sell until costs are edited separately.
// The source is costSource's. Unpriced rows get no cost, as today. An open
// manual cost that differs from the price is never replaced: nothing on the
// version proves this command wrote it (an administrator's cost can carry
// any reason and no creator), so that offering's cost is refused with a
// message and the other offerings go on.
func planCosts(ctx context.Context, tx *sql.Tx, t tables, key string, rows []row, reason string, out io.Writer) ([]op, error) {
	open, err := openCosts(ctx, tx, t, rows)
	if err != nil {
		return nil, err
	}
	var ops []op
	for _, r := range rows {
		if !r.priced() {
			continue
		}
		source := costSource(r, open[r.id])
		cur, ok := open[r.id][source]
		if ok && samePrice(cur.price, r.pricing) {
			continue
		}
		if ok && source == domainmodel.CostSourceManual {
			fmt.Fprintf(out, "refused: %s: offering %d has an open manual cost %s that differs from its price %s; "+
				"the backfill cannot tell whether it wrote that cost, so it keeps it; set the cost through the manage API\n",
				key, r.id, priceJSON(cur.price), priceJSON(r.pricing))
			continue
		}
		ops = append(ops, costOp(r, source, reason))
	}
	return ops, nil
}

// costSource is the source of the cost version planCosts keeps equal to a
// priced row's pricing. It is manual when an administrator set the row's
// price before offerings existed: the row already has an open manual cost, or it is not
// yet backfilled (so markOps has not rewritten pricing_source), its
// pricing_source is manual and it has no open legacy cost. An unbackfilled
// row with an open legacy cost had its pricing_source set by the catalog
// admin's sell mirror (mirrorOffering), which before cutover marks the row
// manual and keeps its legacy cost equal to the sell price; a manual cost
// would outrank that legacy cost and stop following later sell edits.
// Otherwise it is legacy, so a synced version still takes priority
// later.
func costSource(r row, open map[domainmodel.CostSource]openCost) domainmodel.CostSource {
	if _, ok := open[domainmodel.CostSourceManual]; ok {
		return domainmodel.CostSourceManual
	}
	_, mirrored := open[domainmodel.CostSourceLegacy]
	if !r.backfilled && !mirrored &&
		domainmodel.NormalizePricingSource(domainmodel.PricingSource(r.pricingSource)) == domainmodel.PricingSourceManual {
		return domainmodel.CostSourceManual
	}
	return domainmodel.CostSourceLegacy
}

// planSells plans the sell prices of a key's rows, model by model, against
// the versions already open. A model can have rows under several keys, so an
// open default written for another key is kept, and this key's rows are
// compared with it.
//
//   - Default: when the model has none (or an empty one), the price of its
//     first-ranked row that is priced and routable (active, not paused, on
//     an active provider). A model with no such row gets no default: its
//     active rows are refused today, and a tariff inference cannot serve
//     would make them billable, and would be what offerings mapped later
//     inherit.
//   - Override: a priced row's own price, or for an unpriced row the key's
//     borrowed maximum, wherever that differs from what the row resolves to
//     (its open override, else the default). An unpriced row with nothing
//     to borrow has its old borrowed override closed.
func planSells(ctx context.Context, tx *sql.Tx, t tables, k keyState, ranked []row, refs map[uint]catalogRef, reason string, rep *keyReport, out io.Writer) ([]op, error) {
	open, err := openSells(ctx, tx, t, existingCatalogIDs(refs))
	if err != nil {
		return nil, err
	}
	borrowed := borrowedMax(k.rows)
	var order []catalogRef
	groups := map[catalogRef][]row{}
	for _, r := range ranked {
		ref, ok := refs[r.id]
		if !ok {
			continue
		}
		if _, seen := groups[ref]; !seen {
			order = append(order, ref)
		}
		groups[ref] = append(groups[ref], r)
	}
	var ops []op
	for _, ref := range order {
		rows := groups[ref]
		rep.note(ref, rows)
		def, hasDef := open[sellKey{ref.id, 0}]
		if ref.id == 0 || len(def.Lines) == 0 {
			// A model created in this transaction has no versions, and an
			// empty open default prices nothing: both get a default below.
			hasDef = false
		}
		if !hasDef {
			// The first-ranked row that is priced and routable. Not simply
			// the first row: an inactive, paused or disabled provider's row
			// can rank first, and rows keep their positions, so an unpriced
			// one can too.
			if i := slices.IndexFunc(rows, routablePriced); i >= 0 {
				def, hasDef = rows[i].pricing, true
				ops = append(ops, sellOps(ref, nil, def, reason)...)
			}
		}
		for _, r := range rows {
			override, hasOverride := open[sellKey{ref.id, r.id}]
			hasOverride = hasOverride && ref.id != 0
			want, why := r.pricing, reason
			if !r.priced() {
				if len(borrowed.Lines) == 0 {
					// Nothing active is priced, so there is nothing to borrow;
					// an earlier borrowed override is stale.
					if hasOverride {
						ops = append(ops, closeSellOp(ref, r.id, reason+": no active priced offering to borrow from"))
					}
					continue
				}
				want, why = borrowed, reason+": maximum of the model's active priced offerings"
			}
			resolved, found := override, hasOverride
			if !found {
				resolved, found = def, hasDef
			}
			if found && samePrice(resolved, want) {
				continue
			}
			id := r.id
			ops = append(ops, sellOps(ref, &id, want, why)...)
		}
	}
	return ops, nil
}

type sellKey struct {
	catalog  uint
	offering uint // 0: the model default
}

func openSells(ctx context.Context, tx *sql.Tx, t tables, catalogIDs []uint) (map[sellKey]domainmodel.Pricing, error) {
	out := map[sellKey]domainmodel.Pricing{}
	if len(catalogIDs) == 0 {
		return out, nil
	}
	arr := make([]int64, len(catalogIDs))
	for i, id := range catalogIDs {
		arr[i] = int64(id) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
	rs, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT model_catalog_id, COALESCE(provider_model_id, 0), price FROM %s
		 WHERE model_catalog_id = ANY($1) AND organization_id IS NULL AND superseded_at IS NULL`, t.msp()), pq.Array(arr))
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var k sellKey
		var raw []byte
		if err := rs.Scan(&k.catalog, &k.offering, &raw); err != nil {
			return nil, err
		}
		var p domainmodel.Pricing
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		out[k] = p
	}
	return out, rs.Err()
}

// openCost is an open cost version as planCosts needs it.
type openCost struct {
	price domainmodel.Pricing
}

// openCosts returns the open cost versions of the rows, per source.
func openCosts(ctx context.Context, tx *sql.Tx, t tables, rows []row) (map[uint]map[domainmodel.CostSource]openCost, error) {
	out := map[uint]map[domainmodel.CostSource]openCost{}
	if len(rows) == 0 {
		return out, nil
	}
	arr := make([]int64, len(rows))
	for i, r := range rows {
		arr[i] = int64(r.id) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	}
	rs, err := tx.QueryContext(ctx, fmt.Sprintf(
		`SELECT provider_model_id, source, price
		   FROM %s WHERE provider_model_id = ANY($1) AND superseded_at IS NULL`, t.oc()), pq.Array(arr))
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var id uint
		var source string
		var raw []byte
		var c openCost
		if err := rs.Scan(&id, &source, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c.price); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[domainmodel.CostSource]openCost{}
		}
		out[id][domainmodel.CostSource(source)] = c
	}
	return out, rs.Err()
}
