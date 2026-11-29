package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/responseroute"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

func newCtx(method, target, body string) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
		c.Request = httptest.NewRequest(method, target, rd)
	} else {
		c.Request = httptest.NewRequest(method, target, http.NoBody)
	}
	c.Request.Header.Set("Content-Type", "application/json")
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser},
	})
	contract.SetAppUser(c, &contract.AppUser{ID: 7})
	return c, rec
}

type fakeResolver struct{ pm *domainmodel.ProviderModel }

var openAI = &domainmodel.Provider{ID: 11, PublicID: "prov_oa", DisplayName: "OpenAI", Active: true, BaseURL: "https://api.openai.com/v1"}

func (f *fakeResolver) SelectProviderModelForModelPublicID(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if f.pm == nil {
		return nil, nil, nil
	}
	return f.pm, openAI, nil
}
func (f *fakeResolver) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, m string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.SelectProviderModelForModelPublicID(ctx, m)
}

type fakeProviders struct{}

func (fakeProviders) GetByID(_ context.Context, id uint) (*domainmodel.Provider, error) {
	if id == openAI.ID {
		return openAI, nil
	}
	return nil, nil
}

// memRoutes mirrors the Postgres repository's (response_id, user_id) key.
type memRoutes struct {
	rows map[string]responseroute.Route
}

func routeKey(id string, userID uint) string { return fmt.Sprintf("%s/%d", id, userID) }

func (m *memRoutes) Save(_ context.Context, r responseroute.Route) error {
	if m.rows == nil {
		m.rows = map[string]responseroute.Route{}
	}
	if _, ok := m.rows[routeKey(r.ResponseID, r.UserID)]; !ok {
		m.rows[routeKey(r.ResponseID, r.UserID)] = r
	}
	return nil
}
func (m *memRoutes) Prune(context.Context, time.Time) (int64, error) { return 0, nil }
func (m *memRoutes) Find(_ context.Context, id string, userID uint) (*responseroute.Route, error) {
	r, ok := m.rows[routeKey(id, userID)]
	if !ok {
		return nil, nil
	}
	return &r, nil
}

// answeringForwarder records the forward and reports the response id the
// upstream would have minted.
type answeringForwarder struct {
	got        inference.PassthroughRequest
	responseID string
}

func (a *answeringForwarder) ForwardPassthrough(_ context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	a.got = req
	w.WriteHeader(http.StatusOK)
	return http.StatusOK, &inference.PassthroughUsage{ResponseID: a.responseID}, nil
}

func TestCreateResponse_ForwardsAndRemembersTheRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &answeringForwarder{responseID: "resp_123"}
	routes := &memRoutes{}
	h := &ResponseHandler{forwarder: fwd, resolver: &fakeResolver{pm: &domainmodel.ProviderModel{ID: 1, ModelPublicID: "openai/gpt", ProviderOriginalModelID: "gpt-4.1"}}, providers: fakeProviders{}, routes: routes}

	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"openai/gpt","input":"hi","previous_response_id":"resp_0","store":true}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if string(fwd.got.Body) != `{"model":"gpt-4.1","input":"hi","previous_response_id":"resp_0","store":true}` {
		t.Fatalf("only the model may change: %s", fwd.got.Body)
	}
	r, _ := routes.Find(context.Background(), "resp_123", 7)
	if r == nil || r.ProviderID != openAI.ID || r.UserID != 7 {
		t.Fatalf("the minted id must be routed to the provider that answered: %+v", r)
	}
}

func TestIDRoutes_ForwardToTheProviderThatMintedTheID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	routes := &memRoutes{rows: map[string]responseroute.Route{routeKey("resp_9", 7): {ResponseID: "resp_9", ProviderID: openAI.ID, UserID: 7}}}
	for _, tc := range []struct {
		method, suffix string
		call           func(h *ResponseHandler, c *gin.Context)
		wantPath       string
	}{
		{http.MethodGet, "", (*ResponseHandler).GetResponse, "/responses/resp_9"},
		{http.MethodDelete, "", (*ResponseHandler).DeleteResponse, "/responses/resp_9"},
		{http.MethodPost, "/cancel", (*ResponseHandler).CancelResponse, "/responses/resp_9/cancel"},
		{http.MethodGet, "/input_items?limit=2", (*ResponseHandler).ListInputItems, "/responses/resp_9/input_items?limit=2"},
	} {
		fwd := &answeringForwarder{}
		h := &ResponseHandler{forwarder: fwd, providers: fakeProviders{}, routes: routes}
		c, rec := newCtx(tc.method, "/v1/responses/resp_9"+tc.suffix, "")
		c.Params = gin.Params{{Key: "response_id", Value: "resp_9"}}
		tc.call(h, c)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d body %s", tc.method, tc.suffix, rec.Code, rec.Body.String())
		}
		if fwd.got.Path != tc.wantPath || fwd.got.Method != tc.method || fwd.got.Provider != openAI {
			t.Fatalf("%s %s: forwarded %s %s to %v", tc.method, tc.suffix, fwd.got.Method, fwd.got.Path, fwd.got.Provider)
		}
	}
}

func TestIDRoutes_UnknownOrForeignIDIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	routes := &memRoutes{rows: map[string]responseroute.Route{routeKey("resp_other", 99): {ResponseID: "resp_other", ProviderID: openAI.ID, UserID: 99}}}
	fwd := &answeringForwarder{}
	h := &ResponseHandler{forwarder: fwd, providers: fakeProviders{}, routes: routes}
	for _, id := range []string{"resp_missing", "resp_other"} {
		c, rec := newCtx(http.MethodGet, "/v1/responses/"+id, "")
		c.Params = gin.Params{{Key: "response_id", Value: id}}
		h.GetResponse(c)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: want 404, got %d", id, rec.Code)
		}
	}
	if fwd.got.Provider != nil {
		t.Fatal("nothing may be forwarded for an id the caller does not own")
	}
}

func TestCreateResponse_ModelRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ResponseHandler{forwarder: &answeringForwarder{}, resolver: &fakeResolver{}}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

// TestIDRoutes_SameIDFromAnotherUserDoesNotShadow: ids are minted by providers,
// so another caller holding the same id must not block this caller's route.
func TestIDRoutes_SameIDFromAnotherUserDoesNotShadow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	routes := &memRoutes{}
	_ = routes.Save(context.Background(), responseroute.Route{ResponseID: "resp_dup", ProviderID: 99, UserID: 99})
	_ = routes.Save(context.Background(), responseroute.Route{ResponseID: "resp_dup", ProviderID: openAI.ID, UserID: 7})
	fwd := &answeringForwarder{}
	h := &ResponseHandler{forwarder: fwd, providers: fakeProviders{}, routes: routes}
	c, rec := newCtx(http.MethodGet, "/v1/responses/resp_dup", "")
	c.Params = gin.Params{{Key: "response_id", Value: "resp_dup"}}
	h.GetResponse(c)
	if rec.Code != http.StatusOK || fwd.got.Provider != openAI {
		t.Fatalf("want this caller's own route to be forwarded, got %d provider=%v", rec.Code, fwd.got.Provider)
	}
}

// TestErrors_UseTheObjectEnvelope: failures this route owns are rendered in the
// OpenAI object shape, {"error":{"message","type","code"}}.
func TestErrors_UseTheObjectEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ResponseHandler{forwarder: &answeringForwarder{}, resolver: &fakeResolver{}}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"nope"}`)
	h.CreateResponse(c)
	var env struct {
		Error struct {
			Message string  `json:"message"`
			Type    string  `json:"type"`
			Code    *string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound || env.Error.Type != "invalid_request_error" || env.Error.Code == nil || *env.Error.Code != "model_not_found" || env.Error.Message == "" {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

var _ = middlewares.RawBody

// aliasResolver knows one model under its id and its alias (exact id, then
// the alias on a miss) and nothing else, so a wrong spelling cannot pass.
type aliasResolver struct {
	pm    *domainmodel.ProviderModel
	alias string
}

func (f *aliasResolver) SelectProviderModelForModelPublicID(_ context.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if model == f.pm.ModelPublicID || model == f.alias {
		return f.pm, openAI, nil
	}
	return nil, nil, nil
}

func (f *aliasResolver) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return f.SelectProviderModelForModelPublicID(ctx, model)
}

// A request naming the alias reaches the provider as the provider's own id
// and is admitted (credit gate, limits) under the catalog id, the key the
// usage row and the archive are written under as well.
func TestCreateResponse_AliasIsAdmittedUnderTheCatalogID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pm := &domainmodel.ProviderModel{ID: 1, ModelPublicID: "openai/gpt", ProviderOriginalModelID: "gpt-4.1"}
	for _, requested := range []string{"openai/gpt[1m]", "openai/gpt"} {
		fwd := &answeringForwarder{}
		var admitted passthrough.Admission
		h := &ResponseHandler{
			forwarder: fwd,
			resolver:  &aliasResolver{pm: pm, alias: "openai/gpt[1m]"},
			providers: fakeProviders{},
			forward: func(ctx context.Context, c *gin.Context, f passthrough.Forwarder, p *domainmodel.Provider, path string, rec passthrough.UsageRecorder, adm passthrough.Admission) (bool, error) {
				admitted = adm
				return passthrough.Forward(ctx, c, f, p, path, rec, adm)
			},
		}
		c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"`+requested+`","input":"hi"}`)
		h.CreateResponse(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", requested, rec.Code, rec.Body.String())
		}
		if string(fwd.got.Body) != `{"model":"gpt-4.1","input":"hi"}` {
			t.Fatalf("%s: the provider must receive its own id: %s", requested, fwd.got.Body)
		}
		if admitted.ModelKey != "openai/gpt" {
			t.Fatalf("%s: admitted under %q, want the catalog id", requested, admitted.ModelKey)
		}
	}

	h := &ResponseHandler{forwarder: &answeringForwarder{}, resolver: &aliasResolver{pm: pm, alias: "openai/gpt[1m]"}, providers: fakeProviders{}}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"openai/other","input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model: want 404, got %d", rec.Code)
	}
}

// failingResolver answers every lookup with err.
type failingResolver struct{ err error }

func (f failingResolver) SelectProviderModelForModelPublicID(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return nil, nil, f.err
}

func (f failingResolver) SelectProviderModelForModelPublicIDIncludingInactive(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return nil, nil, f.err
}

// Only an unknown model is a 404. A resolver failure (the alias table
// unreachable, say) is a logged 5xx, not a silent "model not found".
func TestCreateResponse_ResolverFailureIs5xxAndNotFoundStays404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ResponseHandler{forwarder: &answeringForwarder{}, resolver: failingResolver{err: errors.New("alias table unavailable")}, providers: fakeProviders{}}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"openai/gpt[1m]","input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 for a resolver failure, got %d %s", rec.Code, rec.Body.String())
	}

	notFound := platformerrors.NewError(context.Background(), platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "model not found", nil, "test")
	h = &ResponseHandler{forwarder: &answeringForwarder{}, resolver: failingResolver{err: notFound}, providers: fakeProviders{}}
	c, rec = newCtx(http.MethodPost, "/v1/responses", `{"model":"openai/nope","input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for a not-found error, got %d %s", rec.Code, rec.Body.String())
	}
}
