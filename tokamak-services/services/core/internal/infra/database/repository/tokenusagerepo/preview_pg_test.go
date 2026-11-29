package tokenusagerepo

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/tokenusage"
)

// The preview reader attributes rows through the routing decision first and
// falls back to model and provider name for rows without one; it leaves out
// old rows, other offerings and bring-your-own-key rows.
func TestOfferingUsageReaderPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	ctx := context.Background()
	require.NoError(test, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (910001,'org_test','Test','test')`).Error)
	require.NoError(test, db.Exec(`INSERT INTO users(id,issuer,subject,email,auth_provider) VALUES (920001,'test','person','person@example.invalid','jwt')`).Error)
	var alpha uint
	require.NoError(test, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_alpha','openai','Alpha') RETURNING id`).Scan(&alpha).Error)
	require.NoError(test, db.Exec(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_beta','openai','Beta')`).Error)

	org := int64(910001)
	now := time.Now().UTC()
	charged := decimal.RequireFromString("0.5")
	credential := int64(1)
	reported, notReported := true, false
	decision := func(id uint) *string {
		s := fmt.Sprintf(`{"chosen_provider_model_id": %d, "reason": "x"}`, id)
		return &s
	}
	rows := []*tokenusage.TokenUsage{
		{RequestID: ptrString("decided"), RoutingDecision: decision(5), Model: "acme/m", Provider: "Beta", PromptTokens: 10, CacheCreation1hTokens: 1, CacheCreationTokens: 2},
		// A Realtime turn: the row carries its source to the preview.
		// It reported no usage: the row carries usage_reported = false.
		{RequestID: ptrString("fallback"), Model: "acme/m", Provider: "Alpha", PromptTokens: 20, Source: "realtime", UsageReported: &notReported},
		{RequestID: ptrString("other-offering"), RoutingDecision: decision(6), Model: "acme/m", Provider: "Alpha"},
		{RequestID: ptrString("decision-without-choice"), RoutingDecision: ptrString(`{"reason":"none"}`), Model: "acme/m", Provider: "Alpha", PromptTokens: 30},
		{RequestID: ptrString("other-model"), Model: "acme/other", Provider: "Alpha"},
		{RequestID: ptrString("other-provider"), Model: "acme/m", Provider: "Beta"},
		// Recorded under the offering's own routing key, not the model's id.
		{RequestID: ptrString("secondary-key"), Model: "acme/m-legacy", Provider: "Alpha", PromptTokens: 40, UsageReported: &reported},
		// The secondary key on a provider that does not serve it.
		{RequestID: ptrString("secondary-key-other-provider"), Model: "acme/m-legacy", Provider: "Beta", PromptTokens: 50},
		{RequestID: ptrString("too-old"), RoutingDecision: decision(5), Model: "acme/m", Provider: "Alpha", CreatedAt: now.Add(-40 * 24 * time.Hour)},
		{RequestID: ptrString("byok"), RoutingDecision: decision(5), Model: "acme/m", Provider: "Alpha", OrgCredentialID: &credential},
	}
	for _, row := range rows {
		row.UserID, row.OrganizationID, row.EstimatedCostUSD = "920001", &org, charged
		if row.Source == "" {
			row.Source = "proxy"
		}
		if row.CreatedAt.IsZero() {
			row.CreatedAt = now
		}
	}
	require.NoError(test, db.Create(&rows).Error)
	// "decided" carries a settled charge. A real seal needs a settlement
	// resolution, which migrationtest covers; in this throwaway schema the
	// seal triggers are disabled so the row can be marked settled directly.
	// Every other row stays unsettled: its estimated_cost_usd is an estimate,
	// not a charge.
	require.NoError(test, db.Exec(`ALTER TABLE token_usage DISABLE TRIGGER USER`).Error)
	require.NoError(test, db.Exec(`UPDATE token_usage SET settled_at = now() WHERE request_id = 'decided'`).Error)

	fallbacks := []offeringprice.FallbackKey{{ProviderID: alpha, ModelKey: "acme/m"}, {ProviderID: alpha, ModelKey: "acme/m-legacy"}}
	got, err := NewOfferingUsageReader(db).UsageForOfferings(ctx, []uint{5}, fallbacks, now.Add(-30*24*time.Hour))
	require.NoError(test, err)
	sort.Slice(got, func(i, j int) bool { return got[i].PromptTokens < got[j].PromptTokens })
	require.Len(test, got, 4)
	require.Equal(test, int64(40), got[3].PromptTokens, "the secondary key's fallback row is read")

	require.NotNil(test, got[0].ChosenOfferingID)
	require.Equal(test, uint(5), *got[0].ChosenOfferingID)
	require.Nil(test, got[0].ProviderID)
	require.Empty(test, got[0].ModelKey)
	require.Equal(test, int64(10), got[0].PromptTokens)
	require.Equal(test, int64(2), got[0].CacheWriteTokens)
	require.Equal(test, int64(1), got[0].CacheWrite1hTokens)
	require.True(test, got[0].RecordedUSD.Equal(charged))
	require.True(test, got[0].Settled, "a sealed row carries a settled charge")
	for _, unsettled := range got[1:] {
		require.False(test, unsettled.Settled, "an unsealed row's estimated_cost_usd is an estimate, not a charge")
		require.True(test, unsettled.RecordedUSD.Equal(charged))
	}
	require.Equal(test, &org, got[0].OrganizationID)
	require.Equal(test, "proxy", got[0].Source)
	require.Equal(test, "realtime", got[1].Source, "a Realtime row reads as one")
	// usage_reported reaches the preview from both branches, NULL as nil.
	require.Nil(test, got[0].UsageReported, "a row without the flag reads as nil")
	require.Equal(test, &notReported, got[1].UsageReported, "a row without reported usage reads as one")
	require.Equal(test, &reported, got[3].UsageReported)

	for _, fallback := range got[1:] {
		require.Nil(test, fallback.ChosenOfferingID)
		require.NotNil(test, fallback.ProviderID)
		require.Equal(test, alpha, *fallback.ProviderID)
	}
	// Each fallback row carries the key of the pair it matched.
	require.Equal(test, "acme/m", got[1].ModelKey)
	require.Equal(test, "acme/m", got[2].ModelKey)
	require.Equal(test, "acme/m-legacy", got[3].ModelKey)

	none, err := NewOfferingUsageReader(db).UsageForOfferings(ctx, nil, nil, now)
	require.NoError(test, err)
	require.Empty(test, none)
}

func ptrString(s string) *string { return &s }

// Fallback rows are matched by provider display name. When two live
// providers with that name both offer the key, affected or not, the reader
// marks the key's fallback rows ambiguous; a same-named provider without an
// offering under the key does not.
func TestOfferingUsageReaderMarksSharedProviderNamesPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	ctx := context.Background()
	require.NoError(test, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (910002,'org_shared','Shared','shared')`).Error)
	require.NoError(test, db.Exec(`INSERT INTO users(id,issuer,subject,email,auth_provider) VALUES (920001,'test','person','person@example.invalid','jwt')`).Error)
	var first, second, third uint
	require.NoError(test, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_shared_1','openai','Shared') RETURNING id`).Scan(&first).Error)
	require.NoError(test, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_shared_2','openai','Shared') RETURNING id`).Scan(&second).Error)
	require.NoError(test, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_shared_3','openai','Shared') RETURNING id`).Scan(&third).Error)
	offer := func(public string, provider uint, key string) uint {
		var id uint
		require.NoError(test, db.Raw(`INSERT INTO provider_models(public_id, provider_id, kind, model_public_id, model_display_name, provider_original_model_id, active, pricing)
			VALUES (?, ?, 'openai', ?, 'M', 'm', true, '{}') RETURNING id`, public, provider, key).Scan(&id).Error)
		return id
	}
	affected := offer("pmdl_shared_1", first, "acme/shared")
	offer("pmdl_shared_2", second, "acme/shared") // unaffected, same name and key
	offer("pmdl_shared_3", third, "acme/only")    // same name, another key

	org := int64(910002)
	now := time.Now().UTC()
	rows := []*tokenusage.TokenUsage{
		{RequestID: ptrString("shared-key"), Model: "acme/shared", Provider: "Shared", PromptTokens: 10},
		{RequestID: ptrString("only-key"), Model: "acme/only", Provider: "Shared", PromptTokens: 20},
	}
	for _, row := range rows {
		row.UserID, row.OrganizationID, row.Source, row.CreatedAt = "920001", &org, "proxy", now
	}
	require.NoError(test, db.Create(&rows).Error)

	// Previewing the first provider's offering: its key is served by two
	// providers named Shared, so its fallback row is ambiguous.
	got, err := NewOfferingUsageReader(db).UsageForOfferings(ctx, []uint{affected},
		[]offeringprice.FallbackKey{{ProviderID: first, ModelKey: "acme/shared"}}, now.Add(-time.Hour))
	require.NoError(test, err)
	require.Len(test, got, 1)
	require.True(test, got[0].AmbiguousProvider)

	// The third provider alone offers acme/only, so its row is not.
	got, err = NewOfferingUsageReader(db).UsageForOfferings(ctx, []uint{affected},
		[]offeringprice.FallbackKey{{ProviderID: third, ModelKey: "acme/only"}}, now.Add(-time.Hour))
	require.NoError(test, err)
	require.Len(test, got, 1)
	require.False(test, got[0].AmbiguousProvider)
	require.Equal(test, int64(20), got[0].PromptTokens)

	// Through the previewer, the ambiguous row is counted and left out.
	res, err := offeringprice.NewPreviewer(NewOfferingUsageReader(db)).Preview(ctx, []offeringprice.PreviewOffering{
		{OfferingID: affected, ProviderID: first, ModelKey: "acme/shared",
			Old: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1000, Currency: "USD"}}},
			New: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 2000, Currency: "USD"}}}},
	})
	require.NoError(test, err)
	require.Equal(test, 1, res.AmbiguousFallbackRows)
	require.Equal(test, 0, res.Rows)
}
