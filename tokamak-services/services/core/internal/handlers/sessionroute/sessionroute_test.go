package sessionroute

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/sessionrouting"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

func newContext(t *testing.T, body string, headers map[string]string, orgID int64) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	middlewares.CaptureRawBody(c)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 1, OrgID: orgID}})
	return c
}

const claudeBody = `{"model":"claude-sonnet-4-5","metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"body-session-1\"}"},"messages":[{"role":"user","content":"hi"}]}`

func TestRawSessionOrder(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		want    string
	}{
		{"body metadata first", claudeBody, map[string]string{"Session-Id": "hdr", "X-Claude-Code-Session-Id": "cc", usagemeta.LaunchHeader: "launch"}, "body-session-1"},
		{"prompt_cache_key", `{"prompt_cache_key":"pck-1","input":"x"}`, map[string]string{"Session-Id": "hdr"}, "pck-1"},
		{"codex session-id header", `{"input":"x"}`, map[string]string{"Session-Id": "codex-sess", "X-Claude-Code-Session-Id": "cc"}, "codex-sess"},
		{"claude code header", `{"messages":[]}`, map[string]string{"X-Claude-Code-Session-Id": "cc-sess", usagemeta.LaunchHeader: "launch"}, "cc-sess"},
		{"launch id last", `{"messages":[]}`, map[string]string{usagemeta.LaunchHeader: "launch-1"}, "launch-1"},
		{"nothing", `{"messages":[]}`, nil, ""},
		{"malformed ids are dropped", `{"prompt_cache_key":"has space"}`, map[string]string{"Session-Id": strings.Repeat("x", 65), usagemeta.LaunchHeader: "ok-launch"}, "ok-launch"},
	}
	for _, tc := range cases {
		c := newContext(t, tc.body, tc.headers, 9)
		if got := Raw(c); got != tc.want {
			t.Errorf("%s: Raw = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The derivation runs once; the body session it parsed is the one usage
// metadata reuses (ClientSessionKey), and a launch id never becomes a usage
// client_session_id.
func TestRawIsMemoizedAndDoesNotMoveUsageAttribution(t *testing.T) {
	c := newContext(t, `{"messages":[]}`, map[string]string{usagemeta.LaunchHeader: "launch-1"}, 9)
	if Raw(c) != "launch-1" {
		t.Fatal("launch fallback")
	}
	c.Request.Header.Set(usagemeta.LaunchHeader, "changed")
	if Raw(c) != "launch-1" {
		t.Fatal("Raw must be derived once per request")
	}
	if got := usagemeta.ClientSession(c); got != "" {
		t.Fatalf("usage client_session_id = %q: a launch id must never become one", got)
	}
	// The body session it parsed is reused (BodySession), but the usage
	// attribution order is untouched: reading the routing key early must not
	// make a header-attributed request body-attributed.
	c2 := newContext(t, claudeBody, map[string]string{"Session-Id": "header-session"}, 9)
	Raw(c2)
	if usagemeta.BodySession(c2, nil) != "body-session-1" {
		t.Fatal("the parsed body session is not memoized")
	}
	if _, set := c2.Get(usagemeta.ClientSessionKey); set {
		t.Fatal("the routing key must not set ClientSessionKey: that is passthrough.Forward's decision")
	}
	if got := usagemeta.ClientSession(c2); got != "header-session" {
		t.Fatalf("usage attribution moved to %q; before the routing key it was the header session", got)
	}
}

func TestEndpointKeyIsOrgScopedAndHashed(t *testing.T) {
	a := EndpointKey(newContext(t, claudeBody, nil, 9))
	b := EndpointKey(newContext(t, claudeBody, nil, 10))
	if a.IsZero() || a == b {
		t.Fatal("the same session in two organizations must place independently")
	}
	if a != sessionrouting.Default().Endpoint(9, "body-session-1") {
		t.Fatal("EndpointKey is the default keyer's Endpoint(org, raw session)")
	}
	if !EndpointKey(newContext(t, `{}`, nil, 9)).IsZero() {
		t.Fatal("no session, no key")
	}
}

func TestClientLabel(t *testing.T) {
	cases := map[string]map[string]string{
		inferencemetrics.RepeatClientClaude: {"User-Agent": "claude-cli/2.1.283 (external, cli)"},
		inferencemetrics.RepeatClientCodex:  {"User-Agent": "codex_cli_rs/0.156.1"},
		inferencemetrics.RepeatClientOmp:    {"X-Client-Name": "omp"},
		inferencemetrics.Other:              {"User-Agent": "curl/8"},
	}
	for want, h := range cases {
		if got := ClientLabel(newContext(t, `{}`, h, 1)); got != want {
			t.Errorf("%v: %q, want %q", h, got, want)
		}
	}
	if got := ClientLabel(newContext(t, `{}`, map[string]string{"X-Client-Name": "codex", "User-Agent": "claude-cli/1"}, 1)); got != inferencemetrics.RepeatClientCodex {
		t.Errorf("the declared client wins: %q", got)
	}
}

func TestObserveRepeatCountsResends(t *testing.T) {
	d := sessionrouting.NewRepeatDetector(100, time.Minute)
	ua := map[string]string{"User-Agent": "claude-cli/2.1.283 (external, cli)"}
	before := inferencemetrics.RepeatPromptCount(inferencemetrics.RepeatClientClaude)
	if ObserveRepeat(newContext(t, claudeBody, ua, 9), d) {
		t.Fatal("first request is not a repeat")
	}
	if !ObserveRepeat(newContext(t, claudeBody, ua, 9), d) {
		t.Fatal("the same body again is a repeat")
	}
	if ObserveRepeat(newContext(t, claudeBody, ua, 10), d) {
		t.Fatal("the same session id in another org is not a repeat")
	}
	next := strings.Replace(claudeBody, `"content":"hi"`, `"content":"next"`, 1)
	if ObserveRepeat(newContext(t, next, ua, 9), d) {
		t.Fatal("a new turn in the session is not a repeat")
	}
	// The hint header, when present, is the prompt id: two different bodies
	// under one prompt id are the same prompt (a resend with edits).
	withHint := map[string]string{"User-Agent": ua["User-Agent"], PromptIDHeader: "prompt-7"}
	ObserveRepeat(newContext(t, claudeBody, withHint, 9), d)
	if !ObserveRepeat(newContext(t, next, withHint, 9), d) {
		t.Fatal("the same prompt-id header is a repeat")
	}
	if ObserveRepeat(newContext(t, `{"messages":[{"role":"user","content":"x"}]}`, ua, 9), d) {
		t.Fatal("no session, not counted")
	}
	if got := inferencemetrics.RepeatPromptCount(inferencemetrics.RepeatClientClaude) - before; got != 2 {
		t.Fatalf("repeat counter moved by %v, want 2", got)
	}
}

// The counter is fed only the hashed key: its only label is the client, and
// no raw session id reaches the exposition.
func TestRepeatCounterCarriesNoSessionID(t *testing.T) {
	d := sessionrouting.NewRepeatDetector(100, time.Minute)
	for i := 0; i < 2; i++ {
		ObserveRepeat(newContext(t, claudeBody, map[string]string{"User-Agent": "claude-cli/2"}, 9), d)
	}
	reg := prometheus.NewRegistry()
	for _, c := range inferencemetrics.PrometheusCollectors() {
		reg.MustRegister(c)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, f := range families {
		if f.GetName() != "tokamak_inference_repeat_prompt_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if len(m.GetLabel()) != 1 || m.GetLabel()[0].GetName() != "client" {
				t.Fatalf("repeat counter labels = %v, want only client", m.GetLabel())
			}
			out.WriteString(m.String())
			out.WriteString(`client="` + m.GetLabel()[0].GetValue() + `"` + "\n")
		}
	}
	if !strings.Contains(out.String(), `client="claude"`) {
		t.Fatalf("series missing:\n%s", out.String())
	}
	for _, raw := range []string{"body-session-1", sessionrouting.Default().Endpoint(9, "body-session-1").Short()} {
		if strings.Contains(out.String(), raw) {
			t.Fatalf("exposition carries %q", raw)
		}
	}
	for _, client := range []string{"claude", "codex", "omp", "other"} {
		if !strings.Contains(out.String(), `client="`+client+`"`) {
			t.Fatalf("series for %s not pre-created", client)
		}
	}
}

func TestRepeatMiddlewareOnlyObservesConversationDialects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		middlewares.CaptureRawBody(c)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 1, OrgID: 77}})
	})
	engine.Use(RepeatMiddleware())
	engine.POST("/v1/messages", func(c *gin.Context) { c.Status(204) })
	engine.POST("/v1/images/generations", func(c *gin.Context) { c.Status(204) })
	body := strings.Replace(claudeBody, "body-session-1", "middleware-session", 1)
	before := inferencemetrics.RepeatPromptCount(inferencemetrics.Other)
	for _, path := range []string{"/v1/messages", "/v1/messages", "/v1/images/generations", "/v1/images/generations"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != 204 {
			t.Fatalf("%s: the middleware changed the answer: %d", path, rec.Code)
		}
	}
	if got := inferencemetrics.RepeatPromptCount(inferencemetrics.Other) - before; got != 1 {
		t.Fatalf("counted %v repeats, want 1 (the second /v1/messages only)", got)
	}
}
