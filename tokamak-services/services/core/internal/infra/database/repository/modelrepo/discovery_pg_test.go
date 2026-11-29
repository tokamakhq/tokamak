package modelrepo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
)

func TestDiscoveryUpsertKeepsAdminStatePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	ctx := context.Background()
	first := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)

	price := priceOf(5)
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "a", Raw: json.RawMessage(`{"id":"a"}`), ReportedPrice: &price, FirstSeenAt: first, LastSeenAt: first},
		{ProviderID: f.providerID, UpstreamModelID: "big", Raw: json.RawMessage(`{"blob":"` + strings.Repeat("x", 70000) + `"}`)},
		{ProviderID: f.providerID, UpstreamModelID: "bad", Raw: json.RawMessage(`{"id"`)},
	}))
	listed, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	byID := map[string]domainmodel.DiscoveredModel{}
	for _, m := range listed {
		byID[m.UpstreamModelID] = m
	}
	require.JSONEq(t, `{"truncated":true,"bytes":70011}`, string(byID["big"].Raw))
	require.JSONEq(t, `{"invalid_json":true,"bytes":5}`, string(byID["bad"].Raw))
	require.Equal(t, &price, byID["a"].ReportedPrice)
	require.Nil(t, byID["big"].ReportedPrice)

	// Map and ignore, then sync again: the admin's state stays.
	mapped, err := repo.SetMapped(ctx, byID["a"].ID, f.pm1.ID)
	require.NoError(t, err)
	require.True(t, mapped)
	_, err = repo.SetIgnored(ctx, byID["bad"].ID)
	require.NoError(t, err)
	newer := priceOf(6)
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "a", Raw: json.RawMessage(`{"id":"a","v":2}`), ReportedPrice: &newer},
		{ProviderID: f.providerID, UpstreamModelID: "bad", Raw: json.RawMessage(`{"id":"bad"}`)},
	}))
	listed, err = repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	for _, m := range listed {
		byID[m.UpstreamModelID] = m
	}
	a := byID["a"]
	require.Equal(t, &f.pm1.ID, a.ProviderModelID)
	require.True(t, first.Equal(a.FirstSeenAt), "first_seen_at is kept")
	require.True(t, a.LastSeenAt.After(first))
	require.Equal(t, &newer, a.ReportedPrice)
	require.NotNil(t, byID["bad"].IgnoredAt)

	_, err = repo.SetIgnored(ctx, 999999)
	require.Error(t, err)
}

// TestDiscoveryUpsertIsMonotonicPostgres: a sync that listed earlier but
// writes later never moves last_seen_at backwards or replaces the newer
// sighting's payload and price.
func TestDiscoveryUpsertIsMonotonicPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	ctx := context.Background()
	older := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	newer := older.Add(time.Minute)

	newPrice := priceOf(2)
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "m", Raw: json.RawMessage(`{"v":"new"}`), ReportedPrice: &newPrice, FirstSeenAt: newer, LastSeenAt: newer},
	}))
	oldPrice := priceOf(1)
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "m", Raw: json.RawMessage(`{"v":"old"}`), ReportedPrice: &oldPrice, FirstSeenAt: older, LastSeenAt: older},
	}))
	listed, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.True(t, newer.Equal(listed[0].LastSeenAt), "last_seen_at never moves backwards")
	require.JSONEq(t, `{"v":"new"}`, string(listed[0].Raw))
	require.Equal(t, &newPrice, listed[0].ReportedPrice)

	// An equal or later sighting still updates the row.
	later := newer.Add(time.Minute)
	latest := priceOf(3)
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "m", Raw: json.RawMessage(`{"v":"latest"}`), ReportedPrice: &latest, FirstSeenAt: later, LastSeenAt: later},
	}))
	listed, err = repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	require.True(t, later.Equal(listed[0].LastSeenAt))
	require.Equal(t, &latest, listed[0].ReportedPrice)
	require.True(t, newer.Equal(listed[0].FirstSeenAt), "first_seen_at is kept")
}

func TestDiscoveryInboxViewsPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	prices := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()

	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "fresh", Raw: json.RawMessage(`{}`)},
		{ProviderID: f.providerID, UpstreamModelID: "ignored", Raw: json.RawMessage(`{}`)},
		{ProviderID: f.providerID, UpstreamModelID: "mapped", Raw: json.RawMessage(`{}`)},
	}))
	listed, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	ids := map[string]uint{}
	for _, m := range listed {
		ids[m.UpstreamModelID] = m.ID
	}
	_, err = repo.SetIgnored(ctx, ids["ignored"])
	require.NoError(t, err)
	_, err = repo.SetMapped(ctx, ids["mapped"], f.pm1.ID)
	require.NoError(t, err)

	view := func(v domainmodel.InboxView) []string {
		rows, err := repo.ListView(ctx, v, &f.providerID)
		require.NoError(t, err)
		out := []string{}
		for _, r := range rows {
			out = append(out, r.UpstreamModelID)
		}
		return out
	}
	require.Equal(t, []string{"fresh"}, view(domainmodel.InboxViewNew))
	require.Empty(t, view(domainmodel.InboxViewPriceChanged))
	require.Empty(t, view(domainmodel.InboxViewGone))

	// A synced cost alone is the cost in effect: nothing to decide.
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceSynced})
	require.NoError(t, err)
	require.Empty(t, view(domainmodel.InboxViewPriceChanged))

	// A manual cost at the same price: still nothing.
	_, err = prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceManual})
	require.NoError(t, err)
	require.Empty(t, view(domainmodel.InboxViewPriceChanged))

	// Upstream moves while the manual cost holds: price changed.
	synced, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(12), Source: domainmodel.CostSourceSynced})
	require.NoError(t, err)
	rows, err := repo.ListView(ctx, domainmodel.InboxViewPriceChanged, nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "mapped", rows[0].UpstreamModelID)
	require.Equal(t, domainmodel.CostSourceManual, rows[0].EffectiveCost.Source)
	require.Equal(t, synced.ID, rows[0].NewestSyncedCost.ID)
	require.Equal(t, priceOf(12), rows[0].NewestSyncedCost.Price)

	// Acknowledged: gone from the view until the next synced version.
	require.NoError(t, repo.SetAcknowledgedCost(ctx, ids["mapped"], synced.ID))
	require.Empty(t, view(domainmodel.InboxViewPriceChanged))

	require.NoError(t, f.models.SetMissedSyncs(ctx, map[uint]int{f.pm1.ID: 1}))
	require.Empty(t, view(domainmodel.InboxViewGone))
	require.NoError(t, f.models.SetMissedSyncs(ctx, map[uint]int{f.pm1.ID: 2}))
	gone, err := repo.ListView(ctx, domainmodel.InboxViewGone, &f.providerID)
	require.NoError(t, err)
	require.Len(t, gone, 1)
	require.Equal(t, 2, gone[0].MissedSyncs)

	other := uint(999999)
	none, err := repo.ListView(ctx, domainmodel.InboxViewGone, &other)
	require.NoError(t, err)
	require.Empty(t, none)

	_, err = repo.ListView(ctx, "bogus", nil)
	require.Error(t, err)
}

// An offering with only a legacy cost (a backfilled one) shows each new
// synced cost against the legacy cost, which the row reports as the cost in
// force, until it is acknowledged; a newer synced cost brings it back. An
// offering with only synced costs compares against the acknowledged, else
// the previous, synced version.
func TestDiscoveryPriceChangedOverALegacyCostPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	prices := NewOfferingPriceRepository(f.tx)
	ctx := context.Background()

	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "legacy", Raw: json.RawMessage(`{}`)},
		{ProviderID: f.providerID, UpstreamModelID: "synced-only", Raw: json.RawMessage(`{}`)},
	}))
	listed, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	ids := map[string]uint{}
	for _, m := range listed {
		ids[m.UpstreamModelID] = m.ID
	}
	_, err = repo.SetMapped(ctx, ids["legacy"], f.pm1.ID)
	require.NoError(t, err)
	_, err = repo.SetMapped(ctx, ids["synced-only"], f.pm2.ID)
	require.NoError(t, err)
	changed := func() map[string]domainmodel.InboxRow {
		rows, err := repo.ListView(ctx, domainmodel.InboxViewPriceChanged, &f.providerID)
		require.NoError(t, err)
		out := map[string]domainmodel.InboxRow{}
		for _, r := range rows {
			out[r.UpstreamModelID] = r
		}
		return out
	}
	appendCost := func(pm uint, src domainmodel.CostSource, amount domainmodel.MicroUSD) domainmodel.CostVersion {
		v, err := prices.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: pm, Price: priceOf(amount), Source: src})
		require.NoError(t, err)
		return v
	}

	legacy := appendCost(f.pm1.ID, domainmodel.CostSourceLegacy, 10)
	require.Empty(t, changed(), "a legacy cost alone is nothing to decide")
	synced := appendCost(f.pm1.ID, domainmodel.CostSourceSynced, 12)
	rows := changed()
	require.Contains(t, rows, "legacy", "a synced cost over a legacy one is a price change")
	require.Equal(t, legacy.ID, rows["legacy"].EffectiveCost.ID)
	require.Equal(t, domainmodel.CostSourceLegacy, rows["legacy"].EffectiveCost.Source)
	require.Equal(t, synced.ID, rows["legacy"].NewestSyncedCost.ID)

	require.NoError(t, repo.SetAcknowledgedCost(ctx, ids["legacy"], synced.ID))
	require.NotContains(t, changed(), "legacy", "acknowledged")
	newer := appendCost(f.pm1.ID, domainmodel.CostSourceSynced, 14)
	rows = changed()
	require.Contains(t, rows, "legacy", "a newer synced cost reappears")
	require.Equal(t, newer.ID, rows["legacy"].NewestSyncedCost.ID)

	// Synced-only: the first version has no baseline; the next one differs
	// from it; acknowledged, it leaves; a third differing from the
	// acknowledged one is back.
	first := appendCost(f.pm2.ID, domainmodel.CostSourceSynced, 20)
	require.NotContains(t, changed(), "synced-only")
	second := appendCost(f.pm2.ID, domainmodel.CostSourceSynced, 22)
	rows = changed()
	require.Contains(t, rows, "synced-only")
	require.Equal(t, second.ID, rows["synced-only"].NewestSyncedCost.ID)
	require.Equal(t, domainmodel.CostSourceSynced, rows["synced-only"].EffectiveCost.Source)
	require.NotEqual(t, first.ID, second.ID)
	require.NoError(t, repo.SetAcknowledgedCost(ctx, ids["synced-only"], second.ID))
	require.NotContains(t, changed(), "synced-only")
	appendCost(f.pm2.ID, domainmodel.CostSourceSynced, 24)
	require.Contains(t, changed(), "synced-only")
}

// A JSON-escaped NUL is valid JSON that jsonb cannot store. It is replaced
// before the batch is measured and written, so the rest of the batch
// persists with it; an escaped backslash before u0000 is plain text and kept.
func TestDiscoveryUpsertStoresAPayloadWithANULEscapePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	ctx := context.Background()

	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "before", Raw: json.RawMessage(`{"id":"before"}`)},
		{ProviderID: f.providerID, UpstreamModelID: "nul", Raw: json.RawMessage(`{"id":"nul","description":"a\u0000b","note":"c\\u0000d"}`)},
		{ProviderID: f.providerID, UpstreamModelID: "after", Raw: json.RawMessage(`{"id":"after"}`)},
	}))
	listed, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	require.Len(t, listed, 3, "every row of the batch persists")
	byID := map[string]domainmodel.DiscoveredModel{}
	for _, m := range listed {
		byID[m.UpstreamModelID] = m
	}
	var nul map[string]string
	require.NoError(t, json.Unmarshal(byID["nul"].Raw, &nul))
	require.Equal(t, "a\ufffdb", nul["description"], "the NUL is replaced")
	require.Equal(t, `c\u0000d`, nul["note"], "an escaped backslash is plain text and kept")
	require.JSONEq(t, `{"id":"before"}`, string(byID["before"].Raw))
	require.JSONEq(t, `{"id":"after"}`, string(byID["after"].Raw))
}
