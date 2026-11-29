package orgcredential

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
)

const org = uint(7)

func newTestService(t *testing.T) (*Service, *memRepo) {
	t.Helper()
	repo := newMemRepo()
	for _, id := range []string{"anthropic/claude-sonnet-5", "anthropic/claude-opus-5-5", "anthropic/claude-fable-5",
		"anthropic/claude-haiku-4-5-20251001", "openai/gpt-6-sol"} {
		repo.catalog[id] = true
	}
	repo.list["anthropic/claude-sonnet-5"] = ListPrice{ModelPublicID: "anthropic/claude-sonnet-5", Pricing: pricing(2000, 10000)}
	repo.list["anthropic/claude-opus-5-5"] = ListPrice{ModelPublicID: "anthropic/claude-opus-5-5", Pricing: pricing(4000, 20000)}
	cipher := fakeCipher{}
	prober := fakeProber{
		listed: []string{"claude-sonnet-5", "claude-opus-5-5", "claude-fable-5", "claude-haiku-4-5-20251001"},
		denied: map[string]bool{"claude-fable-5": true},
	}
	svc := NewService(repo, cipher, prober, fakeFeatures{org: true}, Config{})
	svc.background = func(f func()) { f() }
	return svc, repo
}

func TestPriceConversionsAreExact(t *testing.T) {
	p := PriceOf(&domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 4000},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 20000},
		{Unit: domainmodel.Per1KCacheReadTokens, Amount: 200},
	}})
	if p.InputPerM != "4" || p.OutputPerM != "20" || p.CacheReadPerM != "0.2" || p.CacheWritePerM != "0" {
		t.Fatalf("per-million projection: %+v", p)
	}
	lines, err := LinesFromPrice(Price{InputPerM: "3.2", OutputPerM: "16", CacheWritePerM: "4", CacheReadPerM: "0.16"})
	if err != nil {
		t.Fatal(err)
	}
	if got := PriceOf(&lines); got.InputPerM != "3.2" || got.CacheReadPerM != "0.16" {
		t.Fatalf("round trip: %+v", got)
	}
	if _, err := LinesFromPrice(Price{InputPerM: "-1"}); err == nil {
		t.Fatal("a negative price must be refused")
	}
	var in *InputError
	if _, err := LinesFromPrice(Price{InputPerM: "abc"}); !errors.As(err, &in) {
		t.Fatalf("a malformed price is an input error, got %v", err)
	}
}

func TestDiscountAppliesPerLineAndRounds(t *testing.T) {
	got, err := DiscountLines(pricing(4000, 20000), 2000)
	if err != nil {
		t.Fatal(err)
	}
	p := PriceOf(&got)
	if p.InputPerM != "3.2" || p.OutputPerM != "16" || p.CacheWritePerM != "4" || p.CacheReadPerM != "0.32" {
		t.Fatalf("20%% off: %+v", p)
	}
	// 333 micro × 0.9 = 299.7 → 300 (half up).
	odd, _ := DiscountLines(domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 333}}}, 1000)
	if odd.Lines[0].Amount != 300 {
		t.Fatalf("rounding: %d", odd.Lines[0].Amount)
	}
	if _, err := DiscountLines(pricing(1, 1), 10001); err == nil {
		t.Fatal("a discount above 100% must be refused")
	}
}

func TestPricingVersionIsStableAndDistinct(t *testing.T) {
	a := PricingVersion("org", pricing(4000, 20000))
	if a != PricingVersion("org", pricing(4000, 20000)) || !strings.HasPrefix(a, "org-v1-") || len(a) != len("org-v1-")+12 {
		t.Fatalf("version: %q", a)
	}
	if a == PricingVersion("org", pricing(4000, 20001)) {
		t.Fatal("different lines must version differently")
	}
}

func TestCostOfMatchesCatalogArithmetic(t *testing.T) {
	// $2/M input, $10/M output: 1000 in + 500 out = 0.002 + 0.005.
	p := pricing(2000, 10000)
	if got := CostOf(&p, 1000, 500, 0, 0).String(); got != "0.007" {
		t.Fatalf("cost: %s", got)
	}
}

func TestTemplatesLoadAndMapOntoCatalogIDs(t *testing.T) {
	a, ok := TemplateFor(KindAnthropic)
	if !ok || !a.Speaks(DialectMessages) || a.Speaks(DialectChat) {
		t.Fatalf("anthropic template: %+v", a)
	}
	o, ok := TemplateFor(KindOpenAI)
	if !ok || !o.Speaks(DialectResponses) || !o.Speaks(DialectChat) {
		t.Fatalf("openai template: %+v", o)
	}
	for _, tpl := range Templates() {
		if !strings.HasPrefix(tpl.Endpoint, "https://") {
			t.Fatalf("%s endpoint must be https: %s", tpl.Kind, tpl.Endpoint)
		}
		for _, m := range tpl.Models {
			if !strings.HasPrefix(m.CatalogID, tpl.Kind+"/") {
				t.Fatalf("%s maps a foreign id %s", tpl.Kind, m.CatalogID)
			}
		}
	}
	d := ClientDefaultsFor(a, map[string]bool{"anthropic/claude-opus-5-5": true, "anthropic/claude-sonnet-5": true})
	if d.Opus != "anthropic/claude-opus-5-5" || d.OneMAlias != "anthropic/claude-opus-5-5[1m]" || d.Sonnet == "" || d.Haiku != "" {
		t.Fatalf("client defaults: %+v", d)
	}
}

func TestEndpointOverrideNeedsTheSwitch(t *testing.T) {
	overrides := ParseEndpointOverrides(" anthropic=http://stub:9877/v1/ , openai=http://stub:9877/v1,bogus")
	off := EndpointConfig{Overrides: overrides}
	if ep, _ := off.EndpointFor(KindAnthropic); ep.BaseURL != "https://api.anthropic.com/v1" {
		t.Fatalf("an override must be ignored unless allowed: %s", ep.BaseURL)
	}
	on := EndpointConfig{AllowOverride: true, Overrides: overrides}
	if ep, _ := on.EndpointFor(KindAnthropic); ep.BaseURL != "http://stub:9877/v1" {
		t.Fatalf("override: %s", ep.BaseURL)
	}
}

func TestSecretHintNeverRevealsTheSecret(t *testing.T) {
	cases := map[string]string{
		"sk-ant-api03-abcdefghijklmnop4f2a": "sk-ant-…4f2a",
		"sk-proj-abcdefghijk9c1e":           "sk-proj-…9c1e",
		"sk-ant-test-good-1":                "sk-ant-…od-1",
		"short":                             "…",
	}
	for in, want := range cases {
		if got := SecretHint(in); got != want {
			t.Errorf("SecretHint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpstreamErrorTypeReadsTheNestedType(t *testing.T) {
	anthropic := `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	if got := upstreamErrorType(anthropic, "x"); got != "authentication_error" {
		t.Fatalf("anthropic: %s", got)
	}
	openai := `{"error":{"message":"bad","type":"invalid_request_error","code":"invalid_api_key"}}`
	if got := upstreamErrorType(openai, "x"); got != "invalid_request_error" {
		t.Fatalf("openai: %s", got)
	}
	if got := upstreamErrorType("", "fallback"); got != "fallback" {
		t.Fatalf("empty: %s", got)
	}
}

func TestEverythingIsRefusedWhileTheFeatureIsOff(t *testing.T) {
	svc, _ := newTestService(t)
	if _, err := svc.List(context.Background(), 99); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("list: %v", err)
	}
	if _, err := svc.Create(context.Background(), 99, nil, CreateInput{Kind: KindAnthropic, Alias: "x", APIKey: "good"}); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("create: %v", err)
	}
	if r, err := svc.Route(context.Background(), RouteRequest{OrgID: 99, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r != nil || err != nil {
		t.Fatalf("route: %v %v", r, err)
	}
}

func TestCreateVerifiesTheKeyAndDerivesTheTemplateSet(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "bad-key-000000"}); !errors.Is(err, ErrKeyRejected) {
		t.Fatalf("a rejected key must not be stored: %v", err)
	}
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "Acme Anthropic", APIKey: "good-anthropic-key-4f2a"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Credential.SecretHint != "good-…4f2a" || strings.Contains(d.Credential.Ciphertext, "good-anthropic") {
		t.Fatalf("secret leaked or hint wrong: %+v", d.Credential)
	}
	enabled := map[string]bool{}
	for _, m := range d.Models {
		enabled[m.ModelPublicID] = m.Enabled
		if m.ModelPublicID == "anthropic/claude-fable-5" {
			t.Fatal("a model the key was denied must not be mapped")
		}
	}
	if !enabled["anthropic/claude-sonnet-5"] || !enabled["anthropic/claude-opus-5-5"] {
		t.Fatalf("recommended verified models must be enabled: %v", enabled)
	}
	if len(repo.events) == 0 || repo.events[0].Kind != EventCreated {
		t.Fatalf("created event: %+v", repo.events)
	}
}

func TestCreateRefusesAModelOutsideTheCatalog(t *testing.T) {
	svc, _ := newTestService(t)
	_, err := svc.Create(context.Background(), org, nil, CreateInput{Kind: KindAnthropic, Alias: "x", APIKey: "good-key-00000",
		Models: []ModelInput{{ModelPublicID: "anthropic/claude-imaginary", UpstreamModelID: "claude-imaginary", Enabled: true}}})
	var in *InputError
	if !errors.As(err, &in) {
		t.Fatalf("want an input error, got %v", err)
	}
}

func TestRouteServesTheMappedModelAtTheInternalPrice(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-route-1"})
	if err != nil {
		t.Fatal(err)
	}
	bps := 2000
	if err := svc.SetPrice(ctx, org, nil, PriceInput{ModelPublicID: "anthropic/claude-sonnet-5", Source: PriceSourceDiscount, DiscountBPS: &bps}); err != nil {
		t.Fatal(err)
	}
	r, err := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true})
	if err != nil || r == nil {
		t.Fatalf("route: %v %v", r, err)
	}
	if r.UpstreamModel != "claude-sonnet-5" || r.CredentialPublicID != d.Credential.PublicID || !r.Fallback {
		t.Fatalf("route: %+v", r)
	}
	if got := PriceOf(&r.InternalPricing); got.InputPerM != "1.6" {
		t.Fatalf("internal price must be the owner's: %+v", got)
	}
	if got := PriceOf(r.ListPricing); got.InputPerM != "2" {
		t.Fatalf("list price rides along: %+v", got)
	}
	if !strings.HasPrefix(r.PricingVersion, "org-v1-") {
		t.Fatalf("version: %s", r.PricingVersion)
	}
	cred := r.Credential()
	if cred.Source != credentialsource.SourceOrgKey || cred.Secret != "good-key-route-1" || cred.OrgCredentialID == nil {
		t.Fatalf("credential: %+v", cred)
	}
	if p := r.Provider(); p.Kind != domainmodel.ProviderAnthropic || p.BaseURL != "https://api.anthropic.com/v1" ||
		p.Metadata["capacity_group"] != "byok-"+d.Credential.PublicID {
		t.Fatalf("provider: %+v", p)
	}
	// A dialect the kind does not speak is not routed.
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectChat}); r != nil {
		t.Fatal("anthropic keys must not serve the chat dialect")
	}
	// platform_first leaves a platform-routable model on Tokamak.
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedencePlatformFirst, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}); r != nil {
		t.Fatal("platform_first must not route a platform-routable model to the org key")
	}
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r == nil {
		t.Fatal("platform_first still uses the org key for a model Tokamak cannot serve")
	}
}

func TestOrgOnlyAndPinnedForbidFallback(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-pin-1", Pinned: true}); err != nil {
		t.Fatal(err)
	}
	r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages})
	if r == nil || r.Fallback {
		t.Fatalf("a pinned key must not fall back: %+v", r)
	}
	if !svc.PinnedForKind(ctx, org, KindAnthropic) {
		t.Fatal("pin applies per kind")
	}
	for _, c := range repo.creds {
		c.Pinned = false
	}
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgOnly, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	svc.invalidate(org, "")
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r == nil || r.Fallback {
		t.Fatalf("org_only must not fall back: %+v", r)
	}
}

func TestObserveDisablesOn401AndDeniesARepeated403(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-obs-1"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages})
	svc.Observe(ctx, r, 429, `{"type":"error","error":{"type":"rate_limit_error"}}`)
	svc.Observe(ctx, r, 500, ``)
	if repo.creds[d.Credential.ID].Status != StatusActive {
		t.Fatal("429 and 5xx must never disable a key")
	}
	// One 403 can be about one request (a beta header the account lacks): it
	// fails or falls back that request and leaves the mapping serving.
	forbidden := `{"type":"error","error":{"type":"permission_error"}}`
	svc.Observe(ctx, r, 403, forbidden)
	svc.Observe(ctx, r, 403, forbidden)
	for _, m := range repo.models[d.Credential.ID] {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && (!m.Enabled || m.Access == AccessDenied) {
			t.Fatalf("two 403s must not deny the mapping yet: %+v", m)
		}
	}
	svc.Observe(ctx, r, 403, forbidden)
	for _, m := range repo.models[d.Credential.ID] {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && (m.Enabled || m.Access != AccessDenied) {
			t.Fatalf("403 must deny the mapping: %+v", m)
		}
	}
	if repo.creds[d.Credential.ID].Status != StatusActive {
		t.Fatal("403 is about the model, not the key")
	}
	r2, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-opus-5-5", Dialect: DialectMessages})
	svc.Observe(ctx, r2, 401, `{"type":"error","error":{"type":"authentication_error"}}`)
	if c := repo.creds[d.Credential.ID]; c.Status != StatusInvalid || !strings.Contains(*c.InvalidReason, "401") {
		t.Fatalf("401 must disable the key: %+v", c)
	}
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-opus-5-5", Dialect: DialectMessages}); r != nil {
		t.Fatal("an invalid key stops serving on the next request")
	}
	// Re-enabling a rejected secret is refused; rotating re-enables it.
	active := StatusActive
	if _, err := svc.Update(ctx, org, nil, d.Credential.PublicID, UpdateInput{Status: &active}); err == nil {
		t.Fatal("an invalid key must be rotated, not re-enabled")
	}
	if _, err := svc.Rotate(ctx, org, nil, d.Credential.PublicID, "good-key-obs-2"); err != nil {
		t.Fatal(err)
	}
	if c := repo.creds[d.Credential.ID]; c.Status != StatusActive || c.InvalidReason != nil {
		t.Fatalf("rotation re-enables: %+v", c)
	}
}

func TestCiphertextIsBoundToItsOrganization(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-aad-1"})
	if err != nil {
		t.Fatal(err)
	}
	moved := *repo.creds[d.Credential.ID]
	moved.OrganizationID = org + 1
	if _, err := svc.decrypt(&moved); err == nil {
		t.Fatal("a ciphertext moved to another organization must not decrypt")
	}
	repo.creds[d.Credential.ID].OrganizationID = org
	if secret, err := svc.decrypt(repo.creds[d.Credential.ID]); err != nil || secret != "good-key-aad-1" {
		t.Fatalf("decrypt: %q %v", secret, err)
	}
}

func TestDeleteStopsRoutingImmediately(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-del-1"})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r == nil {
		t.Fatal("expected a route before delete")
	}
	if err := svc.Delete(ctx, org, nil, d.Credential.PublicID); err != nil {
		t.Fatal(err)
	}
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r != nil {
		t.Fatal("a deleted key must stop serving immediately")
	}
}

func TestWritesRefuseWithoutACipher(t *testing.T) {
	repo := newMemRepo()
	svc := NewService(repo, nil, fakeProber{}, fakeFeatures{org: true}, Config{})
	if _, err := svc.Create(context.Background(), org, nil, CreateInput{Kind: KindAnthropic, Alias: "x", APIKey: "good"}); !errors.Is(err, ErrEncryptionUnconfigured) {
		t.Fatalf("want ErrEncryptionUnconfigured, got %v", err)
	}
}

func TestUsageSplitSeparatesTheThreeSources(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, _ := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-use-1"})
	id := d.Credential.ID
	day := svc.now().UTC()
	repo.usage = []UsageRow{
		{Source: SourceTokamak, Model: "openai/gpt-6-sol", Day: day, Requests: 10, UsageCostUSD: "12.50", ListCostUSD: "12.50", ChargedUSD: "12.50"},
		{Source: SourceOrgKey, CredentialID: &id, Model: "anthropic/claude-sonnet-5", Day: day, Requests: 40, UsageCostUSD: "8", ListCostUSD: "10", ChargedUSD: "0"},
		{Source: SourceOrgKeyFallback, Model: "anthropic/claude-sonnet-5", Day: day, Requests: 2, UsageCostUSD: "0.50", ListCostUSD: "0.50", ChargedUSD: "0.50"},
	}
	u, err := svc.Usage(ctx, org, 7)
	if err != nil {
		t.Fatal(err)
	}
	tt := u.Totals
	if tt.UsageCostUSD != "21.000000" || tt.ViaKeysCostUSD != "8.000000" || tt.ViaKeysListValueUSD != "10.000000" ||
		tt.TokamakUSD != "13.000000" || tt.ChargedUSD != "13.000000" || tt.RequestsViaKeys != 40 || tt.FallbackRequests != 2 {
		t.Fatalf("totals: %+v", tt)
	}
	var keyLine *SourceLine
	for i := range u.BySource {
		if u.BySource[i].Source == SourceOrgKey {
			keyLine = &u.BySource[i]
		}
	}
	if keyLine == nil || keyLine.Alias != "prod" || keyLine.ChargedUSD != "0.000000" {
		t.Fatalf("by source: %+v", u.BySource)
	}
	if len(u.Daily) != 7 {
		t.Fatalf("daily: %d", len(u.Daily))
	}
	if today := day.Format("2006-01-02"); u.Daily[6].Date != today || u.Daily[6].OrgKeyUSD != "8.000000" {
		t.Fatalf("today is the last day of the series: %+v", u.Daily[6])
	}
}

func TestUsageDailySeriesCoversTheWholeWindow(t *testing.T) {
	svc, repo := newTestService(t)
	first := svc.now().UTC().AddDate(0, 0, -6)
	repo.usage = []UsageRow{{Source: SourceTokamak, Model: "openai/gpt-6-sol", Day: first, Requests: 1, UsageCostUSD: "2", ListCostUSD: "2", ChargedUSD: "2"}}
	u, err := svc.Usage(context.Background(), org, 7)
	if err != nil {
		t.Fatal(err)
	}
	if u.Daily[0].Date != first.Format("2006-01-02") || u.Daily[0].TokamakUSD != "2.000000" {
		t.Fatalf("the window's first day must be in the chart the totals come from: %+v", u.Daily[0])
	}
	if !u.From.Equal(time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the window starts at the first day's midnight: %v", u.From)
	}
}

func TestPlatformFeeStaysZeroUntilOneIsCharged(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	fee := 250
	if _, err := svc.UpdatePlatform(ctx, org, nil, PlatformUpdate{FeeBPS: &fee}); err == nil {
		t.Fatal("a fee nothing charges must be refused")
	}
	zero, off := 0, false
	st, err := svc.UpdatePlatform(ctx, org, nil, PlatformUpdate{FeeBPS: &zero, AllowFallback: &off})
	if err != nil || st.FeeBPS != 0 || st.AllowFallback {
		t.Fatalf("fee 0 and the other switches still save: %+v %v", st, err)
	}
}

func TestAnUndecryptableKeyIsSkippedNotDisabled(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-dec-1"})
	if err != nil {
		t.Fatal(err)
	}
	// As if this server had the wrong encryption key.
	repo.creds[d.Credential.ID].Ciphertext = "not-a-ciphertext"
	repo.creds[d.Credential.ID].UpdatedAt = repo.creds[d.Credential.ID].UpdatedAt.Add(time.Second)
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}); r != nil {
		t.Fatal("a key this server cannot open must not serve")
	}
	c := repo.creds[d.Credential.ID]
	if c.Status != StatusActive || c.LastErrorCode == nil || *c.LastErrorCode != "decrypt_failed" {
		t.Fatalf("the key stays active for the servers that can open it, with the error recorded: %+v", c)
	}
}

func TestPinnedCheckFailsClosed(t *testing.T) {
	svc, repo := newTestService(t)
	repo.failList = true
	if !svc.PinnedForKind(context.Background(), org, KindAnthropic) {
		t.Fatal("an unreadable pin must not allow charged fallback")
	}
}

func TestAKeyCanBeDeletedAfterTheFeatureIsSwitchedOff(t *testing.T) {
	repo := newMemRepo()
	repo.catalog["anthropic/claude-sonnet-5"] = true
	features := fakeFeatures{org: true}
	svc := NewService(repo, fakeCipher{}, fakeProber{listed: []string{"claude-sonnet-5"}}, features, Config{})
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-off-1"})
	if err != nil {
		t.Fatal(err)
	}
	features[org] = false
	if _, err := svc.List(ctx, org); !errors.Is(err, ErrFeatureDisabled) {
		t.Fatalf("the keys stop being managed: %v", err)
	}
	if err := svc.Delete(ctx, org, nil, d.Credential.PublicID); err != nil {
		t.Fatalf("but a stored secret can still be removed: %v", err)
	}
	if _, stored := repo.creds[d.Credential.ID]; stored {
		t.Fatal("the key is gone")
	}
}

func TestMemberModelsReportTheKeyThatWouldServe(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	first, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "old", APIKey: "good-key-mm-1", SortOrder: intPtr(1)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "new", APIKey: "good-key-mm-2", SortOrder: intPtr(2)}); err != nil {
		t.Fatal(err)
	}
	repo.creds[first.Credential.ID].Status = StatusInvalid
	_, _, models, err := svc.MemberModels(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && (m.Status != StatusActive || m.Alias != "new") {
			t.Fatalf("an active key still serves the model, so the member row must say so: %+v", m)
		}
	}
}

func TestAnEmptyAllowedKindsListIsRefused(t *testing.T) {
	svc, _ := newTestService(t)
	if _, err := svc.UpdatePlatform(context.Background(), org, nil, PlatformUpdate{AllowedKinds: []string{}}); err == nil {
		t.Fatal("an empty list would silently refuse every kind")
	}
}

func intPtr(v int) *int { return &v }

func TestAKeyThatIsDownStillHoldsItsModelsWhenFallbackIsForbidden(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-held-1"})
	if err != nil {
		t.Fatal(err)
	}
	repo.creds[d.Credential.ID].Status = StatusInvalid // after a 401
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}

	if r, err := svc.Route(ctx, req); r != nil || err != nil {
		t.Fatalf("org_first: Tokamak serves once the key is down: %v %v", r, err)
	}
	keyOnly := req
	keyOnly.PlatformRoutable = false
	if _, err := svc.Route(ctx, keyOnly); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a model only the key serves answers 503 while the key is down, not a 404: %v", err)
	}
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgOnly, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	svc.invalidate(org, "")
	if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("org_only: a down key must refuse, not hand the request to charged Tokamak capacity: %v", err)
	}
	if r, err := svc.Route(ctx, RouteRequest{OrgID: org, Model: "openai/gpt-6-sol", Dialect: DialectChat, PlatformRoutable: true}); r != nil || err != nil {
		t.Fatalf("a model no key maps is Tokamak's: %v %v", r, err)
	}

	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgFirst, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	repo.creds[d.Credential.ID].Pinned = true
	svc.invalidate(org, "")
	if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a pin holds while its key is down: %v", err)
	}
	if !svc.PinnedForKind(ctx, org, KindAnthropic) {
		t.Fatal("and PinnedForKind agrees")
	}
}

func TestAnUndecryptableKeyIsRecordedOncePerMinute(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-dec-2"})
	if err != nil {
		t.Fatal(err)
	}
	repo.creds[d.Credential.ID].Ciphertext = "not-a-ciphertext"
	repo.creds[d.Credential.ID].UpdatedAt = repo.creds[d.Credential.ID].UpdatedAt.Add(time.Second)
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages}
	if r, _ := svc.Route(ctx, req); r != nil || repo.creds[d.Credential.ID].LastErrorCode == nil || *repo.creds[d.Credential.ID].LastErrorCode != "decrypt_failed" {
		t.Fatal("the first failure is recorded")
	}
	recorded := "sentinel"
	repo.creds[d.Credential.ID].LastErrorCode = &recorded
	_, _ = svc.Route(ctx, req)
	if *repo.creds[d.Credential.ID].LastErrorCode != "sentinel" {
		t.Fatal("a known decrypt failure must not be retried and re-recorded on every request")
	}
}

func TestMemberModelsSayWhetherADownKeyFallsBack(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-fb-1"})
	if err != nil {
		t.Fatal(err)
	}
	fallsBack := func() bool {
		t.Helper()
		_, _, models, err := svc.MemberModels(ctx, org)
		if err != nil || len(models) == 0 {
			t.Fatalf("member models: %v %v", models, err)
		}
		return models[0].FallsBack
	}
	if !fallsBack() {
		t.Fatal("org_first with fallback allowed falls back")
	}
	repo.keyOnly = map[string]bool{}
	_, _, models, _ := svc.MemberModels(ctx, org)
	repo.keyOnly[models[0].ModelPublicID] = true
	if fallsBack() {
		t.Fatal("a model only the key serves has nothing to fall back to")
	}
	repo.keyOnly = nil
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgFirst, AllowFallback: false, AllowedKinds: []string{KindAnthropic}})
	if fallsBack() {
		t.Fatal("the platform's fallback switch off: members must see Unavailable")
	}
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgFirst, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	repo.creds[d.Credential.ID].Pinned = true
	if fallsBack() {
		t.Fatal("a pinned kind never falls back")
	}
}

func TestAModelTheProviderNoLongerHasStopsOnlyItsMapping(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-404-1"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages})
	svc.Observe(ctx, r, 404, `{"type":"error","error":{"type":"invalid_request_error","message":"no such route"}}`)
	for _, m := range repo.models[d.Credential.ID] {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && !m.Enabled {
			t.Fatal("a 404 that is not about the model changes nothing")
		}
	}
	svc.Observe(ctx, r, 404, `{"type":"error","error":{"type":"not_found_error","message":"model: claude-sonnet-5"}}`)
	for _, m := range repo.models[d.Credential.ID] {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && (m.Enabled || m.Access != AccessUnlisted) {
			t.Fatalf("the mapping stops: %+v", m)
		}
	}
	if repo.creds[d.Credential.ID].Status != StatusActive {
		t.Fatal("the key keeps serving its other models")
	}
	if r, _ := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-opus-5-5", Dialect: DialectMessages}); r == nil {
		t.Fatal("other models still route")
	}
}

func TestDetailOffersTemplateModelsTheKeyDoesNotMapYet(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-new-1",
		Models: []ModelInput{{ModelPublicID: "anthropic/claude-sonnet-5", UpstreamModelID: "claude-sonnet-5", Enabled: true}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.Detail(ctx, org, d.Credential.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, m := range got.NewTemplateModels {
		offered[m.CatalogID] = true
	}
	if !offered["anthropic/claude-opus-5-5"] || offered["anthropic/claude-sonnet-5"] {
		t.Fatalf("offers the template's unmapped models, not the mapped one: %v", offered)
	}
	if offered["anthropic/claude-opus-5"] {
		t.Fatal("a template model the catalog does not have is never offered")
	}
	if got.RotatedAt != nil {
		t.Fatal("never rotated")
	}
	if _, err := svc.Rotate(ctx, org, nil, d.Credential.PublicID, "good-key-new-2"); err != nil {
		t.Fatal(err)
	}
	if got, _ = svc.Detail(ctx, org, d.Credential.PublicID); got.RotatedAt == nil {
		t.Fatal("the rotation is reported")
	}
}

func TestRekeyResealsUnderTheCurrentKey(t *testing.T) {
	repo := newMemRepo()
	repo.catalog["anthropic/claude-sonnet-5"] = true
	cipher := &rotatingCipher{current: "v1"}
	svc := NewService(repo, cipher, fakeProber{listed: []string{"claude-sonnet-5"}}, fakeFeatures{org: true}, Config{})
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-rekey-1"})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := svc.Rekey(ctx, 10); n != 0 {
		t.Fatal("nothing to do while every key is under the current id")
	}
	cipher.current = "v2" // the operator rotated the encryption key
	if n, err := svc.Rekey(ctx, 10); n != 1 || err != nil {
		t.Fatalf("rekey: %d %v", n, err)
	}
	c := repo.creds[d.Credential.ID]
	if c.KeyID != "v2" {
		t.Fatalf("re-sealed under the current key: %s", c.KeyID)
	}
	if secret, err := svc.decrypt(c); err != nil || secret != "good-key-rekey-1" {
		t.Fatalf("still the same secret: %q %v", secret, err)
	}
}

func TestReverifyDisablesWhatTheAccountNoLongerReaches(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-rv-1"})
	if err != nil {
		t.Fatal(err)
	}
	svc.prober.(fakeProber).denied["claude-sonnet-5"] = true // the plan changed upstream
	if next, err := svc.Reverify(ctx, 0, 100); next != 0 || err != nil {
		t.Fatalf("one short page completes the pass: %d %v", next, err)
	}
	for _, m := range repo.models[d.Credential.ID] {
		if m.ModelPublicID == "anthropic/claude-sonnet-5" && (m.Enabled || m.Access != AccessDenied) {
			t.Fatalf("a model the account lost stops serving from the key: %+v", m)
		}
	}
	if repo.creds[d.Credential.ID].Status != StatusActive {
		t.Fatal("the key itself still works")
	}

	c := repo.creds[d.Credential.ID]
	c.Ciphertext, _, _ = fakeCipher{}.Encrypt("revoked-key", aad(c.OrganizationID, c.PublicID))
	c.UpdatedAt = c.UpdatedAt.Add(time.Second)
	_, _ = svc.Reverify(ctx, 0, 100)
	if repo.creds[d.Credential.ID].Status != StatusInvalid {
		t.Fatal("a key the provider rejects in the daily check is disabled, as on the request path")
	}
}

func TestBudgetSplitNeverShowsMoreThanTheBudgetCounted(t *testing.T) {
	svc, repo := newTestService(t)
	repo.budgets = []BudgetSplitLine{
		{PolicyID: 1, UsedCostUSD: "10", OrgKeyCostUSD: "4"},
		{PolicyID: 2, UsedCostUSD: "1", OrgKeyCostUSD: "3"}, // key rows ahead of the window's settlement
	}
	lines, err := svc.BudgetSplit(context.Background(), org)
	if err != nil {
		t.Fatal(err)
	}
	if lines[0].OrgKeyCostUSD != "4.000000" || lines[0].TokamakCostUSD != "6.000000" {
		t.Fatalf("split: %+v", lines[0])
	}
	if lines[1].OrgKeyCostUSD != "1.000000" || lines[1].TokamakCostUSD != "0.000000" {
		t.Fatalf("capped at what the budget counted: %+v", lines[1])
	}
}

func TestUsageListsMembersWithTheirKeyShare(t *testing.T) {
	svc, repo := newTestService(t)
	repo.members = []MemberUsageRow{{UserID: "42", Requests: 10, ViaKeyRequests: 9, UsageCostUSD: "1.5"}, {UserID: "service", Requests: 1, UsageCostUSD: "0.1"}}
	u, err := svc.Usage(context.Background(), org, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.ByMember) != 2 || u.ByMember[0].ViaKeyRequests != 9 || u.ByMember[0].UsageCostUSD != "1.500000" {
		t.Fatalf("members: %+v", u.ByMember)
	}
	if u.ByMember[1].Email != "" {
		t.Fatal("a non-numeric subject has no email, and is still listed")
	}
}

// An organization's agent has no email: its member line carries the agent's
// name and says it is an agent, so it never reads as a nameless person.
func TestUsageLabelsAgentMembers(t *testing.T) {
	svc, repo := newTestService(t)
	repo.members = []MemberUsageRow{{UserID: "42", Requests: 3, UsageCostUSD: "1"}, {UserID: "77", Requests: 2, UsageCostUSD: "0.5", Agent: true, AgentName: "invoice-reader"}}
	u, err := svc.Usage(context.Background(), org, 7)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.ByMember[1]; got.Name != "invoice-reader" || got.PrincipalKind != "agent" {
		t.Fatalf("agent line: %+v", got)
	}
	if got := u.ByMember[0]; got.Name != "" || got.PrincipalKind != "" {
		t.Fatalf("a person's line is not relabelled: %+v", got)
	}
}

// flakyFeatures has BYOK on for every org, and fails the lookup while err is set.
type flakyFeatures struct{ err error }

func (f *flakyFeatures) FeatureEnabled(context.Context, uint, string) (bool, error) {
	return f.err == nil, f.err
}

// A failed feature lookup is not "BYOK off": it is returned rather than
// cached, and an organization whose keys must not fall back is refused rather
// than served, and charged, on Tokamak.
func TestRouteFeatureLookupFailureIsNotBYOKOff(t *testing.T) {
	svc, repo := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-flaky-1"}); err != nil {
		t.Fatal(err)
	}
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
	if r, err := svc.Route(ctx, req); err != nil || r == nil {
		t.Fatalf("route: %v %v", r, err)
	}

	// Your key first: the error is returned (the request path serves on
	// Tokamak), and nothing is cached, so recovery is immediate.
	features.err = errors.New("organizations: connection refused")
	if r, err := svc.Route(ctx, req); r != nil || err == nil || errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a failed lookup must be an error, not a route or a refusal: %v %v", r, err)
	}
	features.err = nil
	if r, err := svc.Route(ctx, req); err != nil || r == nil {
		t.Fatalf("a failed lookup must not be cached as BYOK off: %v %v", r, err)
	}

	// Your key only: once seen strict, a failed lookup refuses.
	_ = repo.UpsertSettings(ctx, Settings{OrganizationID: org, Precedence: PrecedenceOrgOnly, AllowFallback: true, AllowedKinds: []string{KindAnthropic}})
	if r, err := svc.Route(ctx, req); err != nil || r == nil {
		t.Fatalf("org_only route: %v %v", r, err)
	}
	features.err = errors.New("organizations: connection refused")
	if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("org_only with a failed lookup must refuse, got %v", err)
	}
	// A failed repository read is refused the same way.
	features.err = nil
	repo.failCount = errors.New("credentials: timeout")
	if _, err := svc.Route(ctx, RouteRequest{OrgID: org, Model: "anthropic/claude-opus-5-5", Dialect: DialectMessages, PlatformRoutable: true}); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("org_only with a failed key read must refuse, got %v", err)
	}
	repo.failCount = nil
}

// A stored Responses object lives in the organization's account: a failed
// feature read is an error and BYOK switched off is "key unavailable" — never
// a missing response. Only a deleted key reads as not found.
func TestRouteForResponseDistinguishesUnavailableFromGone(t *testing.T) {
	svc, _ := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindOpenAI, Alias: "prod", APIKey: "good-key-resp-1"})
	if err != nil {
		t.Fatal(err)
	}
	id := d.Credential.ID
	if r, err := svc.RouteForResponse(ctx, org, id); err != nil || r == nil || r.CredentialID != id {
		t.Fatalf("route for response: %v %v", r, err)
	}
	features.err = errors.New("organizations: connection refused")
	if r, err := svc.RouteForResponse(ctx, org, id); r != nil || err == nil || errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a failed feature read must be an error: %v %v", r, err)
	}
	features.err = nil
	svc.features = fakeFeatures{} // BYOK off for every org
	if _, err := svc.RouteForResponse(ctx, org, id); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("BYOK off must answer key unavailable, got %v", err)
	}
	svc.features = features
	disabled := StatusDisabled
	if _, err := svc.Update(ctx, org, nil, d.Credential.PublicID, UpdateInput{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RouteForResponse(ctx, org, id); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a disabled key must answer key unavailable, got %v", err)
	}
	if err := svc.Delete(ctx, org, nil, d.Credential.PublicID); err != nil {
		t.Fatal(err)
	}
	if r, err := svc.RouteForResponse(ctx, org, id); r != nil || err != nil {
		t.Fatalf("a deleted key reads as not found: %v %v", r, err)
	}
}

// Which organizations must not fall back is read from the database, not
// learned from traffic: a replica that has never routed for the org (fresh
// start, a new replica, an idle org) still refuses when the lookup fails, and
// a failed re-read keeps the last set.
func TestStrictOrganizationsAreKnownWithoutTraffic(t *testing.T) {
	svc, repo := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-strict-1", Pinned: true}); err != nil {
		t.Fatal(err)
	}
	// A fresh service over the same data: nothing routed yet.
	fresh := NewService(repo, fakeCipher{}, fakeProber{}, features, Config{})
	fresh.background = func(f func()) { f() }
	if err := fresh.RefreshStrict(ctx); err != nil {
		t.Fatal(err)
	}
	features.err = errors.New("organizations: connection refused")
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
	if _, err := fresh.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a pinned org with a failed lookup must refuse on a fresh replica, got %v", err)
	}
	// A failed re-read keeps the set.
	repo.failCount = errors.New("credentials: timeout")
	if err := fresh.RefreshStrict(ctx); err == nil {
		t.Fatal("the re-read should fail")
	}
	if _, err := fresh.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("a failed re-read must keep the org strict, got %v", err)
	}
	repo.failCount = nil
	// An org that is not strict is served on Tokamak when its lookup fails.
	other := org + 1
	if _, err := fresh.Route(ctx, RouteRequest{OrgID: other, Model: req.Model, Dialect: req.Dialect, PlatformRoutable: true}); err == nil || errors.Is(err, ErrNoServableKey) {
		t.Fatalf("an organization that is not strict gets the error (served on Tokamak), got %v", err)
	}
}

// Switching to Your key only makes the organization strict on this server at
// once, before any request has been routed under the new setting.
func TestUpdatePrecedenceMakesTheOrgStrictAtOnce(t *testing.T) {
	svc, _ := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-prec-1"}); err != nil {
		t.Fatal(err)
	}
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
	if _, err := svc.UpdatePrecedence(ctx, org, nil, PrecedenceOrgOnly); err != nil {
		t.Fatal(err)
	}
	features.err = errors.New("organizations: connection refused")
	if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("right after switching to org_only a failed lookup must refuse, got %v", err)
	}
	features.err = nil
	if _, err := svc.UpdatePrecedence(ctx, org, nil, PrecedenceOrgFirst); err != nil {
		t.Fatal(err)
	}
	features.err = errors.New("organizations: connection refused")
	if _, err := svc.Route(ctx, req); err == nil || errors.Is(err, ErrNoServableKey) {
		t.Fatalf("after switching back, a failed lookup is served on Tokamak, got %v", err)
	}
}

// A write that makes the organization strict does so on this server before
// its background re-read has run: in production that re-read is a goroutine,
// and one already running skips it.
func TestAStrictWriteDoesNotWaitForTheReRead(t *testing.T) {
	off, on := false, true
	for name, write := range map[string]func(*Service, string) error{
		"your key only": func(svc *Service, _ string) error {
			_, err := svc.UpdatePrecedence(context.Background(), org, nil, PrecedenceOrgOnly)
			return err
		},
		"fallback off": func(svc *Service, _ string) error {
			_, err := svc.UpdatePlatform(context.Background(), org, nil, PlatformUpdate{AllowFallback: &off})
			return err
		},
		"pin a key": func(svc *Service, publicID string) error {
			_, err := svc.Update(context.Background(), org, nil, publicID, UpdateInput{Pinned: &on})
			return err
		},
		"add a pinned key": func(svc *Service, _ string) error {
			_, err := svc.Create(context.Background(), org, nil, CreateInput{Kind: KindOpenAI, Alias: "second", APIKey: "good-key-sync-2", Pinned: true})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, _ := newTestService(t)
			features := &flakyFeatures{}
			svc.features = features
			ctx := context.Background()
			d, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-sync-1"})
			if err != nil {
				t.Fatal(err)
			}
			svc.background = func(func()) {} // the re-read never gets to run
			if err := write(svc, d.Credential.PublicID); err != nil {
				t.Fatal(err)
			}
			features.err = errors.New("organizations: connection refused")
			req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
			if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
				t.Fatalf("right after the write a failed lookup must refuse, got %v", err)
			}
		})
	}
}

// A re-read that read the database before a strict write committed does not
// take the organization back out, even when the re-read after it fails.
func TestAStaleReReadKeepsAStrictWrite(t *testing.T) {
	svc, repo := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-stale-1"}); err != nil {
		t.Fatal(err)
	}
	repo.afterStrict = func() {
		if _, err := svc.UpdatePrecedence(ctx, org, nil, PrecedenceOrgOnly); err != nil {
			t.Error(err)
		}
		repo.failCount = errors.New("credentials: timeout") // the follow-up re-read fails
	}
	svc.refreshStrictAsync()
	repo.failCount = nil
	features.err = errors.New("organizations: connection refused")
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
	if _, err := svc.Route(ctx, req); !errors.Is(err, ErrNoServableKey) {
		t.Fatalf("the stale re-read must keep the org strict, got %v", err)
	}
}

// A re-read asked for while another runs is not dropped: the running one runs
// again, so a write that lifts strictness is seen without waiting a minute.
func TestAReReadAskedForWhileOneRunsIsNotDropped(t *testing.T) {
	svc, repo := newTestService(t)
	features := &flakyFeatures{}
	svc.features = features
	ctx := context.Background()
	if _, err := svc.Create(ctx, org, nil, CreateInput{Kind: KindAnthropic, Alias: "prod", APIKey: "good-key-again-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdatePrecedence(ctx, org, nil, PrecedenceOrgOnly); err != nil {
		t.Fatal(err)
	}
	repo.afterStrict = func() {
		if _, err := svc.UpdatePrecedence(ctx, org, nil, PrecedenceOrgFirst); err != nil {
			t.Error(err)
		}
	}
	svc.refreshStrictAsync()
	features.err = errors.New("organizations: connection refused")
	req := RouteRequest{OrgID: org, Model: "anthropic/claude-sonnet-5", Dialect: DialectMessages, PlatformRoutable: true}
	if _, err := svc.Route(ctx, req); err == nil || errors.Is(err, ErrNoServableKey) {
		t.Fatalf("after the lifting write's re-read, a failed lookup is served on Tokamak, got %v", err)
	}
}
