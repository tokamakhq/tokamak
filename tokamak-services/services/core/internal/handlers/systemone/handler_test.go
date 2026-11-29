package systemone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

func newCtx(body string, principal contract.PrincipalType) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/systemone", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	middlewares.CaptureRawBody(c)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: 42, Type: principal},
	})
	return c, rec
}

type fakeResolver struct {
	byModel  map[string]*domainmodel.ProviderModel
	provider *domainmodel.Provider
	asked    []string
	inactive []bool
	err      error // returned for every lookup when set
}

func jevProvider() *domainmodel.Provider {
	return &domainmodel.Provider{ID: 1, PublicID: "prov_jev", DisplayName: "TypeSafe", Kind: domainmodel.ProviderJev, Active: true, BaseURL: domainmodel.JevDefaultBaseURL}
}

func (f *fakeResolver) resolve(model string, inactive bool) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	f.asked = append(f.asked, model)
	f.inactive = append(f.inactive, inactive)
	if f.err != nil {
		return nil, nil, f.err
	}
	pm := f.byModel[model]
	if pm == nil {
		return nil, nil, nil
	}
	return pm, f.provider, nil
}
func (f *fakeResolver) SelectProviderModelForModelPublicID(_ context.Context, m string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.resolve(m, false)
}
func (f *fakeResolver) SelectProviderModelForModelPublicIDIncludingInactive(_ context.Context, m string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.resolve(m, true)
}

type recordingForwarder struct {
	got    inference.PassthroughRequest
	called bool
}

func (r *recordingForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	r.got = req
	r.called = true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"is_urgent":{"type":"noul","noul":0.95}},"usage":{"input_tokens":296,"output_tokens":20}}`))
	return http.StatusOK, &inference.PassthroughUsage{Found: true, PromptTokens: 296, CompletionTokens: 20}, nil
}

func errorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var envelope struct {
		Detail struct {
			ErrorType string `json:"error_type"`
			Message   string `json:"message"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("error body is not the TypeSafe envelope: %s", rec.Body.String())
	}
	return envelope.Detail.ErrorType, envelope.Detail.Message
}

const request = `{"state":"Help! My payouts have been failing for 3 days.","model":"jev/jev-latest","questions":{"is_urgent":{"type":"noul","instructions":"Does this convey urgency?"}}}`

func TestEvaluate_ForwardsBytesToSystemOneWithOnlyTheModelSubstituted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &Handler{forwarder: fwd, resolver: &fakeResolver{provider: jevProvider(), byModel: map[string]*domainmodel.ProviderModel{
		"jev/jev-latest": {ID: 3, ModelPublicID: "jev/jev-latest", ProviderOriginalModelID: "jev-latest"},
	}}}
	c, rec := newCtx(request, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := strings.Replace(request, `"jev/jev-latest"`, `"jev-latest"`, 1)
	if string(fwd.got.Body) != want {
		t.Fatalf("nothing but the model may change:\n got %s\nwant %s", fwd.got.Body, want)
	}
	if fwd.got.Path != "/systemone" {
		t.Fatalf("path %q, want /systemone", fwd.got.Path)
	}
	if fwd.got.Method != http.MethodPost {
		t.Fatalf("method %q", fwd.got.Method)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"noul":0.95`) {
		t.Fatalf("provider answer must reach the client unchanged: %d %s", rec.Code, rec.Body.String())
	}
}

func TestEvaluate_BareJevIdIsResolvedUnderTheCatalogPrefix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	res := &fakeResolver{provider: jevProvider(), byModel: map[string]*domainmodel.ProviderModel{
		"jev/jev-latest": {ID: 3, ModelPublicID: "jev/jev-latest", ProviderOriginalModelID: "jev-latest"},
	}}
	h := &Handler{forwarder: fwd, resolver: res}
	c, _ := newCtx(`{"state":"x","model":"jev-latest","questions":{}}`, contract.PrincipalAPIKey)
	if err := h.Evaluate(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.asked) != 2 || res.asked[1] != "jev/jev-latest" {
		t.Fatalf("expected the prefixed retry, asked %v", res.asked)
	}
	// An inactive model is off for API-key callers too.
	if res.inactive[0] || res.inactive[1] {
		t.Fatalf("api-key caller must resolve active models only: %v", res.inactive)
	}
	// The body already carried the provider's id, so it goes out untouched.
	if string(fwd.got.Body) != `{"state":"x","model":"jev-latest","questions":{}}` {
		t.Fatalf("body changed: %s", fwd.got.Body)
	}
}

func TestEvaluate_RefusesAModelServedByANonJevProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	openai := jevProvider()
	openai.Kind = domainmodel.ProviderOpenAI
	h := &Handler{forwarder: fwd, resolver: &fakeResolver{provider: openai, byModel: map[string]*domainmodel.ProviderModel{
		"openai/gpt-x": {ID: 3, ModelPublicID: "openai/gpt-x", ProviderOriginalModelID: "gpt-x"},
	}}}
	c, rec := newCtx(`{"state":"x","model":"openai/gpt-x","questions":{}}`, contract.PrincipalUser)
	err := h.Evaluate(context.Background(), c, 7)
	if err == nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d / %v", rec.Code, err)
	}
	if fwd.called {
		t.Fatal("nothing may be forwarded to a provider that does not speak the dialect")
	}
	typ, msg := errorEnvelope(t, rec)
	if typ != "invalid_request_error" || !strings.Contains(msg, "openai provider") {
		t.Fatalf("envelope %q %q", typ, msg)
	}
}

func TestEvaluate_ModelRequiredUnknownModelAndBadBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &Handler{forwarder: fwd, resolver: &fakeResolver{provider: jevProvider(), byModel: map[string]*domainmodel.ProviderModel{}}}

	c, rec := newCtx(``, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for an empty body, got %d / %v", rec.Code, err)
	}
	c, rec = newCtx(`[1,2]`, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for a non-object body, got %d / %v", rec.Code, err)
	}
	c, rec = newCtx(`{"state":"x","questions":{}}`, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for a missing model, got %d / %v", rec.Code, err)
	}
	typ, msg := errorEnvelope(t, rec)
	if typ != "invalid_request_error" || msg != "model is required" {
		t.Fatalf("envelope %q %q", typ, msg)
	}
	c, rec = newCtx(`{"state":"x","model":"nope","questions":{}}`, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for an unknown model, got %d / %v", rec.Code, err)
	}
	typ, _ = errorEnvelope(t, rec)
	if typ != "not_found_error" {
		t.Fatalf("envelope type %q", typ)
	}
	if fwd.called {
		t.Fatal("no refused request may reach the provider")
	}
}

func TestNormalizeJevModelID(t *testing.T) {
	cases := map[string]string{
		"jev-latest":     "jev/jev-latest",
		"JEV-preview":    "jev/JEV-preview",
		"jev/jev-latest": "jev/jev-latest",
		"gpt-4o":         "gpt-4o",
		"":               "",
		"  jev-1.13.0 ":  "jev/jev-1.13.0",
	}
	for in, want := range cases {
		if got := normalizeJevModelID(in); got != want {
			t.Errorf("normalizeJevModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

// Only an unknown model is a 404; a resolver failure is a 5xx.
func TestEvaluate_ResolverFailureIs5xxAndNotFoundStays404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &Handler{forwarder: fwd, resolver: &fakeResolver{provider: jevProvider(), err: errors.New("alias table unavailable")}}
	c, rec := newCtx(`{"state":"x","model":"jev/jev-latest","questions":{}}`, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 for a resolver failure, got %d / %v", rec.Code, err)
	}

	notFound := platformerrors.NewError(context.Background(), platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "model not found", nil, "test")
	h = &Handler{forwarder: fwd, resolver: &fakeResolver{provider: jevProvider(), err: notFound}}
	c, rec = newCtx(`{"state":"x","model":"jev/jev-latest","questions":{}}`, contract.PrincipalUser)
	if err := h.Evaluate(context.Background(), c, 7); err == nil || rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for a not-found error, got %d / %v", rec.Code, err)
	}
	if fwd.called {
		t.Fatal("nothing may be forwarded")
	}
}
