package byokroute

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/passthrough"
)

type stubRouter struct {
	pinned bool
	route  *orgcredential.Route
	err    error
}

func (s stubRouter) Route(context.Context, orgcredential.RouteRequest) (*orgcredential.Route, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.route == nil {
		return nil, nil
	}
	r := *s.route
	return &r, nil
}
func (stubRouter) Observe(context.Context, *orgcredential.Route, int, string) {}
func (s stubRouter) PinnedForKind(context.Context, uint, string) bool         { return s.pinned }

func ctx() *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	return c
}

func TestCatalogIDNormalizesBareClaudeForMessagesOnly(t *testing.T) {
	if got := CatalogID("claude-sonnet-5", orgcredential.DialectMessages); got != "anthropic/claude-sonnet-5" {
		t.Fatal(got)
	}
	if got := CatalogID("claude-sonnet-5", orgcredential.DialectChat); got != "claude-sonnet-5" {
		t.Fatal(got)
	}
	if got := CatalogID("openai/gpt-6-sol", orgcredential.DialectMessages); got != "openai/gpt-6-sol" {
		t.Fatal(got)
	}
}

func lookup(t *testing.T, r stubRouter, platformRoutable bool) *orgcredential.Route {
	t.Helper()
	org := uint(7)
	route, _ := Lookup(context.Background(), r, ctx(), usagelimits.Subject{OrganizationID: &org}, "anthropic/claude-sonnet-5",
		orgcredential.DialectMessages, platformRoutable)
	if route == nil {
		t.Fatal("no route")
	}
	return route
}

func TestLookupDecidesFallbackOnce(t *testing.T) {
	allowed := &orgcredential.Route{Kind: orgcredential.KindAnthropic, Fallback: true}
	if !lookup(t, stubRouter{route: allowed}, true).MayFallBack {
		t.Fatal("org_first with a platform route falls back")
	}
	if lookup(t, stubRouter{route: allowed}, false).MayFallBack {
		t.Fatal("nothing to fall back to without a platform route")
	}
	if lookup(t, stubRouter{route: allowed, pinned: true}, true).MayFallBack {
		t.Fatal("a pinned kind never falls back")
	}
	if lookup(t, stubRouter{route: &orgcredential.Route{Kind: orgcredential.KindAnthropic}}, true).MayFallBack {
		t.Fatal("org_only never falls back")
	}
}

func TestConfigureHandsBackOnlyWhatCanBeServedAgain(t *testing.T) {
	statuses := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusBadGateway}
	withFallback := Configure(context.Background(), ctx(), stubRouter{}, &orgcredential.Route{Kind: orgcredential.KindAnthropic, MayFallBack: true}, passthrough.Admission{})
	for _, st := range statuses {
		if !withFallback.AbandonOnRejection(st) {
			t.Fatalf("%d must be handed back for fallback", st)
		}
	}
	without := Configure(context.Background(), ctx(), stubRouter{}, &orgcredential.Route{Kind: orgcredential.KindAnthropic}, passthrough.Admission{})
	if !without.AbandonOnRejection(http.StatusUnauthorized) {
		t.Fatal("a 401 becomes byok_key_unavailable, never the provider's 401")
	}
	for _, st := range statuses[1:] {
		if without.AbandonOnRejection(st) {
			t.Fatalf("without fallback the provider's %d reaches the client as sent", st)
		}
	}
}

func TestAfterFollowsTheLookupDecision(t *testing.T) {
	abandoned := &passthrough.AbandonedError{Status: 401}
	route := &orgcredential.Route{Kind: orgcredential.KindAnthropic, Fallback: true, MayFallBack: true}
	if v := After(ctx(), route, nil); v != Served {
		t.Fatalf("success: %v", v)
	}
	if v := After(ctx(), route, errors.New("boom")); v != Served {
		t.Fatalf("an ordinary error is the org key's answer: %v", v)
	}
	c := ctx()
	if v := After(c, route, abandoned); v != FallBack {
		t.Fatalf("fallback: %v", v)
	}
	if !c.GetBool("tokamak.byok.fallback") || c.Writer.Header().Get(CredentialSourceHeader) != "org_key_fallback" {
		t.Fatal("a fallback must tag the platform row and the response")
	}
	if v := After(ctx(), &orgcredential.Route{Kind: orgcredential.KindAnthropic}, abandoned); v != Unavailable {
		t.Fatalf("no fallback: %v", v)
	}
}

func TestLookupReportsAKeyThatHoldsTheModel(t *testing.T) {
	org := uint(7)
	subject := usagelimits.Subject{OrganizationID: &org}
	c := ctx()
	route, unavailable := Lookup(context.Background(), stubRouter{err: orgcredential.ErrNoServableKey}, c, subject,
		"anthropic/claude-sonnet-5", orgcredential.DialectMessages, true)
	if route != nil || !unavailable {
		t.Fatal("no servable key under org_only must answer 503, not fall through to Tokamak")
	}
	if c.Writer.Header().Get(CredentialSourceHeader) != "org_key" {
		t.Fatal("the refusal is the org key's")
	}
	route, unavailable = Lookup(context.Background(), stubRouter{err: errors.New("db down")}, ctx(), subject,
		"anthropic/claude-sonnet-5", orgcredential.DialectMessages, true)
	if route != nil || unavailable {
		t.Fatal("an infrastructure error serves on Tokamak")
	}
}
