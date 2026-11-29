package responses

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/responseroute"
)

// keyRouter answers RouteForResponse with a fixed result; it serves no new
// requests.
type keyRouter struct {
	route *orgcredential.Route
	err   error
}

func (k keyRouter) Route(context.Context, orgcredential.RouteRequest) (*orgcredential.Route, error) {
	return nil, nil
}
func (k keyRouter) Observe(context.Context, *orgcredential.Route, int, string) {}
func (k keyRouter) PinnedForKind(context.Context, uint, string) bool           { return false }
func (k keyRouter) RouteForResponse(context.Context, uint, int64) (*orgcredential.Route, error) {
	return k.route, k.err
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// A follow-up for a response an org key minted goes to that key; a key that
// cannot serve, or a lookup that fails, is a retryable 503, a deleted key a
// 404, and a body that could not be captured is refused as on the platform
// path rather than forwarded empty on the organization's key.
func TestOrgKeyFollowUps(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cred, org := int64(5), uint(42)
	routes := &memRoutes{rows: map[string]responseroute.Route{routeKey("resp_org", 7): {ResponseID: "resp_org", OrgCredentialID: &cred, OrganizationID: &org, UserID: 7}}}
	key := &orgcredential.Route{CredentialID: cred, CredentialPublicID: "opc_x", Alias: "prod", Kind: orgcredential.KindOpenAI,
		OrganizationID: org, Endpoint: orgcredential.Endpoint{BaseURL: "https://api.openai.com/v1"}}
	for _, tc := range []struct {
		name   string
		router keyRouter
		body   io.Reader
		want   int
	}{
		{"served by the key", keyRouter{route: key}, nil, http.StatusOK},
		{"key unavailable", keyRouter{err: orgcredential.ErrNoServableKey}, nil, http.StatusServiceUnavailable},
		{"lookup failed", keyRouter{err: errors.New("organizations: timeout")}, nil, http.StatusServiceUnavailable},
		{"key deleted", keyRouter{}, nil, http.StatusNotFound},
		{"body not captured", keyRouter{route: key}, failingBody{}, http.StatusBadRequest},
	} {
		fwd := &answeringForwarder{}
		h := &ResponseHandler{forwarder: fwd, providers: fakeProviders{}, routes: routes, byok: tc.router}
		c, rec := newCtx(http.MethodPost, "/v1/responses/resp_org/cancel", "")
		if tc.body != nil {
			c.Request.Body = io.NopCloser(tc.body)
			c.Request.ContentLength = 10
		}
		c.Params = gin.Params{{Key: "response_id", Value: "resp_org"}}
		h.CancelResponse(c)
		if rec.Code != tc.want {
			t.Fatalf("%s: status %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		forwarded := fwd.got.Provider != nil
		if forwarded != (tc.want == http.StatusOK) {
			t.Fatalf("%s: forwarded=%v", tc.name, forwarded)
		}
		if forwarded && (fwd.got.Path != "/responses/resp_org/cancel" || fwd.got.Provider.PublicID != "byok:opc_x") {
			t.Fatalf("%s: forwarded %s to %+v", tc.name, fwd.got.Path, fwd.got.Provider)
		}
	}
}
