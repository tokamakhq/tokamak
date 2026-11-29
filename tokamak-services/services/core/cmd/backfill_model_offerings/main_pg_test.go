package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/dbutil"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
)

// newBackfillDB migrates a throwaway schema and returns a handle and the
// schema name. It reads TOKAMAK_CORE_TEST_DB_DSN and skips without it.
func newBackfillDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "backfill_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	bound, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	gdb, err := database.Connect(database.Config{DatabaseURL: bound, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	require.NoError(t, database.AutoMigrate(gdb, schema))
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		_ = db.Close()
	})
	return db, schema
}

func price(lines ...domainmodel.PriceLine) string {
	if lines == nil {
		lines = []domainmodel.PriceLine{}
	}
	raw, _ := json.Marshal(domainmodel.Pricing{Lines: lines})
	return string(raw)
}

func perRequest(amount domainmodel.MicroUSD) domainmodel.PriceLine {
	return domainmodel.PriceLine{Unit: domainmodel.PerRequest, Amount: amount, Currency: "USD"}
}

func line(unit domainmodel.PriceUnit, amount domainmodel.MicroUSD) domainmodel.PriceLine {
	return domainmodel.PriceLine{Unit: unit, Amount: amount, Currency: "USD"}
}

type fixture struct {
	t        *testing.T
	db       *sql.DB
	schema   string
	provider [4]int64
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	_, err := f.db.Exec(q, args...)
	require.NoError(f.t, err, q)
}

func (f *fixture) catalog(publicID string, active bool) int64 {
	f.t.Helper()
	var id int64
	require.NoError(f.t, f.db.QueryRow(`INSERT INTO model_catalogs (public_id, supported_parameters, architecture, active)
		VALUES ($1, '{}', '{}', $2) RETURNING id`, publicID, active).Scan(&id))
	return id
}

// row inserts an offering; catalog 0 means none.
func (f *fixture) row(provider int, key string, catalog int64, pricing, source string, active bool) int64 {
	f.t.Helper()
	var cat any
	if catalog != 0 {
		cat = catalog
	}
	var id int64
	require.NoError(f.t, f.db.QueryRow(`INSERT INTO provider_models
		(provider_id, public_id, kind, model_catalog_id, model_public_id, model_display_name, provider_original_model_id, pricing, pricing_source, active)
		VALUES ($1, $2, 'custom', $3, $4, $4, $4, $5::jsonb, $6, $7) RETURNING id`,
		f.provider[provider], "pmdl_"+strings.ReplaceAll(uuid.NewString(), "-", "")[:20], cat, key, pricing, source, active).Scan(&id))
	return id
}

func (f *fixture) position(id int64) *int {
	f.t.Helper()
	var p sql.NullInt64
	require.NoError(f.t, f.db.QueryRow(`SELECT route_position FROM provider_models WHERE id = $1`, id).Scan(&p))
	if !p.Valid {
		return nil
	}
	v := int(p.Int64)
	return &v
}

// costs returns the open cost versions of an offering as "source:price".
func (f *fixture) costs(id int64) []string {
	return f.strings(`SELECT source || ':' || price::text FROM offering_costs WHERE provider_model_id = $1 AND superseded_at IS NULL ORDER BY source`, id)
}

// sell returns the open sell price of a model (offering 0: the default), or "".
func (f *fixture) sell(catalog, offering int64) string {
	f.t.Helper()
	got := f.strings(`SELECT price::text FROM model_sell_prices
		WHERE model_catalog_id = $1 AND COALESCE(provider_model_id, 0) = $2 AND superseded_at IS NULL`, catalog, offering)
	require.LessOrEqual(f.t, len(got), 1)
	if len(got) == 0 {
		return ""
	}
	return got[0]
}

func (f *fixture) str(q string, args ...any) string {
	f.t.Helper()
	var s string
	require.NoError(f.t, f.db.QueryRow(q, args...).Scan(&s), q)
	return s
}

func (f *fixture) strings(q string, args ...any) []string {
	f.t.Helper()
	rows, err := f.db.Query(q, args...)
	require.NoError(f.t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		require.NoError(f.t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(f.t, rows.Err())
	return out
}

// jsonb renders a pricing document the way PostgreSQL prints jsonb.
func (f *fixture) jsonb(doc string) string {
	return f.str(`SELECT $1::jsonb::text`, doc)
}

func (f *fixture) run(opts options) (stats, string) {
	f.t.Helper()
	opts.schema = f.schema
	var out bytes.Buffer
	st, err := run(context.Background(), f.db, opts, &out)
	require.NoError(f.t, err, out.String())
	return st, out.String()
}

func pos(v int) *int { return &v }

func TestBackfillModelOfferingsPostgres(t *testing.T) {
	db, schema := newBackfillDB(t)
	f := &fixture{t: t, db: db, schema: schema}
	for i, kind := range []string{"anthropic", "openai", "custom", "custom"} {
		require.NoError(t, db.QueryRow(`INSERT INTO providers (public_id, display_name, kind) VALUES ($1, $1, $2) RETURNING id`,
			fmt.Sprintf("prov_bf_%d", i), kind).Scan(&f.provider[i]))
	}

	// One priced row.
	cOne := f.catalog("acme/one", true)
	a1 := f.row(0, "acme/one", cOne, price(perRequest(100)), "synced", true)
	// Two rows priced differently; the dearer one has a manual price.
	cTwo := f.catalog("acme/two", true)
	b1 := f.row(0, "acme/two", cTwo, price(perRequest(100)), "manual", true)
	b2 := f.row(1, "acme/two", cTwo, price(perRequest(50)), "synced", true)
	// An unpriced row next to priced ones.
	cMixed := f.catalog("acme/mixed", true)
	m1 := f.row(0, "acme/mixed", cMixed, price(), "synced", true)
	m2 := f.row(1, "acme/mixed", cMixed, price(line(domainmodel.Per1KPromptTokens, 10), line(domainmodel.Per1KCompletionTokens, 30)), "synced", true)
	m3 := f.row(2, "acme/mixed", cMixed, price(line(domainmodel.Per1KPromptTokens, 20), line(domainmodel.Per1KCompletionTokens, 5)), "synced", true)
	// A model with no priced row, and an inactive catalog.
	cFree := f.catalog("acme/free", false)
	d1 := f.row(0, "acme/free", cFree, price(), "synced", true)
	// Rows with no catalog, priced the same.
	e1 := f.row(0, "acme/orphan", 0, price(perRequest(7)), "synced", true)
	e2 := f.row(1, "acme/orphan", 0, price(perRequest(7)), "synced", true)

	// One key whose rows belong to two models: the second model's only row is
	// unpriced and still borrows the key's maximum.
	cSplit := f.catalog("acme/split", true)
	cSplitAlt := f.catalog("acme/split-alt", true)
	s1 := f.row(0, "acme/split", cSplit, price(perRequest(40)), "synced", true)
	s2 := f.row(1, "acme/split", cSplitAlt, price(), "synced", true)

	// One model under two keys, priced differently: the key processed second
	// keeps the first key's default and gets an override.
	cShared := f.catalog("acme/shared", true)
	x1 := f.row(0, "acme/shared", cShared, price(perRequest(10)), "synced", true)
	y1 := f.row(1, "acme/shared-b", cShared, price(perRequest(25)), "synced", true)
	// The only priced row is inactive: no default borrowed from it.
	cInactive := f.catalog("acme/inactive", true)
	i1 := f.row(0, "acme/inactive", cInactive, price(perRequest(9)), "synced", false)
	i2 := f.row(1, "acme/inactive", cInactive, price(), "synced", true)
	// Rows linked to a model whose public id is not the key.
	cAliased := f.catalog("acme/aliased-model", true)
	f.row(0, "acme/aliased", cAliased, price(perRequest(3)), "synced", true)

	// The cheapest row is inactive: the default comes from the active row.
	cInactFirst := f.catalog("acme/inactive-first", true)
	if1 := f.row(0, "acme/inactive-first", cInactFirst, price(perRequest(5)), "synced", false)
	if2 := f.row(1, "acme/inactive-first", cInactFirst, price(perRequest(50)), "synced", true)
	// One model under two keys: only the second key has an active priced
	// row, so the model is not counted as having none.
	cSpread := f.catalog("acme/spread", true)
	f.row(0, "acme/spread-a", cSpread, price(perRequest(8)), "synced", false)
	f.row(1, "acme/spread-b", cSpread, price(perRequest(9)), "synced", true)
	// Unpriced at backfill; a priced row arrives later.
	cLate := f.catalog("acme/late", true)
	l1 := f.row(0, "acme/late", cLate, price(), "synced", true)

	// A dry run prints the plan and writes nothing.
	st, out := f.run(options{dryRun: true})
	require.Positive(t, st.writes)
	require.Contains(t, out, `create live model "acme/orphan"`)
	require.Nil(t, f.position(a1))
	require.Equal(t, "0", f.str(`SELECT count(*)::text FROM model_sell_prices`))
	dryWrites := st.writes

	st, realOut := f.run(options{})
	// The dry run planned against the earlier keys' writes, so it printed
	// exactly the real run's plan: acme/shared-b gets an override, not a
	// second default.
	require.Equal(t, realOut, out, "the dry run's plan is the real run's")
	require.Equal(t, dryWrites, st.writes)
	require.Equal(t, st.keys, st.processed, "the seeded rows from migrations count too")
	// acme/inactive, and tokamak-1-preview, which the schema seeds on
	// an inactive provider; acme/spread has an active priced row under
	// another key.
	require.Equal(t, 2, st.noRoutablePriced)
	seeded := f.str(`SELECT model_catalog_id::text || ' ' || id::text FROM provider_models WHERE model_public_id = 'tokamak-1-preview'`)
	var cSeeded, seededRow int64
	_, err := fmt.Sscan(seeded, &cSeeded, &seededRow)
	require.NoError(t, err)
	require.Equal(t, "", f.sell(cSeeded, 0), "no default from an offering on an inactive provider")
	require.Equal(t, f.str(`SELECT pricing::text FROM provider_models WHERE id = $1`, seededRow), f.sell(cSeeded, seededRow),
		"it keeps its own price")

	require.Equal(t, f.jsonb(price(perRequest(50))), f.sell(cInactFirst, 0), "the default never comes from an inactive row")
	require.Equal(t, "", f.sell(cInactFirst, if2))
	require.Equal(t, f.jsonb(price(perRequest(5))), f.sell(cInactFirst, if1))
	require.Equal(t, f.jsonb(price(perRequest(9))), f.sell(cSpread, 0))
	require.Equal(t, "", f.sell(cLate, 0))

	require.Equal(t, f.jsonb(price(perRequest(10))), f.sell(cShared, 0), "the second key does not replace the default")
	require.Equal(t, "", f.sell(cShared, x1))
	require.Equal(t, f.jsonb(price(perRequest(25))), f.sell(cShared, y1))
	require.Equal(t, "", f.sell(cInactive, 0), "no default from an inactive row")
	require.Equal(t, "", f.sell(cInactive, i2), "nothing active is priced, so nothing to borrow")
	require.Equal(t, f.jsonb(price(perRequest(9))), f.sell(cInactive, i1))

	// Positions: LegacySelect order, ties by id.
	require.Equal(t, pos(1), f.position(a1))
	require.Equal(t, pos(1), f.position(b2), "the cheaper row first")
	require.Equal(t, pos(2), f.position(b1))
	require.Equal(t, pos(1), f.position(m3), "lowest single line wins")
	require.Equal(t, pos(2), f.position(m2))
	require.Equal(t, pos(3), f.position(m1), "unpriced rows last")
	require.Equal(t, pos(1), f.position(d1))
	require.Equal(t, pos(1), f.position(e1), "a tie goes to the lower id")
	require.Equal(t, pos(2), f.position(e2))

	// Costs: priced rows only, manual where the price was manual.
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(100)))}, f.costs(a1))
	require.Equal(t, []string{"manual:" + f.jsonb(price(perRequest(100)))}, f.costs(b1))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(50)))}, f.costs(b2))
	require.Empty(t, f.costs(m1))
	require.Empty(t, f.costs(d1))

	// Defaults and overrides.
	require.Equal(t, f.jsonb(price(perRequest(100))), f.sell(cOne, 0))
	require.Equal(t, "", f.sell(cOne, a1), "same as the default: no override")
	require.Equal(t, f.jsonb(price(perRequest(50))), f.sell(cTwo, 0))
	require.Equal(t, f.jsonb(price(perRequest(100))), f.sell(cTwo, b1))
	mixedDefault := price(line(domainmodel.Per1KPromptTokens, 20), line(domainmodel.Per1KCompletionTokens, 5))
	require.Equal(t, f.jsonb(mixedDefault), f.sell(cMixed, 0))
	require.Equal(t, "", f.sell(cMixed, m3))
	require.Equal(t, f.jsonb(price(line(domainmodel.Per1KPromptTokens, 10), line(domainmodel.Per1KCompletionTokens, 30))), f.sell(cMixed, m2))
	// The borrowed maximum, per unit, over the active priced rows.
	require.Equal(t, f.jsonb(price(line(domainmodel.Per1KCompletionTokens, 30), line(domainmodel.Per1KPromptTokens, 20))), f.sell(cMixed, m1))
	require.Equal(t, "", f.sell(cFree, 0), "no priced row: no default")
	require.Equal(t, "", f.sell(cFree, d1))

	require.Equal(t, f.jsonb(price(perRequest(40))), f.sell(cSplit, 0))
	require.Equal(t, "", f.sell(cSplitAlt, 0))
	require.Equal(t, f.jsonb(price(perRequest(40))), f.sell(cSplitAlt, s2))
	require.Equal(t, pos(1), f.position(s1))
	require.Equal(t, pos(2), f.position(s2))

	// Rows with no catalog are linked to a new live model.
	cOrphan, err := parseID(f.str(`SELECT id::text FROM model_catalogs WHERE public_id = 'acme/orphan'`))
	require.NoError(t, err)
	require.Equal(t, "live true", f.str(`SELECT lifecycle || ' ' || active::text FROM model_catalogs WHERE id = $1`, cOrphan))
	require.Equal(t, []string{fmt.Sprint(cOrphan), fmt.Sprint(cOrphan)},
		f.strings(`SELECT model_catalog_id::text FROM provider_models WHERE id IN ($1, $2)`, e1, e2))
	require.Equal(t, f.jsonb(price(perRequest(7))), f.sell(cOrphan, 0))
	require.Equal(t, "", f.sell(cOrphan, e2))

	// Lifecycle from active; every processed row is now manual.
	require.Equal(t, []string{"acme/aliased-model:live", "acme/free:draft", "acme/inactive:live", "acme/inactive-first:live", "acme/late:live",
		"acme/mixed:live", "acme/one:live", "acme/orphan:live", "acme/shared:live", "acme/split:live", "acme/split-alt:live",
		"acme/spread:live", "acme/two:live"},
		f.strings(`SELECT public_id || ':' || lifecycle FROM model_catalogs WHERE public_id LIKE 'acme/%' ORDER BY public_id`))
	require.Equal(t, "0", f.str(`SELECT count(*)::text FROM provider_models WHERE pricing_source <> 'manual'`))

	// A second run makes no writes.
	writes := f.str(`SELECT (SELECT count(*) FROM offering_costs) || '/' || (SELECT count(*) FROM model_sell_prices)`)
	st, _ = f.run(options{})
	require.Equal(t, 0, st.writes)
	require.Equal(t, 0, st.processed)
	require.Equal(t, writes, f.str(`SELECT (SELECT count(*) FROM offering_costs) || '/' || (SELECT count(*) FROM model_sell_prices)`))

	// Drift after the backfill: an edited price, a new row, a lifecycle out of
	// step with active.
	f.exec(`UPDATE provider_models SET pricing = $1::jsonb WHERE id = $2`, price(perRequest(120)), a1)
	f.exec(`UPDATE provider_models SET pricing = $1::jsonb WHERE id = $2`, price(perRequest(110)), b1) // was manual
	f.exec(`UPDATE provider_models SET pricing = $1::jsonb WHERE id = $2`,
		price(line(domainmodel.Per1KPromptTokens, 10), line(domainmodel.Per1KCompletionTokens, 40)), m2)
	b3 := f.row(2, "acme/two", cTwo, price(perRequest(70)), "synced", true)
	b4 := f.row(3, "acme/two", cTwo, price(perRequest(60)), "synced", true) // newer but cheaper
	aliasedNew := f.row(1, "acme/aliased", 0, price(perRequest(4)), "synced", true)
	l2 := f.row(1, "acme/late", cLate, price(perRequest(30)), "synced", true)
	f.exec(`UPDATE model_catalogs SET active = false WHERE id = $1`, cOne)

	// Without -reconcile the key with a new row is only reported.
	st, out = f.run(options{})
	require.Equal(t, 0, st.writes)
	require.Equal(t, 3, st.partial, "acme/two, acme/aliased and acme/late gained rows")
	require.Contains(t, out, "acme/two has rows added after the backfill")

	st, out = f.run(options{reconcile: true})
	require.Positive(t, st.writes)
	require.Equal(t, f.jsonb(price(perRequest(120))), f.sell(cOne, a1), "the edited price becomes an override")
	require.Equal(t, f.jsonb(price(perRequest(100))), f.sell(cOne, 0), "the default is unchanged")
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(120)))}, f.costs(a1), "the cost follows the edited price")
	require.Equal(t, f.jsonb(price(perRequest(110))), f.sell(cTwo, b1))
	require.Equal(t, []string{"manual:" + f.jsonb(price(perRequest(100)))}, f.costs(b1),
		"an open manual cost is never replaced: the backfill cannot prove it wrote it")
	require.Contains(t, out, fmt.Sprintf("refused: acme/two: offering %d has an open manual cost", b1))
	require.Equal(t, pos(3), f.position(b4), "new rows are ranked by LegacySelect after the maximum")
	require.Equal(t, pos(4), f.position(b3))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(70)))}, f.costs(b3))
	require.Equal(t, f.jsonb(price(perRequest(70))), f.sell(cTwo, b3))
	require.Equal(t, f.jsonb(price(perRequest(60))), f.sell(cTwo, b4))
	require.Equal(t, "manual", f.str(`SELECT pricing_source FROM provider_models WHERE id = $1`, b3))
	require.Equal(t, "retired", f.str(`SELECT lifecycle FROM model_catalogs WHERE id = $1`, cOne), "a deactivated live model is retired, never draft")
	require.Equal(t, f.jsonb(price(line(domainmodel.Per1KCompletionTokens, 40), line(domainmodel.Per1KPromptTokens, 20))), f.sell(cMixed, m1),
		"the borrowed maximum follows an edited price, and is never replaced by the row's empty pricing")
	created, err := parseID(f.str(`SELECT id::text FROM model_catalogs WHERE public_id = 'acme/aliased'`))
	require.NoError(t, err)
	require.Equal(t, f.jsonb(price(perRequest(4))), f.sell(created, 0), "a model reconcile creates gets a default")
	require.Equal(t, "", f.sell(created, aliasedNew))

	// The unpriced row keeps its position; the default comes from the new
	// priced row, never from the unpriced one ranked first.
	require.Equal(t, f.jsonb(price(perRequest(30))), f.sell(cLate, 0))
	require.Equal(t, "", f.sell(cLate, l1), "borrowing 30 resolves to the default already")
	require.Equal(t, pos(2), f.position(l2))
	require.Equal(t, "0", f.str(`SELECT count(*)::text FROM model_sell_prices WHERE jsonb_array_length(price->'lines') = 0`),
		"no empty sell price is ever written")

	// Reconcile is idempotent too.
	st, _ = f.run(options{reconcile: true})
	require.Equal(t, 0, st.writes)

	// An empty open default (as an earlier build could write) is repaired.
	f.exec(`UPDATE model_sell_prices SET superseded_at = now() WHERE model_catalog_id = $1 AND provider_model_id IS NULL AND superseded_at IS NULL`, cInactFirst)
	f.exec(`INSERT INTO model_sell_prices (model_catalog_id, price) VALUES ($1, '{"lines":[]}')`, cInactFirst)
	f.run(options{reconcile: true})
	require.Equal(t, f.jsonb(price(perRequest(50))), f.sell(cInactFirst, 0), "an empty default is replaced")

	// When nothing active is priced any more, the borrowed override closes.
	f.exec(`UPDATE provider_models SET active = false WHERE id IN ($1, $2)`, m2, m3)
	st, _ = f.run(options{reconcile: true})
	require.Positive(t, st.writes)
	require.Equal(t, "", f.sell(cMixed, m1))
	st, _ = f.run(options{reconcile: true})
	require.Equal(t, 0, st.writes)
}

func parseID(s string) (int64, error) {
	var id int64
	_, err := fmt.Sscan(s, &id)
	return id, err
}
