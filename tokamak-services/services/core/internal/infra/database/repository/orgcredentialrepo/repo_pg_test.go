package orgcredentialrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed repository test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "byok_test_" + hex.EncodeToString(raw)
	sep := "?"
	if strings.ContainsRune(dsn, '?') {
		sep = "&"
	}
	db, err := database.Connect(database.Config{DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema), MaxIdle: 2, MaxOpen: 4, LogLevel: gormlogger.Silent})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Every core migration, the schema included: the tables, the widened CHECK and
	// the redefined batch writer are all exercised below.
	if err := database.AutoMigrate(db, schema); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema))
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func TestRepositoryRoundTripsPostgres(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.Exec(`INSERT INTO organizations(public_id,name,slug) VALUES('org_byok','BYOK test','byok-test')`).Error; err != nil {
		t.Fatal(err)
	}
	var orgID uint
	db.Raw(`SELECT id FROM organizations WHERE public_id='org_byok'`).Scan(&orgID)
	if err := db.Exec(`INSERT INTO providers(public_id,display_name,kind,base_url) VALUES('prov_t','T','custom','http://x')`).Error; err != nil {
		t.Fatal(err)
	}
	var providerID uint
	db.Raw(`SELECT id FROM providers WHERE public_id='prov_t'`).Scan(&providerID)
	if err := db.Exec(`INSERT INTO provider_models(provider_id,public_id,kind,model_public_id,provider_original_model_id,pricing,token_limits,active)
	    VALUES(?, 'pmdl_t','custom','anthropic/claude-sonnet-5','claude-sonnet-5',
	    '{"lines":[{"unit":"per_1k_prompt_tokens","amount_micro_usd":2000,"currency":"USD"},{"unit":"per_1k_completion_tokens","amount_micro_usd":10000,"currency":"USD"}]}',
	    '{"context_length":1000000,"max_completion_tokens":128000}', true)`, providerID).Error; err != nil {
		t.Fatal(err)
	}

	repo := NewPostgresRepository(db)
	c := &orgcredential.Credential{PublicID: "opc_test1", OrganizationID: orgID, Kind: "anthropic", Alias: "prod", Ciphertext: "ct",
		KeyID: "v1", SecretHint: "sk-ant-…4f2a", AccountFingerprint: "fp", Status: orgcredential.StatusActive, SortOrder: 1}
	if err := repo.CreateCredential(ctx, c, []orgcredential.Model{
		{ModelPublicID: "anthropic/claude-sonnet-5", UpstreamModelID: "claude-sonnet-5", Enabled: true, Access: orgcredential.AccessVerified},
		{ModelPublicID: "anthropic/claude-fable-5", UpstreamModelID: "claude-fable-5", Enabled: false, Access: orgcredential.AccessDenied},
	}); err != nil {
		t.Fatal(err)
	}
	if c.ID == 0 {
		t.Fatal("create must set the id")
	}
	cands, err := repo.RouteCandidates(ctx, orgID, "anthropic/claude-sonnet-5")
	if err != nil || len(cands) != 1 || cands[0].Model.UpstreamModelID != "claude-sonnet-5" || cands[0].Credential.PublicID != "opc_test1" {
		t.Fatalf("candidates: %+v %v", cands, err)
	}
	if none, _ := repo.RouteCandidates(ctx, orgID, "anthropic/claude-fable-5"); len(none) != 0 {
		t.Fatal("a disabled mapping must not route")
	}
	if changed, err := repo.MarkInvalid(ctx, c.ID, "401 authentication_error", "rejected"); !changed || err != nil {
		t.Fatalf("mark invalid: %v %v", changed, err)
	}
	if changed, _ := repo.MarkInvalid(ctx, c.ID, "401", "again"); changed {
		t.Fatal("marking an invalid key again is not a change")
	}
	// An invalid key is still a candidate, with its status: the domain decides
	// whether it holds the model (org_only, a pin) or Tokamak may serve it.
	if cands, _ := repo.RouteCandidates(ctx, orgID, "anthropic/claude-sonnet-5"); len(cands) != 1 || cands[0].Credential.Status != orgcredential.StatusInvalid {
		t.Fatalf("an invalid key is returned with its status: %+v", cands)
	}

	// The budget split and the platform-route check run against the real schema.
	if _, err := repo.BudgetSplit(ctx, orgID); err != nil {
		t.Fatalf("budget split: %v", err)
	}
	if _, err := repo.MemberUsage(ctx, orgID, time.Now().Add(-time.Hour), time.Now(), 20); err != nil {
		t.Fatalf("member usage: %v", err)
	}
	if _, err := repo.PlatformRoutable(ctx, []string{"anthropic/claude-sonnet-5"}); err != nil {
		t.Fatalf("platform routable: %v", err)
	}

	// Settings, including the kinds array.
	if st, _ := repo.GetSettings(ctx, orgID); st.Precedence != orgcredential.PrecedenceOrgFirst || len(st.AllowedKinds) != 2 {
		t.Fatalf("default settings: %+v", st)
	}
	if err := repo.UpsertSettings(ctx, orgcredential.Settings{OrganizationID: orgID, Precedence: orgcredential.PrecedenceOrgOnly,
		FeeBPS: 500, AllowFallback: false, AllowedKinds: []string{"anthropic"}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := repo.GetSettings(ctx, orgID); st.Precedence != orgcredential.PrecedenceOrgOnly || st.FeeBPS != 500 || len(st.AllowedKinds) != 1 {
		t.Fatalf("saved settings: %+v", st)
	}
	// Strict organizations: a key, org_only, and BYOK on. With the feature off
	// the org's keys do not serve at all, so it is not listed.
	if ids, err := repo.StrictOrganizations(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("BYOK off: strict %v %v", ids, err)
	}
	if err := db.Exec(`UPDATE organizations SET enabled_features = '{"byok": true}'::jsonb WHERE id = ?`, orgID).Error; err != nil {
		t.Fatal(err)
	}
	if ids, err := repo.StrictOrganizations(ctx); err != nil || len(ids) != 1 || ids[0] != orgID {
		t.Fatalf("org_only with a key: strict %v %v", ids, err)
	}

	// Prices are append-only versions; clearing supersedes.
	lines := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1600, Currency: "USD"}}}
	for _, v := range []string{"org-v1-aaaa", "org-v1-bbbb"} {
		if err := repo.SetPrice(ctx, orgcredential.PriceOverride{OrganizationID: orgID, ModelPublicID: "anthropic/claude-sonnet-5",
			Source: "custom", Lines: lines, Version: v, EffectiveFrom: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	cur, err := repo.CurrentPrice(ctx, orgID, "anthropic/claude-sonnet-5")
	if err != nil || cur == nil || cur.Version != "org-v1-bbbb" || cur.Lines.Lines[0].Amount != 1600 {
		t.Fatalf("current price: %+v %v", cur, err)
	}
	var versions int
	db.Raw(`SELECT count(*) FROM org_model_prices WHERE organization_id = ?`, orgID).Scan(&versions)
	if versions != 2 {
		t.Fatalf("history must be kept: %d rows", versions)
	}
	if err := repo.ClearPrice(ctx, orgID, "anthropic/claude-sonnet-5"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := repo.CurrentPrice(ctx, orgID, "anthropic/claude-sonnet-5"); cur != nil {
		t.Fatal("clearing returns the model to list price")
	}

	// List price from the platform catalog row.
	list, err := repo.ListPrices(ctx, []string{"anthropic/claude-sonnet-5", "anthropic/claude-nothing"})
	if err != nil || len(list) != 1 || list["anthropic/claude-sonnet-5"].TokenLimits.MaxCompletionTokens != 128000 {
		t.Fatalf("list prices: %+v %v", list, err)
	}

	// A BYOK row through the REAL batch writer: the widened CHECK and the two
	// new columns must survive record_usage_batch.
	credID := c.ID
	src := "org_key"
	internal := decimal.RequireFromString("0.0056")
	listCost := decimal.RequireFromString("0.007")
	zero := decimal.Zero
	org64 := int64(orgID)
	usages := []*tokenusage.TokenUsage{{
		UserID: "1", OrganizationID: &org64, Model: "anthropic/claude-sonnet-5", Provider: "prod",
		PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500, CostBasis: "byok_internal",
		EstimatedCostUSD: internal, ProviderCostUSD: &zero, CredentialSource: &src, OrgCredentialID: &credID,
		ListCostUSD: &listCost, Source: "proxy", CreatedAt: time.Now(),
	}}
	if _, err := tokenusagerepo.NewTokenUsageGormRepository(db).CreateBatchWithRollups(ctx, usages); err != nil {
		t.Fatalf("batch write: %v", err)
	}
	rows, err := repo.UsageRows(ctx, orgID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(rows) != 1 {
		t.Fatalf("usage rows: %+v %v", rows, err)
	}
	r := rows[0]
	if r.Source != "org_key" || r.CredentialID == nil || *r.CredentialID != credID ||
		!decimal.RequireFromString(r.UsageCostUSD).Equal(internal) || !decimal.RequireFromString(r.ListCostUSD).Equal(listCost) ||
		!decimal.RequireFromString(r.ChargedUSD).IsZero() {
		t.Fatalf("split row: %+v", r)
	}
	if reqs, _ := repo.CredentialRequests(ctx, orgID, time.Now().Add(-time.Hour)); reqs[credID] != 1 {
		t.Fatalf("per-key requests: %v", reqs)
	}

	// The budget split attributes key-served spend the way the reservation
	// matched it: an org-key request reserves under the key's alias as its
	// provider (passthrough.providerKeyOf of byok Route.Provider), and its usage
	// row records the same alias. A policy scoped to that alias gets the share;
	// one scoped to a platform provider gets none.
	for _, provider := range []string{"prod", "Anthropic Platform"} {
		var pid int64
		if err := db.Raw(`INSERT INTO usage_limit_policies (scope_kind, scope_id, window_seconds, limit_usd, provider, enabled)
		    VALUES ('organization', ?, 3600, 100, ?, true) RETURNING id`, orgID, provider).Scan(&pid).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO usage_limit_windows (policy_id, subject_key, window_start, window_end, used_cost_usd)
		    VALUES (?, 'shared', now() - interval '30 minutes', now() + interval '30 minutes', 0.0056)`, pid).Error; err != nil {
			t.Fatal(err)
		}
	}
	split, err := repo.BudgetSplit(ctx, orgID)
	if err != nil || len(split) != 2 {
		t.Fatalf("budget split: %+v %v", split, err)
	}
	for _, line := range split {
		var provider string
		db.Raw(`SELECT provider FROM usage_limit_policies WHERE id = ?`, line.PolicyID).Scan(&provider)
		want := decimal.Zero
		if provider == "prod" {
			want = internal
		}
		if !decimal.RequireFromString(line.OrgKeyCostUSD).Equal(want) {
			t.Fatalf("policy scoped to %q: org-key share %s, want %s", provider, line.OrgKeyCostUSD, want)
		}
	}

	// Soft delete hides the key from every read.
	if err := repo.SoftDeleteCredential(ctx, orgID, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.GetCredential(ctx, orgID, "opc_test1"); got != nil {
		t.Fatal("a deleted key must not be readable")
	}
	var sealed string
	if err := db.Raw(`SELECT ciphertext FROM org_provider_credentials WHERE id = ?`, c.ID).Scan(&sealed).Error; err != nil || sealed != "" {
		t.Fatalf("a deleted key's secret is erased, not just hidden: %q %v", sealed, err)
	}
}
