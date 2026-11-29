package modelroute

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/routingcost"
	middlewares "tokamak/core/internal/middleware"
)

type fakeRouter struct {
	decision *modelrouter.Decision
	err      error
	got      *modelrouter.Request
}

func (f *fakeRouter) Route(ctx context.Context, req modelrouter.Request) (*modelrouter.Decision, error) {
	f.got = &req
	if routingcost.FromContext(ctx) != nil {
		panic("candidate checks must run without the request's routing record")
	}
	return f.decision, f.err
}

func newCtx(body string) (*gin.Context, *httptest.ResponseRecorder, context.Context) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	middlewares.CaptureRawBody(c)
	c.Set("organization_id", uint(42))
	ctx := routingcost.WithRequest(context.Background(), []byte(body))
	return c, w, ctx
}

func TestResolve_LeavesOrdinaryModelsAlone(t *testing.T) {
	c, w, ctx := newCtx(`{"model":"acme/model"}`)
	r := &fakeRouter{decision: &modelrouter.Decision{Model: "x/y"}}
	got, err := Resolve(ctx, c, r, "acme/model", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "acme/model", got)
	require.Nil(t, r.got, "only tokamak/auto consults the router")
	require.Empty(t, w.Header().Get(HeaderRoutedModel))

	got, err = Resolve(ctx, c, nil, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "tokamak/auto", got, "no router: resolved like any id, so the caller answers 404")
	require.Nil(t, Of(nil), "a nil router must stay a nil interface")
}

func TestResolve_DisabledPolicyKeepsTheVirtualID(t *testing.T) {
	c, _, ctx := newCtx(`{"model":"tokamak/auto"}`)
	got, err := Resolve(ctx, c, &fakeRouter{}, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "tokamak/auto", got)
}

func TestResolve_RecordsTheDecision(t *testing.T) {
	body := `{"model":"tokamak/auto","messages":[{"role":"user","content":"hi"}]}`
	c, w, ctx := newCtx(body)
	r := &fakeRouter{decision: &modelrouter.Decision{Requested: "tokamak/auto", Model: "anthropic/claude-haiku-4-5",
		Tier: "fast", Reason: modelrouter.ReasonClassified}}
	got, err := Resolve(ctx, c, r, "Tokamak/Auto", modelrouter.DialectMessages, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "anthropic/claude-haiku-4-5", got)
	require.Equal(t, "anthropic/claude-haiku-4-5", w.Header().Get(HeaderRoutedModel))

	require.Equal(t, modelrouter.DialectMessages, r.got.Dialect)
	require.Equal(t, uint(42), r.got.Subject.OrganizationID)
	require.Equal(t, uint(7), r.got.Subject.UserID)
	require.JSONEq(t, body, string(r.got.Body))
	require.Positive(t, r.got.EstimatedInputTokens)

	record := routingcost.JSON(ctx)
	require.NotNil(t, record)
	var parsed struct {
		ModelRoute modelrouter.Decision `json:"model_route"`
	}
	require.NoError(t, json.Unmarshal([]byte(*record), &parsed))
	require.Equal(t, "fast", parsed.ModelRoute.Tier)
	require.Equal(t, "anthropic/claude-haiku-4-5", parsed.ModelRoute.Model)
}

func TestResolve_Errors(t *testing.T) {
	c, _, ctx := newCtx(`{"model":"tokamak/auto"}`)

	_, err := Resolve(ctx, c, &fakeRouter{err: &modelrouter.NoCandidateError{Denied: true}}, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	var re *Error
	require.ErrorAs(t, err, &re)
	require.Equal(t, http.StatusForbidden, re.Status)

	_, err = Resolve(ctx, c, &fakeRouter{err: &modelrouter.NoCandidateError{}}, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.ErrorAs(t, err, &re)
	require.Equal(t, http.StatusServiceUnavailable, re.Status)

	_, err = Resolve(ctx, c, &fakeRouter{err: errors.New("pq: connection refused to 10.0.0.3")}, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.ErrorAs(t, err, &re)
	require.Equal(t, http.StatusServiceUnavailable, re.Status)
	require.NotContains(t, re.Message, "10.0.0.3", "internal causes stay out of the client message")
}

func TestResolve_PassesTheHandlersOptions(t *testing.T) {
	c, _, ctx := newCtx(`{"model":"tokamak/auto"}`)
	r := &fakeRouter{decision: &modelrouter.Decision{Model: "x/y"}}
	cont := &modelrouter.Continuation{Model: "x/y", ProviderID: 3}
	_, err := Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectResponses, 7, Options{CacheOnly: true, Continuation: cont})
	require.NoError(t, err)
	require.True(t, r.got.CacheOnly)
	require.Equal(t, cont, r.got.Continuation)
}

// An api_key-scoped access policy can only apply if the subject names the key.
// Through the gateway the key id arrives as a delegation claim bridged into
// the principal's credentials (middlewares.principalFromAuthorizedRequest).
func TestResolve_SubjectCarriesTheAPIKey(t *testing.T) {
	c, _, ctx := newCtx(`{"model":"tokamak/auto"}`)
	c.Set("principal", domain.Principal{ID: "7", AuthMethod: domain.AuthMethodAPIKey,
		Credentials: map[string]string{"auth_method": "gateway_delegation", "api_key_id": "5fe822e6-af78-4c4a-a8b3-c5a2c8eeb7d5"}})
	r := &fakeRouter{decision: &modelrouter.Decision{Model: "x/y"}}
	_, err := Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "5fe822e6-af78-4c4a-a8b3-c5a2c8eeb7d5", r.got.Subject.APIKeyID)

	c, _, ctx = newCtx(`{"model":"tokamak/auto"}`)
	c.Set("principal", domain.Principal{ID: "7", AuthMethod: domain.AuthMethodJWT})
	_, err = Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Empty(t, r.got.Subject.APIKeyID, "a session has no key to match")
}

// The router keeps its per-session memory under the client's own session id:
// a header, or what an agent puts in the body (Claude Code's metadata.user_id,
// Codex's prompt_cache_key).
func TestResolve_PassesTheClientSession(t *testing.T) {
	c, _, ctx := newCtx(`{"model":"tokamak/auto","metadata":{"user_id":"{\"session_id\":\"0f8e6c1a-2b3d-4e5f-8a9b-7c6d5e4f3a2b\"}"}}`)
	r := &fakeRouter{decision: &modelrouter.Decision{Model: "x/y"}}
	_, err := Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectMessages, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "0f8e6c1a-2b3d-4e5f-8a9b-7c6d5e4f3a2b", r.got.Session)

	c, _, ctx = newCtx(`{"model":"tokamak/auto"}`)
	c.Request.Header.Set("X-Session-Id", "sess-42")
	_, err = Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Equal(t, "sess-42", r.got.Session)

	c, _, ctx = newCtx(`{"model":"tokamak/auto"}`)
	_, err = Resolve(ctx, c, r, "tokamak/auto", modelrouter.DialectChat, 7, Options{})
	require.NoError(t, err)
	require.Empty(t, r.got.Session)
}

// A request handed to the router is timed as route_kind=auto; any other id
// stays direct, so the classifier's wait never inflates direct requests'
// model_resolution.
func TestResolve_LabelsTheAdmissionRouteKind(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		model string
		kind  inferencemetrics.RouteKind
	}{{"tokamak/auto", inferencemetrics.RouteAuto}, {"acme/model", inferencemetrics.RouteDirect}} {
		engine := gin.New()
		engine.Use(middlewares.InferenceAdmissionClock())
		engine.POST("/v1/chat/completions", func(c *gin.Context) {
			middlewares.CaptureRawBody(c)
			start := time.Now()
			r := &fakeRouter{decision: &modelrouter.Decision{Model: "x/y"}}
			_, err := Resolve(routingcost.WithRequest(c.Request.Context(), nil), c, r, tc.model, modelrouter.DialectChat, 7, Options{})
			require.NoError(t, err)
			middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionModelResolution, inferencemetrics.OutcomeOK, start)
			c.Status(http.StatusNoContent)
		})
		before := inferencemetrics.AdmissionStageRouteSamples(inferencemetrics.AdmissionModelResolution, tc.kind, inferencemetrics.OutcomeOK)
		engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+tc.model+`"}`)))
		require.EqualValues(t, 1, inferencemetrics.AdmissionStageRouteSamples(inferencemetrics.AdmissionModelResolution, tc.kind, inferencemetrics.OutcomeOK)-before, tc.model)
	}
}
