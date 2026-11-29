package messages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/creditgate"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
	messagesrequests "tokamak/core/internal/requests/messages"
)

func newCtx(body string) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	middlewares.CaptureRawBody(c)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser},
	})
	return c, rec
}

type fakeResolver struct {
	byModel map[string]*domainmodel.ProviderModel
	asked   []string
	err     error // returned for every lookup when set
}

func (f *fakeResolver) resolve(model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	f.asked = append(f.asked, model)
	if f.err != nil {
		return nil, nil, f.err
	}
	pm := f.byModel[model]
	if pm == nil {
		return nil, nil, nil
	}
	return pm, &domainmodel.Provider{ID: 1, PublicID: "prov_a", DisplayName: "Anthropic", Kind: domainmodel.ProviderAnthropic, Active: true, BaseURL: "https://api.anthropic.com/v1"}, nil
}
func (f *fakeResolver) SelectProviderModelForModelPublicID(_ context.Context, m string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.resolve(m)
}
func (f *fakeResolver) SelectProviderModelForModelPublicIDIncludingInactive(_ context.Context, m string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.resolve(m)
}

type recordingForwarder struct{ got inference.PassthroughRequest }

func (r *recordingForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	r.got = req
	w.WriteHeader(http.StatusOK)
	return http.StatusOK, &inference.PassthroughUsage{}, nil
}

func TestCreateMessage_ForwardsBytesWithOnlyTheModelSubstituted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &MessagesHandler{forwarder: fwd, resolver: &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
		"anthropic/claude-x": {ID: 3, ModelPublicID: "anthropic/claude-x", ProviderOriginalModelID: "claude-x-20250901"},
	}}}
	body := `{"model":"anthropic/claude-x","max_tokens":5,"system":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"system","content":"inline system stays"}],"thinking":{"type":"enabled","budget_tokens":1}}`
	c, _ := newCtx(body)
	if err := h.CreateMessage(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := strings.Replace(body, `"anthropic/claude-x"`, `"claude-x-20250901"`, 1)
	if string(fwd.got.Body) != want {
		t.Fatalf("nothing but the model may change:\n got %s\nwant %s", fwd.got.Body, want)
	}
	if fwd.got.Path != "/messages" {
		t.Fatalf("path %q", fwd.got.Path)
	}
}

func TestCreateMessage_BareClaudeIdIsResolvedUnderTheCatalogPrefix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	res := &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
		"anthropic/claude-x": {ID: 3, ModelPublicID: "anthropic/claude-x", ProviderOriginalModelID: "claude-x"},
	}}
	h := &MessagesHandler{forwarder: fwd, resolver: res}
	c, _ := newCtx(`{"model":"claude-x","max_tokens":5,"messages":[]}`)
	if err := h.CreateMessage(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.asked) != 2 || res.asked[1] != "anthropic/claude-x" {
		t.Fatalf("expected the prefixed retry, asked %v", res.asked)
	}
	// The body already carried the provider's id, so it goes out untouched.
	if string(fwd.got.Body) != `{"model":"claude-x","max_tokens":5,"messages":[]}` {
		t.Fatalf("body changed: %s", fwd.got.Body)
	}
}

func TestCreateMessage_ModelRequiredAndUnknownModelIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &MessagesHandler{forwarder: fwd, resolver: &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}}

	c, rec := newCtx(`{"max_tokens":5}`)
	if err := h.CreateMessage(context.Background(), c, 7); err == nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for a missing model, got %d / %v", rec.Code, err)
	}
	c, rec = newCtx(`{"model":"nope"}`)
	if err := h.CreateMessage(context.Background(), c, 7); err == nil || rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for an unknown model, got %d / %v", rec.Code, err)
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Type != "error" || envelope.Error.Type != "not_found_error" {
		t.Fatalf("errors keep the Anthropic envelope: %s", rec.Body.String())
	}
	if fwd.got.Provider != nil {
		t.Fatal("nothing may be forwarded on a routing failure")
	}
}

func TestCountTokens_ForwardsToTheProvidersCounter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &MessagesHandler{forwarder: fwd, resolver: &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
		"anthropic/claude-x": {ID: 3, ModelPublicID: "anthropic/claude-x", ProviderOriginalModelID: "claude-x"},
	}}}
	c, _ := newCtx(`{"model":"anthropic/claude-x","messages":[{"role":"user","content":"count me"}]}`)
	if err := h.CountTokens(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fwd.got.Path != "/messages/count_tokens" {
		t.Fatalf("count_tokens must reach the provider's own counter, got %q", fwd.got.Path)
	}
	if string(fwd.got.Body) != `{"model":"claude-x","messages":[{"role":"user","content":"count me"}]}` {
		t.Fatalf("body: %s", fwd.got.Body)
	}
}

func TestPoolShapeOf_ReadsTheFirstSystemBlock(t *testing.T) {
	var req messagesrequests.AnthropicMessagesRequest
	if err := json.Unmarshal([]byte(`{"model":"m","system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"more"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	shape := poolShapeOf(req)
	if !shape.HasIdentityBlock() || shape.Model != "m" {
		t.Fatalf("got %+v", shape)
	}
	if err := json.Unmarshal([]byte(`{"model":"m","system":"plain"}`), &req); err != nil {
		t.Fatal(err)
	}
	if poolShapeOf(req).FirstSystemBlock != "plain" {
		t.Fatalf("string system prompts count as the first block")
	}
}

// TestAnthropicErrorType pins the dialect's names for the statuses core itself
// produces, so clients switching on error.type see what Anthropic would send.
func TestAnthropicErrorType(t *testing.T) {
	for status, want := range map[int]string{
		400: "invalid_request_error", 401: "authentication_error", 403: "permission_error",
		404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 502: "api_error",
	} {
		if got := anthropicErrorType(status); got != want {
			t.Errorf("%d: got %s want %s", status, got, want)
		}
	}
}

// ---- Claude Pool wiring at the handler level ------------------------------

// poolRepo is the smallest claudepool.Repository that lets Service.Begin hand
// out two active credentials, and records every mark so a double observation
// would show up as a duplicate.
type poolRepo struct {
	settings *claudepool.OrgSettings
	rows     []claudepool.Credential
	invalid  []int64
	used     []int64
}

func (f *poolRepo) GetOrgSettings(context.Context, uint) (*claudepool.OrgSettings, error) {
	return f.settings, nil
}
func (f *poolRepo) UpsertOrgSettings(_ context.Context, s *claudepool.OrgSettings) error {
	f.settings = s
	return nil
}
func (f *poolRepo) ListCredentials(context.Context, uint) ([]claudepool.Credential, error) {
	return f.rows, nil
}
func (f *poolRepo) ListSelectable(context.Context, uint, uint) ([]claudepool.Credential, error) {
	return f.rows, nil
}
func (f *poolRepo) GetCredential(_ context.Context, _ uint, id int64) (*claudepool.Credential, error) {
	for i := range f.rows {
		if f.rows[i].ID == id {
			c := f.rows[i]
			return &c, nil
		}
	}
	return nil, nil
}
func (f *poolRepo) CreateCredential(context.Context, *claudepool.Credential) error { return nil }
func (f *poolRepo) SetStatus(_ context.Context, _ uint, id int64, status string) error {
	for i := range f.rows {
		if f.rows[i].ID == id {
			f.rows[i].Status = status
		}
	}
	return nil
}
func (f *poolRepo) MarkRateLimited(context.Context, int64, time.Time) error { return nil }
func (f *poolRepo) MarkInvalid(_ context.Context, id int64) error {
	f.invalid = append(f.invalid, id)
	return nil
}
func (f *poolRepo) RecordUse(_ context.Context, id int64, _ claudepool.Observation, _ time.Time) error {
	f.used = append(f.used, id)
	return nil
}
func (f *poolRepo) ListForRekey(context.Context, string, []string, int) ([]claudepool.Credential, error) {
	return nil, nil
}
func (f *poolRepo) UpdateCiphertext(context.Context, int64, string, string) error { return nil }
func (f *poolRepo) PooledUsageSince(context.Context, uint, time.Time) (claudepool.UsageSummary, map[int64]claudepool.UsageSummary, error) {
	return claudepool.UsageSummary{CostUSD: "0"}, nil, nil
}

type plainCipher struct{}

func (plainCipher) CurrentKeyID() string        { return "v1" }
func (plainCipher) DecryptableKeyIDs() []string { return []string{"v1"} }
func (plainCipher) Encrypt(p, _ string) (string, string, error) {
	return "enc:" + p, "v1", nil
}
func (plainCipher) Decrypt(_, ct, _ string) (string, error) { return ct[len("enc:"):], nil }

// rejectingForwarder plays the upstream: every pooled credential is rejected
// 401 (so the handler's RetryCredential hook is exercised), the provider key
// is accepted. It records the credential of every attempt.
type rejectingForwarder struct {
	attempts []*credentialsource.Credential
	// rejectAll also rejects the provider key, so the pool runs out of options
	// and the rejection is relayed.
	rejectAll bool
}

func (r *rejectingForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	cred := req.Credential
	for {
		r.attempts = append(r.attempts, cred)
		if cred == nil && !r.rejectAll { // provider key
			w.WriteHeader(http.StatusOK)
			return http.StatusOK, &inference.PassthroughUsage{}, nil
		}
		next, ok := req.RetryCredential(http.StatusUnauthorized, http.Header{}, `{"type":"error","error":{"type":"authentication_error"}}`)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return http.StatusUnauthorized, &inference.PassthroughUsage{Credential: cred}, nil
		}
		cred = next
	}
}

func poolBody() string {
	return `{"model":"claude-sonnet-4-5","max_tokens":8,"system":[{"type":"text","text":` + strconv.Quote(claudepool.ClaudeCodeIdentity) + `}],"messages":[{"role":"user","content":"hi"}]}`
}

// TestCreateMessage_RotatesThroughThePoolThenTheProviderKey wires a real
// claudepool.Service (fake repository) into the handler and drives one full
// rotation: pooled credential a → rejected → b → rejected → provider key →
// served. Each rejection is observed exactly once, and the credential-source
// header names what finally served the request.
func TestCreateMessage_RotatesThroughThePoolThenTheProviderKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &poolRepo{
		settings: &claudepool.OrgSettings{OrganizationID: 42, Enabled: true, CredentialOrder: claudepool.OrderPoolFirst},
		rows: []claudepool.Credential{
			{ID: 1, OrganizationID: 42, TokenType: claudepool.TokenTypeSetupToken, Ciphertext: "enc:tok-a", KeyID: "v1", Status: claudepool.StatusActive},
			{ID: 2, OrganizationID: 42, TokenType: claudepool.TokenTypeSetupToken, Ciphertext: "enc:tok-b", KeyID: "v1", Status: claudepool.StatusActive},
		},
	}
	pool := claudepool.NewService(repo, plainCipher{}, nil, claudepool.Config{PlatformEnabled: true, AffinityTTL: time.Minute, MaxRetries: 5})
	fwd := &rejectingForwarder{}
	h := &MessagesHandler{
		forwarder:  fwd,
		resolver:   &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{"anthropic/claude-sonnet-4-5": {ID: 1, ModelPublicID: "anthropic/claude-sonnet-4-5", ProviderOriginalModelID: "claude-sonnet-4-5"}}},
		claudePool: pool,
	}
	c, rec := newCtx(poolBody())
	if err := h.CreateMessage(context.Background(), c, 7); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if c.Writer.Status() != http.StatusOK {
		t.Fatalf("status %d body %s", c.Writer.Status(), rec.Body.String())
	}
	if len(fwd.attempts) != 3 || fwd.attempts[0] == nil || fwd.attempts[0].Secret != "tok-a" || fwd.attempts[1] == nil || fwd.attempts[1].Secret != "tok-b" || fwd.attempts[2] != nil {
		var secrets []string
		for _, a := range fwd.attempts {
			if a == nil {
				secrets = append(secrets, "<provider key>")
			} else {
				secrets = append(secrets, a.Secret)
			}
		}
		t.Fatalf("expected a → b → provider key, got %v", secrets)
	}
	if got := rec.Header().Get(credentialSourceHeader); got != string(credentialsource.SourceProviderKey) {
		t.Fatalf("credential-source header must name what served the request: %q", got)
	}
	// Two rejections, two marks — never a duplicate for the same answer.
	if len(repo.invalid) != 2 || repo.invalid[0] != 1 || repo.invalid[1] != 2 {
		t.Fatalf("each rejected credential must be marked invalid exactly once, got %v", repo.invalid)
	}
}

// TestCreateMessage_PoolDeclineIsObservedOnce: when the pool has nothing left
// and the rejection is relayed, OnOutcome must not observe the answer that
// RetryCredential already observed.
func TestCreateMessage_PoolDeclineIsObservedOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &poolRepo{
		settings: &claudepool.OrgSettings{OrganizationID: 42, Enabled: true, CredentialOrder: claudepool.OrderPoolFirst},
		rows: []claudepool.Credential{
			{ID: 1, OrganizationID: 42, TokenType: claudepool.TokenTypeSetupToken, Ciphertext: "enc:tok-a", KeyID: "v1", Status: claudepool.StatusActive},
		},
	}
	pool := claudepool.NewService(repo, plainCipher{}, nil, claudepool.Config{PlatformEnabled: true, AffinityTTL: time.Minute, MaxRetries: 5})
	fwd := &rejectingForwarder{rejectAll: true}
	h := &MessagesHandler{
		forwarder:  fwd,
		resolver:   &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{"anthropic/claude-sonnet-4-5": {ID: 1, ModelPublicID: "anthropic/claude-sonnet-4-5", ProviderOriginalModelID: "claude-sonnet-4-5"}}},
		claudePool: pool,
	}
	c, _ := newCtx(poolBody())
	_ = h.CreateMessage(context.Background(), c, 7)
	// a → rejected → provider key → rejected → nothing left → relayed.
	// gin defers the status line until the first write; ask the writer.
	if c.Writer.Status() != http.StatusUnauthorized || len(fwd.attempts) != 2 {
		t.Fatalf("the rejection must be relayed once the pool is out of options: %d %d", c.Writer.Status(), len(fwd.attempts))
	}
	if len(repo.invalid) != 1 || repo.invalid[0] != 1 {
		t.Fatalf("one pooled rejection, one mark, and no second observation of the relayed answer; got %v", repo.invalid)
	}
}

// Only an unknown model is a 404. A resolver failure (the alias table
// unreachable, say) is a 5xx with a log line, so an outage is not reported
// as callers asking for models that do not exist.
func TestCreateMessage_ResolverFailureIs5xxAndNotFoundStays404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &MessagesHandler{forwarder: fwd, resolver: &fakeResolver{err: errors.New("alias table unavailable")}}
	c, rec := newCtx(`{"model":"acme/model[1m]","max_tokens":5}`)
	if err := h.CreateMessage(context.Background(), c, 7); err == nil || rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 for a resolver failure, got %d / %v", rec.Code, err)
	}

	notFound := platformerrors.NewError(context.Background(), platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "model not found", nil, "test")
	h = &MessagesHandler{forwarder: fwd, resolver: &fakeResolver{err: notFound}}
	c, rec = newCtx(`{"model":"acme/model","max_tokens":5}`)
	if err := h.CreateMessage(context.Background(), c, 7); err == nil || rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for a not-found error, got %d / %v", rec.Code, err)
	}
}

// A usage-limit breach is the route's to render as its 429. Writing the
// dialect's 400 first left the client a 400 whose body was two envelopes.
func TestForwardResult_UsageLimitBreachIsLeftToTheRoute(t *testing.T) {
	c, rec := newCtx(`{}`)
	breach := &usagelimits.LimitExceededError{Result: &usagelimits.CheckResult{RetryAfterSeconds: 60}}
	h := &MessagesHandler{}
	err := h.forwardResult(c, true, breach, "anthropic/claude-sonnet-5")
	if !errors.Is(err, breach) {
		t.Fatalf("forwardResult = %v, want the breach returned", err)
	}
	if rec.Body.Len() != 0 || c.Writer.Written() {
		t.Fatalf("forwardResult wrote %d %q, want nothing", rec.Code, rec.Body.String())
	}
	if !creditgate.WriteAdmissionRefusal(c, err) || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("route rendered %d, want 429", rec.Code)
	}
}
