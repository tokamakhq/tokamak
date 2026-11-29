package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// An unlinked row's routing name can be up to 128 characters, a model's
// public id only 64. No catalog can match such a key, and creating one
// failed the insert and stopped the run before the later keys. The key is
// now processed without a model: its rows stay unlinked, still get their
// position and cost, and a note names it; the key after it is linked to a
// new model as usual.
func TestBackfillLeavesAKeyTooLongForAModelIDUnlinkedPostgres(t *testing.T) {
	db, schema := newBackfillDB(t)
	f := &fixture{t: t, db: db, schema: schema}
	for i, kind := range []string{"openai", "custom"} {
		require.NoError(t, db.QueryRow(`INSERT INTO providers (public_id, display_name, kind) VALUES ($1, $1, $2) RETURNING id`,
			fmt.Sprintf("prov_long_%d", i), kind).Scan(&f.provider[i]))
	}
	long := "aaa/" + strings.Repeat("x", 96) // 100 characters, sorted first
	l1 := f.row(0, long, 0, price(perRequest(7)), "synced", true)
	after := f.row(1, "zzz/after", 0, price(perRequest(3)), "synced", true)

	st, out := f.run(options{})
	require.Contains(t, out, fmt.Sprintf("note: %s: the routing name is longer than a model id (64 characters); 1 row(s) with no model stay unlinked", long))
	require.Equal(t, st.keys, st.processed, "every key is processed, the long one included")
	require.Equal(t, "", f.str(`SELECT COALESCE(model_catalog_id::text, '') FROM provider_models WHERE id = $1`, l1))
	require.Equal(t, pos(1), f.position(l1))
	require.Equal(t, []string{"legacy:" + f.jsonb(price(perRequest(7)))}, f.costs(l1))
	require.Equal(t, "0", f.str(`SELECT count(*)::text FROM model_catalogs WHERE public_id LIKE 'aaa/%'`))

	cAfter, err := parseID(f.str(`SELECT id::text FROM model_catalogs WHERE public_id = 'zzz/after'`))
	require.NoError(t, err, "the key after the long one was processed")
	require.Equal(t, fmt.Sprint(cAfter), f.str(`SELECT model_catalog_id::text FROM provider_models WHERE id = $1`, after))
	require.Equal(t, f.jsonb(price(perRequest(3))), f.sell(cAfter, 0))

	// A second run, and a reconcile, write nothing more for it.
	st, _ = f.run(options{reconcile: true})
	require.Equal(t, 0, st.writes)
}
