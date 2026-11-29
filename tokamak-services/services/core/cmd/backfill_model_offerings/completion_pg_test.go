package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// newFixture migrates a schema with four active providers.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, schema := newBackfillDB(t)
	f := &fixture{t: t, db: db, schema: schema}
	for i := range f.provider {
		require.NoError(t, db.QueryRow(`INSERT INTO providers (public_id, display_name, kind) VALUES ($1, $1, 'custom') RETURNING id`,
			fmt.Sprintf("prov_cp_%d", i)).Scan(&f.provider[i]))
	}
	return f
}

// A model reordered in the catalog admin before the backfill ran has a
// position on every offering. Completion is the backfill's own stamp, not
// the position, so the key is still processed: cost and sell versions,
// pricing_source manual, and the admin's order kept. A rerun writes nothing.
func TestBackfillProcessesAKeyReorderedBeforeItPostgres(t *testing.T) {
	f := newFixture(t)
	c := f.catalog("acme/reordered", true)
	cheap := f.row(0, "acme/reordered", c, price(perRequest(10)), "synced", true)
	dear := f.row(1, "acme/reordered", c, price(perRequest(30)), "synced", true)
	// The admin's reorder: the dearer offering first, the reverse of
	// LegacySelect's order.
	f.exec(`UPDATE provider_models SET route_position = 1 WHERE id = $1`, dear)
	f.exec(`UPDATE provider_models SET route_position = 2 WHERE id = $1`, cheap)

	st, out := f.run(options{})
	require.Zero(t, st.partial, out)
	require.NotContains(t, out, "acme/reordered has rows added after the backfill")

	require.Equal(t, pos(1), f.position(dear), "the admin's order is kept")
	require.Equal(t, pos(2), f.position(cheap))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(10)))}, f.costs(cheap))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(30)))}, f.costs(dear))
	require.Equal(t, f.jsonb(price(perRequest(30))), f.sell(c, 0), "the default comes from the first offering in the admin's order")
	require.Equal(t, f.jsonb(price(perRequest(10))), f.sell(c, cheap), "the other keeps its own price")
	require.Equal(t, "0", f.str(`SELECT count(*)::text FROM provider_models
		WHERE model_public_id = 'acme/reordered' AND (pricing_source <> 'manual' OR offerings_backfilled_at IS NULL)`),
		"the legacy-price protection and the completion stamp are written")

	st, _ = f.run(options{})
	require.Zero(t, st.writes, "a rerun writes nothing")
	require.Zero(t, st.processed)
}

// A row added after the backfill that already has a position (the catalog
// admin's map places it after its siblings) is not backfilled: the key needs
// -reconcile, and a manual price on it gets a manual cost.
func TestBackfillPositionedNewRowNeedsReconcilePostgres(t *testing.T) {
	f := newFixture(t)
	c := f.catalog("acme/mapped", true)
	f.row(0, "acme/mapped", c, price(perRequest(10)), "synced", true)
	f.run(options{})

	mapped := f.row(1, "acme/mapped", c, price(perRequest(12)), "manual", true)
	f.exec(`UPDATE provider_models SET route_position = 2 WHERE id = $1`, mapped)

	st, out := f.run(options{})
	require.Equal(t, 1, st.partial, out)
	require.Zero(t, st.writes)

	f.run(options{reconcile: true})
	require.Equal(t, pos(2), f.position(mapped))
	require.Equal(t, []string{"manual:" + f.jsonb(price(perRequest(12)))}, f.costs(mapped))
	require.Equal(t, f.jsonb(price(perRequest(12))), f.sell(c, mapped))
	require.Equal(t, "manual true", f.str(`SELECT pricing_source || ' ' || (offerings_backfilled_at IS NOT NULL)::text FROM provider_models WHERE id = $1`, mapped))
}

// The default sell price is seeded only from an offering inference can
// route to: a priced offering on a disabled provider, or a paused one, that
// ranks first is passed over, and keeps its own price as an override.
func TestBackfillSeedsTheDefaultFromARoutableOfferingPostgres(t *testing.T) {
	f := newFixture(t)
	f.exec(`UPDATE providers SET active = false WHERE id = $1`, f.provider[0])

	cDisabled := f.catalog("acme/disabled-first", true)
	onDisabled := f.row(0, "acme/disabled-first", cDisabled, price(perRequest(5)), "synced", true)
	served := f.row(1, "acme/disabled-first", cDisabled, price(perRequest(50)), "synced", true)

	cPaused := f.catalog("acme/paused-first", true)
	paused := f.row(1, "acme/paused-first", cPaused, price(perRequest(6)), "synced", true)
	f.exec(`UPDATE provider_models SET paused_at = now(), paused_reason = 'admin' WHERE id = $1`, paused)
	servedP := f.row(2, "acme/paused-first", cPaused, price(perRequest(60)), "synced", true)

	// A soft-deleted provider serves nothing, whatever its active flag.
	f.exec(`UPDATE providers SET deleted_at = now() WHERE id = $1`, f.provider[3])
	cDeleted := f.catalog("acme/deleted-first", true)
	onDeleted := f.row(3, "acme/deleted-first", cDeleted, price(perRequest(4)), "synced", true)
	f.row(2, "acme/deleted-first", cDeleted, price(perRequest(40)), "synced", true)

	// Its only priced offering is on the disabled provider: no default.
	cOnly := f.catalog("acme/disabled-only", true)
	f.row(0, "acme/disabled-only", cOnly, price(perRequest(7)), "synced", true)
	unpriced := f.row(1, "acme/disabled-only", cOnly, price(), "synced", true)

	st, out := f.run(options{})
	require.Equal(t, pos(1), f.position(onDisabled), "ranking is unchanged: LegacySelect's order")
	require.Equal(t, f.jsonb(price(perRequest(50))), f.sell(cDisabled, 0), "never a disabled provider's tariff")
	require.Equal(t, "", f.sell(cDisabled, served))
	require.Equal(t, f.jsonb(price(perRequest(5))), f.sell(cDisabled, onDisabled), "its own price as an override")

	require.Equal(t, pos(1), f.position(paused))
	require.Equal(t, f.jsonb(price(perRequest(60))), f.sell(cPaused, 0), "never a paused offering's tariff")
	require.Equal(t, "", f.sell(cPaused, servedP))
	require.Equal(t, f.jsonb(price(perRequest(6))), f.sell(cPaused, paused))

	require.Equal(t, pos(1), f.position(onDeleted))
	require.Equal(t, f.jsonb(price(perRequest(40))), f.sell(cDeleted, 0), "never a deleted provider's tariff")

	require.Equal(t, "", f.sell(cOnly, 0), "no routable priced offering: no default")
	require.Equal(t, f.jsonb(price(perRequest(7))), f.sell(cOnly, unpriced), "the unpriced row still borrows what admission charges it")
	require.Equal(t, 2, st.noRoutablePriced, "acme/disabled-only and the seeded tokamak-1-preview (migration 000055, inactive provider)")
	require.Contains(t, out, fmt.Sprintf("note: model %d has priced offerings but no routable one", cOnly))
}

// A sell edit made in the catalog admin before the backfill reached its key
// marks the offering pricing_source manual and, before cutover, keeps a
// legacy cost equal to the new price (mirrorOffering). That manual mark is
// the mirror's, not an administrator's pre-#666 price, so the backfill keeps
// the legacy cost and creates no manual one, which would outrank the legacy
// cost and stop following later sell edits.
func TestBackfillKeepsAMirroredSellEditsCostLegacyPostgres(t *testing.T) {
	f := newFixture(t)
	c := f.catalog("acme/edited", true)
	edited := f.row(0, "acme/edited", c, price(perRequest(10)), "synced", true)
	// The pre-cutover sell edit's mirror: the price, the manual mark and a
	// legacy cost equal to it.
	f.exec(`UPDATE provider_models SET pricing = $1::jsonb, pricing_source = 'manual' WHERE id = $2`, price(perRequest(20)), edited)
	f.exec(`INSERT INTO offering_costs (provider_model_id, price, source, reason) VALUES ($1, $2::jsonb, 'legacy', 'admin edit')`, edited, price(perRequest(20)))
	// A price an administrator set before offerings existed: manual, with no cost yet.
	old := f.row(1, "acme/edited", c, price(perRequest(30)), "manual", true)

	st, out := f.run(options{})
	require.Zero(t, st.partial, out)
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(20)))}, f.costs(edited), "no manual cost from the mirror's mark")
	require.Equal(t, []string{"manual:" + f.jsonb(price(perRequest(30)))}, f.costs(old), "a pre-#666 manual price keeps a manual cost")

	// A later pre-cutover sell edit moves the legacy cost, which stays the
	// cost in effect: nothing outranks it.
	f.exec(`UPDATE offering_costs SET superseded_at = now() WHERE provider_model_id = $1 AND source = 'legacy' AND superseded_at IS NULL`, edited)
	f.exec(`INSERT INTO offering_costs (provider_model_id, price, source, reason) VALUES ($1, $2::jsonb, 'legacy', 'admin edit')`, edited, price(perRequest(25)))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(25)))}, f.costs(edited))
}
