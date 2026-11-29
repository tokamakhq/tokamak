package organization

import (
	"context"
	"testing"
)

func TestFeatureEnabled_MissingKeyMeansEnabled(t *testing.T) {
	// A missing key resolves to the key's default: on for the surfaces, off
	// for the member-usage opt-in (TestMemberUsageTransparencyDefaultsOff).
	org := &Organization{}
	for _, key := range KnownFeatures() {
		if org.FeatureEnabled(key) != featureDefault(key) {
			t.Fatalf("empty map: %s should resolve to its default %v", key, featureDefault(key))
		}
	}
	org.EnabledFeatures = map[string]bool{FeatureAnalytics: false}
	if org.FeatureEnabled(FeatureAnalytics) {
		t.Fatal("explicit false must win")
	}
	if !org.FeatureEnabled(FeatureMemberUsageTransparency) {
		t.Fatal("missing key must stay enabled")
	}
}

func TestLegacyFeatureAliasesReadAndWriteAsTheCurrentKey(t *testing.T) {
	// A row migrated by the schema holds only the current key; the old name reads
	// through to it and is answered beside it, so a launcher built before
	// the rename still sees the prompt-summaries decision.
	org := &Organization{EnabledFeatures: map[string]bool{FeatureInsights: true, FeatureInsightsPromptSummaries: true}}
	if !org.FeatureEnabled("pulse") || !org.FeatureEnabled("pulse_prompt_summaries") {
		t.Fatal("legacy names do not read through to the current keys")
	}
	if featureDefault("pulse") || featureDefault("pulse_prompt_summaries") {
		t.Fatal("legacy names must default OFF like their current keys")
	}
	resolved := org.ResolvedFeatures()
	if !resolved["pulse"] || !resolved["pulse_prompt_summaries"] || !resolved[FeatureInsights] {
		t.Fatalf("resolved = %v", resolved)
	}
	// A write under the old name lands on the current key.
	merged, err := MergeFeatures(context.Background(), map[string]bool{}, map[string]bool{"pulse": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, stored := merged["pulse"]; stored || !merged[FeatureInsights] {
		t.Fatalf("merged = %v", merged)
	}
	// Both names with different values is refused, not resolved by map order.
	if _, err := MergeFeatures(context.Background(), map[string]bool{}, map[string]bool{"pulse": true, FeatureInsights: false}); err == nil {
		t.Fatal("conflicting old and new names accepted")
	}
}

func TestResolvedFeatures_FillsAllKnownKeys(t *testing.T) {
	org := &Organization{EnabledFeatures: map[string]bool{FeatureAnalytics: false}}
	resolved := org.ResolvedFeatures()
	// Every known key, plus each legacy alias beside its current key.
	if len(resolved) != len(KnownFeatures())+len(LegacyFeatureAliases) {
		t.Fatalf("resolved has %d keys, want %d", len(resolved), len(KnownFeatures())+len(LegacyFeatureAliases))
	}
	if resolved[FeatureAnalytics] {
		t.Fatal("analytics should stay disabled")
	}
	if !resolved[FeatureMemberUsageTransparency] {
		t.Fatal("member usage transparency should resolve enabled")
	}
}

func TestMergeFeatures_RejectsUnknownKey(t *testing.T) {
	if _, err := MergeFeatures(context.Background(), nil, map[string]bool{"bogus": true}); err == nil {
		t.Fatal("expected validation error for unknown key")
	}
	merged, err := MergeFeatures(context.Background(),
		map[string]bool{FeatureAnalytics: false},
		map[string]bool{FeatureMemberUsageTransparency: false})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged[FeatureAnalytics] || merged[FeatureMemberUsageTransparency] {
		t.Fatalf("merged = %v, want analytics+member usage transparency false", merged)
	}
}

func TestCreateOrganization_Templates(t *testing.T) {
	svc, store, _ := newTestService()

	full, err := svc.CreateOrganization(context.Background(), "Full Org", OrgTemplateFullWorkspace, "")
	if err != nil {
		t.Fatalf("create full: %v", err)
	}
	for key, enabled := range store.orgs[full.ID].ResolvedFeatures() {
		if enabled != featureDefault(key) {
			t.Fatalf("full_workspace: %s = %v, want its default %v", key, enabled, featureDefault(key))
		}
	}
	// A full workspace starts with member usage transparency ON, like every
	// other key. An organization that wants it restricted stores an explicit
	// false through PATCH /features.
	if !store.orgs[full.ID].FeatureEnabled(FeatureMemberUsageTransparency) {
		t.Fatal("full_workspace must seed member usage transparency on")
	}

	api, err := svc.CreateOrganization(context.Background(), "API Org", OrgTemplateAPIOnly, "")
	if err != nil {
		t.Fatalf("create api_only: %v", err)
	}
	persisted := store.orgs[api.ID]
	for key, enabled := range persisted.ResolvedFeatures() {
		if enabled {
			t.Fatalf("api_only: %s should be disabled", key)
		}
	}
	// All keys are written explicitly so default-true semantics can't
	// silently re-enable a feature later.
	if len(persisted.EnabledFeatures) != len(KnownFeatures()) {
		t.Fatalf("api_only stored %d keys, want %d explicit", len(persisted.EnabledFeatures), len(KnownFeatures()))
	}

	if _, err := svc.CreateOrganization(context.Background(), "Bad", "no-such-template", ""); err == nil {
		t.Fatal("expected validation error for unknown template")
	}
}

func TestUpdateOrganizationFeatures(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[7] = &Organization{ID: 7, Name: "Org7"}

	resolved, err := svc.UpdateOrganizationFeatures(context.Background(), 7, map[string]bool{FeatureAnalytics: false})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if resolved[FeatureAnalytics] {
		t.Fatal("analytics should be disabled after update")
	}
	if !resolved[FeatureMemberUsageTransparency] {
		t.Fatal("untouched keys must stay enabled")
	}

	// Partial merge keeps the earlier write.
	resolved, err = svc.UpdateOrganizationFeatures(context.Background(), 7, map[string]bool{FeatureMemberUsageTransparency: false})
	if err != nil {
		t.Fatalf("second update: %v", err)
	}
	if resolved[FeatureAnalytics] || resolved[FeatureMemberUsageTransparency] {
		t.Fatalf("resolved = %v, want analytics+member usage transparency disabled", resolved)
	}

	if _, err := svc.UpdateOrganizationFeatures(context.Background(), 7, map[string]bool{"bogus": true}); err == nil {
		t.Fatal("expected validation error for unknown key")
	}
	if _, err := svc.UpdateOrganizationFeatures(context.Background(), 999, map[string]bool{FeatureAnalytics: false}); err == nil {
		t.Fatal("expected not-found for missing org")
	}
}

func TestServiceFeatureEnabled_DefaultOrgFallback(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[1] = &Organization{ID: 1, Name: "Default", IsDefault: true, EnabledFeatures: map[string]bool{FeatureAnalytics: false}}

	enabled, err := svc.FeatureEnabled(context.Background(), 0, FeatureAnalytics)
	if err != nil {
		t.Fatalf("FeatureEnabled(0): %v", err)
	}
	if enabled {
		t.Fatal("orgID 0 must resolve the default org's explicit false")
	}
	enabled, err = svc.FeatureEnabled(context.Background(), 0, FeatureMemberUsageTransparency)
	if err != nil || !enabled {
		t.Fatalf("member usage transparency = %v (err %v), want enabled", enabled, err)
	}
}

// TestMemberUsageTransparencyDefaultsOn: a missing key, a nil map and a nil
// organization all resolve member usage transparency to ON, like every other
// key — and an explicit false is honoured, which is how an organization that
// wants the usage surface admin-only gets it.
func TestMemberUsageTransparencyDefaultsOn(t *testing.T) {
	var none *Organization
	if !none.FeatureEnabled(FeatureMemberUsageTransparency) {
		t.Fatal("nil organization must resolve member usage transparency on")
	}
	if !none.FeatureEnabled(FeatureAnalytics) {
		t.Fatal("nil organization must keep the analytics surface on")
	}
	org := &Organization{ID: 1}
	if !org.FeatureEnabled(FeatureMemberUsageTransparency) {
		t.Fatal("an organization that never set the key must resolve it to on")
	}
	resolved := org.ResolvedFeatures()
	if !resolved[FeatureMemberUsageTransparency] || !resolved[FeatureAnalytics] {
		t.Fatalf("resolved = %v", resolved)
	}
	// The opt-OUT is the half that carries the privacy decision now: an
	// organization that stored false keeps it, and this default must not
	// reach past it.
	org.EnabledFeatures = map[string]bool{FeatureMemberUsageTransparency: false}
	if org.FeatureEnabled(FeatureMemberUsageTransparency) {
		t.Fatal("an explicit opt-out must be honoured over the default")
	}
	if org.ResolvedFeatures()[FeatureMemberUsageTransparency] {
		t.Fatal("ResolvedFeatures must report the stored false, not the default")
	}
	if !IsValidFeatureKey(FeatureMemberUsageTransparency) {
		t.Fatal("the key must be part of the catalog so PATCH /features accepts it")
	}
}
