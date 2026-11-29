package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// newGinCtx builds a request context that looks like the real one when Forward
// runs: an authorized principal plus the captured raw body.
func newGinCtx(body string, principal contract.PrincipalType) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	middlewares.CaptureRawBody(c)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: 42, Type: principal},
	})
	return c
}

// fakeResolver resolves every model to one provider model, recording which
// resolution path was taken.
type fakeResolver struct {
	pm       *domainmodel.ProviderModel
	provider *domainmodel.Provider
	err      error
	active   int
	inactive int
}

func (f *fakeResolver) SelectProviderModelForModelPublicID(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	f.active++
	return f.pm, f.provider, f.err
}

func (f *fakeResolver) SelectProviderModelForModelPublicIDIncludingInactive(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	f.inactive++
	return f.pm, f.provider, f.err
}

// recordingForwarder captures what would have gone upstream and answers 200.
type recordingForwarder struct {
	got inference.PassthroughRequest
}

func (r *recordingForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	r.got = req
	w.WriteHeader(http.StatusOK)
	return http.StatusOK, &inference.PassthroughUsage{}, nil
}

func plainProvider() (*domainmodel.ProviderModel, *domainmodel.Provider) {
	return &domainmodel.ProviderModel{ID: 3, ModelPublicID: "acme/model", ProviderOriginalModelID: "model-2024"},
		&domainmodel.Provider{ID: 1, PublicID: "prov_1", DisplayName: "Acme", Active: true, BaseURL: "http://acme.test/v1"}
}

func TestForward_SubstitutesOnlyTheModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	body := `{"model":"acme/model", "messages":[{"role":"user","content":"hi"}], "x_vendor":{"a":1}}`
	c := newGinCtx(body, contract.PrincipalUser)
	if err := h.Forward(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"model":"model-2024", "messages":[{"role":"user","content":"hi"}], "x_vendor":{"a":1}}`
	if string(fwd.got.Body) != want {
		t.Fatalf("body must reach the provider byte-identical except for model:\n got %s\nwant %s", fwd.got.Body, want)
	}
	if fwd.got.Path != "/chat/completions" || fwd.got.Provider != prov {
		t.Fatalf("forwarded to the wrong place: %+v", fwd.got)
	}
}

func TestForward_IdenticalIdsLeaveTheBodyUntouched(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	pm.ProviderOriginalModelID = "acme/model"
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	body := "{ \"model\" : \"acme/model\" ,\n\"n\":1 }"
	if err := h.Forward(context.Background(), newGinCtx(body, contract.PrincipalUser), 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(fwd.got.Body) != body {
		t.Fatalf("no substitution needed, so no byte may change: got %s", fwd.got.Body)
	}
}

func TestForward_StreamingGainsUsageReporting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	if err := h.Forward(context.Background(), newGinCtx(`{"model":"acme/model","stream":true}`, contract.PrincipalUser), 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(fwd.got.Body) != `{"model":"model-2024","stream":true,"stream_options":{"include_usage":true}}` {
		t.Fatalf("a stream must ask the provider for usage: %s", fwd.got.Body)
	}
}

func TestForward_ModelIsRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	res := &fakeResolver{pm: pm, provider: prov}
	h := &ChatHandler{forwarder: &recordingForwarder{}, resolver: res}

	for _, body := range []string{`{"messages":[]}`, `{"model":"  "}`, `{"model":5}`} {
		err := h.Forward(context.Background(), newGinCtx(body, contract.PrincipalUser), 7)
		if err == nil || !platformerrors.IsValidationError(err) {
			t.Errorf("%s: want a validation error, got %v", body, err)
		}
	}
	if res.active+res.inactive != 0 {
		t.Fatal("no model means no resolution and no forward")
	}
}

func TestForward_UnknownModelIsNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ChatHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{}}
	err := h.Forward(context.Background(), newGinCtx(`{"model":"nope"}`, contract.PrincipalUser), 7)
	if err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("want not-found, got %v", err)
	}
}

// An inactive model is off for every principal. API keys used to reach inactive
// rows through the including-inactive lookup (plan §5.6); that is gone.
func TestForward_InactiveModelsAreOffForAPIKeysToo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	res := &fakeResolver{pm: pm, provider: prov}
	h := &ChatHandler{forwarder: &recordingForwarder{}, resolver: res}

	_ = h.Forward(context.Background(), newGinCtx(`{"model":"acme/model"}`, contract.PrincipalAPIKey), 7)
	_ = h.Forward(context.Background(), newGinCtx(`{"model":"acme/model"}`, contract.PrincipalUser), 7)
	if res.inactive != 0 || res.active != 2 {
		t.Fatalf("every principal must resolve active models only: inactive=%d active=%d", res.inactive, res.active)
	}
}

func TestForward_MalformedBodyIsRejectedBeforeTheProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	// parseBodyShape reads the model out of a truncated object, but the
	// substitution refuses to rewrite bytes it cannot fully parse.
	err := h.Forward(context.Background(), newGinCtx(`{"model":"acme/model","messages":[`, contract.PrincipalUser), 7)
	if err == nil || !platformerrors.IsValidationError(err) {
		t.Fatalf("want a validation error for a body that cannot be rewritten, got %v", err)
	}
	if fwd.got.Provider != nil {
		t.Fatal("nothing may be forwarded when the body could not be rewritten")
	}
}

func TestForward_ProviderFailureSurfacesAsForwardError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	prov.BaseURL = "" // no endpoints: the real forwarder fails before any status line
	h := &ChatHandler{forwarder: inference.NewInferenceProvider(nil), resolver: &fakeResolver{pm: pm, provider: prov}}

	err := h.Forward(context.Background(), newGinCtx(`{"model":"acme/model"}`, contract.PrincipalUser), 7)
	var fe *passthrough.ForwardError
	if err == nil || !errors.As(err, &fe) {
		t.Fatalf("a forward that never reached the provider must come back as a ForwardError, got %v", err)
	}
}

func TestForward_PaddedModelIsStillSubstituted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	pm.ProviderOriginalModelID = "acme/model" // same as the public id
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	if err := h.Forward(context.Background(), newGinCtx(`{"model":" acme/model ","n":1}`, contract.PrincipalUser), 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(fwd.got.Body) != `{"model":"acme/model","n":1}` {
		t.Fatalf("a padded model must reach the provider as the provider's id, got %s", fwd.got.Body)
	}
}

func TestForward_MalformedBodyIsRejectedEvenWhenIdsMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	pm.ProviderOriginalModelID = "acme/model"
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	err := h.Forward(context.Background(), newGinCtx(`{"model":"acme/model","messages":[`, contract.PrincipalUser), 7)
	if err == nil || !platformerrors.IsValidationError(err) {
		t.Fatalf("want a validation error, got %v", err)
	}
	if fwd.got.Provider != nil {
		t.Fatal("invalid JSON must not be forwarded, whatever the model")
	}
}

func TestForward_StreamOptionsMembersSurvive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov}}

	body := `{"model":"acme/model","stream":true,"stream_options":{"include_usage":false,"vendor_flag":"x"},"tail":1}`
	if err := h.Forward(context.Background(), newGinCtx(body, contract.PrincipalUser), 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := string(fwd.got.Body)
	for _, want := range []string{`"model":"model-2024"`, `"include_usage":true`, `"vendor_flag":"x"`, `"tail":1}`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %s in %s", want, got)
		}
	}
}

// Route-level: the status and envelope a caller sees for each failure the route
// owns, and that a relayed success is not touched.
func TestPostCompletion_StatusesAndFidelity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()

	run := func(h *ChatHandler, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}})
		contract.SetAppUser(c, &contract.AppUser{ID: 7})
		(&ChatCompletionRoute{chatHandler: h}).PostCompletion(c)
		return rec
	}

	if rec := run(&ChatHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{pm: pm, provider: prov}}, `{"messages":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing model: want 400, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := run(&ChatHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{}}, `{"model":"nope"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model: want 404, got %d %s", rec.Code, rec.Body.String())
	}
	noEndpoints := *prov
	noEndpoints.BaseURL = ""
	if rec := run(&ChatHandler{forwarder: inference.NewInferenceProvider(nil), resolver: &fakeResolver{pm: pm, provider: &noEndpoints}}, `{"model":"acme/model"}`); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "http") {
		t.Fatalf("unreachable provider: want a generic 502, got %d %s", rec.Code, rec.Body.String())
	}
	// A relayed success: the recording forwarder wrote 200 and nothing else; the
	// route must not append anything.
	rec := run(&ChatHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{pm: pm, provider: prov}}, `{"model":"acme/model"}`)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("a relayed response must not be decorated: %d %q", rec.Code, rec.Body.String())
	}
}

// TestForward_MalformedBodyIs400EvenWhenTheModelIsUnknown: the body is checked
// before anything in it is trusted, so a truncated request naming a model that
// does not exist is still the caller's malformed request, not a missing model.
func TestForward_MalformedBodyIs400EvenWhenTheModelIsUnknown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nope","messages":[`))
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}})
	contract.SetAppUser(c, &contract.AppUser{ID: 7})
	(&ChatCompletionRoute{chatHandler: h}).PostCompletion(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d %s", rec.Code, rec.Body.String())
	}
	if fwd.got.Provider != nil {
		t.Fatal("nothing may be forwarded")
	}
}

// aliasResolver knows one model under its id and its alias, the way
// ProviderHandler resolves after that schema change: the exact id, then the alias on a
// miss. Anything else is unknown, so a test that sends the wrong spelling
// fails instead of passing on a resolver that ignores its input.
type aliasResolver struct {
	pm       *domainmodel.ProviderModel
	provider *domainmodel.Provider
	alias    string
}

func (f *aliasResolver) SelectProviderModelForModelPublicID(_ context.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if model == f.pm.ModelPublicID || model == f.alias {
		return f.pm, f.provider, nil
	}
	return nil, nil, nil
}

func (f *aliasResolver) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.SelectProviderModelForModelPublicID(ctx, model)
}

// A request that names an alias is forwarded like one naming the id: the
// provider receives its own id, never the alias, and the credit gate and the
// limits admit it under the catalog id. That is the key the usage row, the
// reservation and the archive are written under too (the same `model`), so
// a per-model limit or price set on the id covers alias traffic.
func TestForward_AliasRequestIsForwardedAndAdmittedUnderTheCatalogID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	for _, requested := range []string{"acme/model[1m]", "acme/model"} {
		fwd := &recordingForwarder{}
		var admitted passthrough.Admission
		h := &ChatHandler{
			forwarder: fwd,
			resolver:  &aliasResolver{pm: pm, provider: prov, alias: "acme/model[1m]"},
			forward: func(ctx context.Context, c *gin.Context, f passthrough.Forwarder, p *domainmodel.Provider, path string, rec passthrough.UsageRecorder, adm passthrough.Admission) (bool, error) {
				admitted = adm
				return passthrough.Forward(ctx, c, f, p, path, rec, adm)
			},
		}
		body := `{"model":"` + requested + `","messages":[]}`
		if err := h.Forward(context.Background(), newGinCtx(body, contract.PrincipalUser), 7); err != nil {
			t.Fatalf("%s: unexpected error: %v", requested, err)
		}
		if string(fwd.got.Body) != `{"model":"model-2024","messages":[]}` {
			t.Fatalf("%s: the provider must receive its own id: %s", requested, fwd.got.Body)
		}
		if admitted.ModelKey != "acme/model" {
			t.Fatalf("%s: admitted under %q, want the catalog id", requested, admitted.ModelKey)
		}
	}

	// The resolver is not a pass-through: an unknown spelling is a 404.
	h := &ChatHandler{forwarder: &recordingForwarder{}, resolver: &aliasResolver{pm: pm, provider: prov, alias: "acme/model[1m]"}}
	err := h.Forward(context.Background(), newGinCtx(`{"model":"acme/other","messages":[]}`, contract.PrincipalUser), 7)
	if !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("unknown model: want not found, got %v", err)
	}
}
