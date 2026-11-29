package claudepool

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/core/internal/domain/credentialsource"
)

// ── fakes ───────────────────────────────────────────────────────────────────

type fakeRepo struct {
	settings    *OrgSettings
	settingsErr error
	rows        []Credential
	invalid     []int64
	rateLimited map[int64]time.Time
	used        []int64
}

func (f *fakeRepo) GetOrgSettings(context.Context, uint) (*OrgSettings, error) {
	return f.settings, f.settingsErr
}
func (f *fakeRepo) UpsertOrgSettings(_ context.Context, s *OrgSettings) error {
	f.settings = s
	return nil
}
func (f *fakeRepo) ListCredentials(context.Context, uint) ([]Credential, error) { return f.rows, nil }
func (f *fakeRepo) ListSelectable(context.Context, uint, uint) ([]Credential, error) {
	out := make([]Credential, 0, len(f.rows))
	for _, r := range f.rows {
		if r.Status == StatusActive {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeRepo) GetCredential(_ context.Context, _ uint, id int64) (*Credential, error) {
	for i := range f.rows {
		if f.rows[i].ID == id {
			c := f.rows[i]
			return &c, nil
		}
	}
	return nil, nil
}
func (f *fakeRepo) CreateCredential(_ context.Context, c *Credential) error {
	c.ID = int64(len(f.rows) + 1)
	f.rows = append(f.rows, *c)
	return nil
}
func (f *fakeRepo) SetStatus(_ context.Context, _ uint, id int64, status string) error {
	for i := range f.rows {
		if f.rows[i].ID == id {
			f.rows[i].Status = status
		}
	}
	return nil
}
func (f *fakeRepo) MarkRateLimited(_ context.Context, id int64, until time.Time) error {
	if f.rateLimited == nil {
		f.rateLimited = map[int64]time.Time{}
	}
	f.rateLimited[id] = until
	return nil
}
func (f *fakeRepo) MarkInvalid(_ context.Context, id int64) error {
	f.invalid = append(f.invalid, id)
	return nil
}
func (f *fakeRepo) RecordUse(_ context.Context, id int64, _ Observation, _ time.Time) error {
	f.used = append(f.used, id)
	return nil
}
func (f *fakeRepo) ListForRekey(context.Context, string, []string, int) ([]Credential, error) {
	return nil, nil
}
func (f *fakeRepo) UpdateCiphertext(context.Context, int64, string, string) error { return nil }
func (f *fakeRepo) PooledUsageSince(context.Context, uint, time.Time) (UsageSummary, map[int64]UsageSummary, error) {
	return UsageSummary{CostUSD: "0"}, nil, nil
}

// plainCipher stores "enc:" + plaintext so tests can read the secret back.
type plainCipher struct{ failOn string }

func (plainCipher) CurrentKeyID() string        { return "v1" }
func (plainCipher) DecryptableKeyIDs() []string { return []string{"v1", LegacyKeyID} }
func (plainCipher) Encrypt(p, _ string) (string, string, error) {
	return "enc:" + p, "v1", nil
}
func (c plainCipher) Decrypt(_, ct, _ string) (string, error) {
	if c.failOn != "" && ct == c.failOn {
		return "", errors.New("boom")
	}
	return ct[len("enc:"):], nil
}

func active(id int64, secret string) Credential {
	return Credential{ID: id, OrganizationID: 7, TokenType: TokenTypeSetupToken, Ciphertext: "enc:" + secret, KeyID: "v1", Status: StatusActive}
}

func newSvc(repo *fakeRepo, cipher Cipher) *Service {
	s := NewService(repo, cipher, nil, Config{PlatformEnabled: true, UtilizationCeiling: 0.9, AffinityTTL: time.Minute})
	s.now = func() time.Time { return time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC) }
	return s
}

func org(id uint) *uint { return &id }

var claudeCodeShape = RequestShape{Model: "claude-sonnet-4-5", FirstSystemBlock: ClaudeCodeIdentity}

var anthropicEndpoints = []string{"https://api.anthropic.com/v1"}

// ── tests ───────────────────────────────────────────────────────────────────

func TestBegin_OffByDefault(t *testing.T) {
	repo := &fakeRepo{rows: []Credential{active(1, "tok")}}
	// No settings row at all → off.
	if s := newSvc(repo, plainCipher{}).Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape}); s != nil {
		t.Fatal("pool must be OFF when the org has no settings row")
	}
	// Explicitly disabled row → off.
	repo.settings = &OrgSettings{OrganizationID: 7, Enabled: false}
	if s := newSvc(repo, plainCipher{}).Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape}); s != nil {
		t.Fatal("pool must be OFF when the org row says disabled")
	}
	// Platform switch off beats an enabled org.
	repo.settings = &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst}
	svc := NewService(repo, plainCipher{}, nil, Config{PlatformEnabled: false})
	if s := svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape}); s != nil {
		t.Fatal("platform switch off must win over an enabled org")
	}
}

func TestBegin_NilSessionIsProviderKeyEverywhere(t *testing.T) {
	var s *Session
	if s.Credential() != nil {
		t.Fatal("nil session must read as provider key with no injection")
	}
	src, id := s.Served()
	if src != credentialsource.SourceProviderKey || id != nil {
		t.Fatalf("nil session Served() = %v,%v", src, id)
	}
	s.Observe(context.Background(), Observation{Status: 200}) // must not panic
	if _, ok := s.Next(context.Background(), Observation{Status: 429}); ok {
		t.Fatal("nil session has nothing to retry with")
	}
}

func TestBegin_OnlyAnthropicAndOnlyWithOrg(t *testing.T) {
	repo := &fakeRepo{settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst}, rows: []Credential{active(1, "tok")}}
	svc := newSvc(repo, plainCipher{})
	if s := svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "openai", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape}); s != nil {
		t.Fatal("pool applies to the anthropic provider kind only")
	}
	if s := svc.Begin(context.Background(), BeginRequest{OrgID: nil, UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape}); s != nil {
		t.Fatal("no authoritative org → no pool")
	}
}

func TestBegin_ClaudeCodeOnlyScopeDetectsShape(t *testing.T) {
	repo := &fakeRepo{settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst}, rows: []Credential{active(1, "tok")}}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()

	// Claude Code shape → pool, no injection.
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s == nil || !s.Credential().IsPool() {
		t.Fatalf("Claude Code request must be pooled without injection; got %+v", s)
	}
	if s.Credential().Secret != "tok" || s.Credential().Scheme != credentialsource.SchemeBearer {
		t.Fatalf("setup-token must be decrypted and sent as bearer; got %+v", s.Credential())
	}
	// SDK-shaped Sonnet request → provider key, zero pooled calls burned.
	if s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: RequestShape{Model: "claude-sonnet-4-5", FirstSystemBlock: "You are a helpful assistant."}}); s != nil {
		t.Fatal("claude_code_only must hand a non-Claude-Code Sonnet request to the provider key")
	}
	// Haiku is served regardless of shape.
	if s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: RequestShape{Model: "claude-haiku-4-5"}}); s == nil || !s.Credential().IsPool() {
		t.Fatal("Haiku needs no identity block and must be pooled")
	}
}

func TestSession_OrderAndRetry(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b")},
	}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s.Credential().Secret != "a" {
		t.Fatalf("pool_first must start on the first pooled credential, got %q", s.Credential().Secret)
	}

	// A real 429 (retry-after present) marks the credential and moves on.
	s.Observe(ctx, Observation{Status: 429, HasRetryAfter: true, RetryAfter: 30 * time.Second})
	if until, ok := repo.rateLimited[1]; !ok || !until.Equal(svc.now().Add(30*time.Second)) {
		t.Fatalf("real 429 must set rate_limited_until from retry-after; got %v", repo.rateLimited)
	}
	next, ok := s.Next(ctx, Observation{Status: 429, HasRetryAfter: true})
	if !ok || next == nil || next.Secret != "b" {
		t.Fatalf("expected retry on credential b, got %+v ok=%v", next, ok)
	}

	// 401 marks invalid and falls through to the provider key (nil).
	s.Observe(ctx, Observation{Status: 401})
	if len(repo.invalid) != 1 || repo.invalid[0] != 2 {
		t.Fatalf("401 must mark credential 2 invalid; got %v", repo.invalid)
	}
	next, ok = s.Next(ctx, Observation{Status: 401})
	if !ok || next != nil {
		t.Fatalf("after the last pooled credential the order falls to the provider key (nil); got %+v ok=%v", next, ok)
	}
	// Order exhausted.
	if _, ok := s.Next(ctx, Observation{Status: 429, HasRetryAfter: true}); ok {
		t.Fatal("order exhausted must report no retry")
	}
	// Served() reports the provider key after the fall-through.
	s.Observe(ctx, Observation{Status: 200})
	src, id := s.Served()
	if src != credentialsource.SourceProviderKey || id != nil {
		t.Fatalf("Served() after fall-through = %v,%v", src, id)
	}
}

func TestSession_ProviderFirstOrder(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderProviderFirst},
		rows:     []Credential{active(1, "a")},
	}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s == nil || s.Credential() != nil {
		t.Fatal("provider_first must start on the provider key")
	}
	next, ok := s.Next(ctx, Observation{Status: 429, HasRetryAfter: true})
	if !ok || next == nil || next.Secret != "a" {
		t.Fatalf("a rate-limited provider key must fall to the pool; got %+v ok=%v", next, ok)
	}
}

func TestSession_ShapeRejectionIsNotARateLimitAndNotRetried(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b")},
	}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	shape := Observation{Status: 429, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"Error"},"request_id":null}`}
	if !shape.IsShapeRejection() || shape.IsCredentialRejection() {
		t.Fatal("a 429 with body message \"Error\" and no retry-after is a shape rejection, not a credential fault")
	}
	s.Observe(ctx, shape)
	if len(repo.rateLimited) != 0 || len(repo.invalid) != 0 {
		t.Fatal("shape rejection must not touch the credential")
	}
	if _, ok := s.Next(ctx, shape); ok {
		t.Fatal("shape rejection must not consume another pooled credential")
	}
}

func TestSession_SuccessRecordsUseAndAffinity(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b")},
	}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	s := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	// Simulate the repository's LRU putting b first next time; affinity must
	// still pin user 1 to credential 1 within the TTL.
	util := 0.42
	s.Observe(ctx, Observation{Status: 200, Util5h: &util})
	if len(repo.used) != 1 || repo.used[0] != 1 {
		t.Fatalf("success must record use on credential 1; got %v", repo.used)
	}
	repo.rows = []Credential{active(2, "b"), active(1, "a")}
	s2 := svc.Begin(ctx, BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s2.Credential().Secret != "a" {
		t.Fatalf("affinity must keep user 1 on credential 1; got %q", s2.Credential().Secret)
	}
	src, id := s.Served()
	if src != credentialsource.SourcePool || id == nil || *id != 1 {
		t.Fatalf("Served() = %v,%v", src, id)
	}
}

func TestSelectable_SkipsRateLimitedAndSaturated(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	earlier := now.Add(-time.Hour)
	hi := 0.95
	c := active(1, "a")
	if !c.Selectable(now, 0.9) {
		t.Fatal("fresh active credential must be selectable")
	}
	c.RateLimitedUntil = &later
	if c.Selectable(now, 0.9) {
		t.Fatal("rate-limited until the future must not be selectable")
	}
	c.RateLimitedUntil = &earlier
	if !c.Selectable(now, 0.9) {
		t.Fatal("an expired rate limit must not block selection")
	}
	c.Util5h, c.UtilResetAt = &hi, &later
	if c.Selectable(now, 0.9) {
		t.Fatal("utilization at or above the ceiling inside its window must not be selectable")
	}
	c.UtilResetAt = &earlier
	if !c.Selectable(now, 0.9) {
		t.Fatal("a stale utilization figure (window reset) must not block selection")
	}
	c.Status = StatusPaused
	if c.Selectable(now, 0.9) {
		t.Fatal("paused must not be selectable")
	}
}

func TestBegin_SkipsUndecryptableCredential(t *testing.T) {
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "bad"), active(2, "good")},
	}
	svc := newSvc(repo, plainCipher{failOn: "enc:bad"})
	s := svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic", ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape})
	if s == nil || s.Credential() == nil || s.Credential().Secret != "good" {
		t.Fatalf("an undecryptable row must be skipped, not fatal; got %+v", s)
	}
}

func TestService_AddCredentialShapeChecks(t *testing.T) {
	repo := &fakeRepo{}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	if _, err := svc.AddCredential(ctx, 7, AddCredentialInput{Token: `{"claudeAiOauth":{}}`}, 1); err == nil {
		t.Fatal("auth.json must be refused (D5)")
	}
	if _, err := svc.AddCredential(ctx, 7, AddCredentialInput{Token: "sk-ant-sid01-session"}, 1); err == nil {
		t.Fatal("session tokens must be refused (D5)")
	}
	c, err := svc.AddCredential(ctx, 7, AddCredentialInput{Token: "sk-ant-oat01-abcdefghijkl-WXYZ", Alias: "casey"}, 1)
	if err != nil {
		t.Fatalf("setup-token must be accepted: %v", err)
	}
	if c.TokenType != TokenTypeSetupToken || c.TokenHint != "WXYZ" || c.Ciphertext != "" || c.Status != StatusActive {
		t.Fatalf("unexpected credential %+v", c)
	}
	if repo.rows[0].Ciphertext != "enc:sk-ant-oat01-abcdefghijkl-WXYZ" {
		t.Fatalf("stored ciphertext = %q", repo.rows[0].Ciphertext)
	}
	k, err := svc.AddCredential(ctx, 7, AddCredentialInput{Token: "sk-ant-api03-key-1234"}, 1)
	if err != nil || k.TokenType != TokenTypeAPIKey {
		t.Fatalf("API key must be accepted as api_key: %+v %v", k, err)
	}
	// Platform off refuses registration.
	off := NewService(repo, plainCipher{}, nil, Config{})
	if _, err := off.AddCredential(ctx, 7, AddCredentialInput{Token: "sk-ant-oat01-x"}, 1); err == nil {
		t.Fatal("platform switch off must refuse registration")
	}
}

func TestService_UpdateSettingsDefaultsAndValidation(t *testing.T) {
	repo := &fakeRepo{}
	svc := newSvc(repo, plainCipher{})
	ctx := context.Background()
	st, err := svc.UpdateSettings(ctx, 7, SettingsInput{Enabled: true}, 42)
	if err != nil {
		t.Fatal(err)
	}
	if st.CredentialOrder != OrderPoolFirst || st.UpdatedBy == nil || *st.UpdatedBy != 42 {
		t.Fatalf("defaults not applied: %+v", st)
	}
	if _, err := svc.UpdateSettings(ctx, 7, SettingsInput{Enabled: true, CredentialOrder: "random"}, 42); err == nil {
		t.Fatal("unknown credential_order must be refused")
	}
	off := NewService(repo, plainCipher{}, nil, Config{})
	if _, err := off.UpdateSettings(ctx, 7, SettingsInput{Enabled: true}, 42); err == nil {
		t.Fatal("enabling an org while the platform switch is off must be refused")
	}
	if _, err := off.UpdateSettings(ctx, 7, SettingsInput{Enabled: false}, 42); err != nil {
		t.Fatal("disabling must always be allowed")
	}
}

func TestObservationFromResponse(t *testing.T) {
	obs := ObservationFromResponse(429, map[string][]string{
		"Retry-After": {"17"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.25"},
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.03"},
		"Anthropic-Ratelimit-Unified-Reset":          {"1788322200"},
	}, `{"type":"error"}`)
	if !obs.HasRetryAfter || obs.RetryAfter != 17*time.Second {
		t.Fatalf("retry-after not parsed: %+v", obs)
	}
	if obs.Util5h == nil || *obs.Util5h != 0.25 || obs.Util7d == nil || *obs.Util7d != 0.03 {
		t.Fatalf("utilization not parsed: %+v", obs)
	}
	if obs.UtilResetAt == nil || obs.UtilResetAt.Unix() != 1788322200 {
		t.Fatalf("reset not parsed: %+v", obs)
	}
	if !obs.IsCredentialRejection() || obs.IsShapeRejection() {
		t.Fatal("a 429 with retry-after is a real rate limit")
	}
}
