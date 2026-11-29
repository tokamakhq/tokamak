package usagemeta

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/usagetracking"
)

func testContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	return c
}

func TestCollectLeavesAbsentValuesNil(t *testing.T) {
	m := Collect(testContext(t))
	if m.UserAgent != nil || m.ClientName != nil || m.APIKeyID != nil {
		t.Fatal("expected nil for absent headers and principal")
	}
}

func TestCollectAndApplyStampsHeaders(t *testing.T) {
	c := testContext(t)
	c.Request.Header.Set("User-Agent", "claude-cli/1.0")
	c.Request.Header.Set("X-Client-Name", "claude")

	var e usagetracking.UsageEvent
	Collect(c).Apply(&e)

	if e.UserAgent == nil || *e.UserAgent != "claude-cli/1.0" {
		t.Fatalf("user agent not applied: %v", e.UserAgent)
	}
	if e.ClientName == nil || *e.ClientName != "claude-code" {
		t.Fatalf("client name not applied: %v", e.ClientName)
	}
}

func TestApplyDoesNotOverwriteExistingRequestID(t *testing.T) {
	existing := "resp_public_id"
	e := usagetracking.UsageEvent{RequestID: &existing}
	rid := "req_gateway"
	Meta{RequestID: &rid}.Apply(&e)
	if *e.RequestID != existing {
		t.Fatalf("request id overwritten: %s", *e.RequestID)
	}

	var fresh usagetracking.UsageEvent
	Meta{RequestID: &rid}.Apply(&fresh)
	if fresh.RequestID == nil || *fresh.RequestID != rid {
		t.Fatal("request id not filled when unset")
	}
}

func TestMillisClampAndZeroHandling(t *testing.T) {
	if Millis(time.Time{}) != nil {
		t.Fatal("zero start must yield nil")
	}
	if MillisBetween(time.Now(), time.Time{}) != nil {
		t.Fatal("zero end must yield nil")
	}
	start := time.Now()
	if d := MillisBetween(start, start.Add(-time.Second)); d == nil || *d != 0 {
		t.Fatalf("negative interval must clamp to 0, got %v", d)
	}
	if d := MillisBetween(start, start.Add(1500*time.Millisecond)); d == nil || *d != 1500 {
		t.Fatalf("expected 1500ms, got %v", d)
	}
}

func TestCollectFallsBackToTheUserAgentProductToken(t *testing.T) {
	c := testContext(t)
	c.Request.Header.Set("User-Agent", "opencode/1.18.22 ai-sdk/provider-utils")
	m := Collect(c)
	if m.ClientName == nil || *m.ClientName != "opencode" {
		t.Fatalf("user agent fallback: %v", m.ClientName)
	}
	c.Request.Header.Set("X-Client-Name", "droid")
	if m := Collect(c); m.ClientName == nil || *m.ClientName != "droid" {
		t.Fatalf("declared label must win: %v", m.ClientName)
	}
	c.Request.Header.Set("X-Client-Name", "something-new")
	if m := Collect(c); m.ClientName == nil || *m.ClientName != "opencode" {
		t.Fatalf("unknown declared label falls back to the user agent: %v", m.ClientName)
	}
	c.Request.Header.Set("User-Agent", "curl/8.0")
	if m := Collect(c); m.ClientName == nil || *m.ClientName != "unknown" {
		t.Fatalf("an unrecognised agent stays unknown, never invented: %v", m.ClientName)
	}
}

func TestCollectReadsLaunchAndClientSessionIdentities(t *testing.T) {
	c := testContext(t)
	c.Request.Header.Set(LaunchHeader, "0f1e2d3c4b5a69788796a5b4c3d2e1f0")
	c.Request.Header.Set("Session_id", "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f")
	var e usagetracking.UsageEvent
	Collect(c).Apply(&e)
	if e.LaunchID == nil || *e.LaunchID != "0f1e2d3c4b5a69788796a5b4c3d2e1f0" {
		t.Fatalf("launch id: %v", e.LaunchID)
	}
	if e.ClientSessionID == nil || *e.ClientSessionID != "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f" {
		t.Fatalf("client session from header: %v", e.ClientSessionID)
	}
	// The parsed-body key wins over a header.
	c.Set(ClientSessionKey, "conv-from-body")
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != "conv-from-body" {
		t.Fatalf("body key: %v", m.ClientSessionID)
	}
	// Free text and over-long values are dropped, never truncated.
	c.Request.Header.Set(LaunchHeader, "not a label")
	if m := Collect(c); m.LaunchID != nil {
		t.Fatalf("malformed launch id kept: %v", *m.LaunchID)
	}
}

// TestCollectReadsJanAgentRequestsWithNoJanSpecificParsing pins the request
// shape Jan Agent sends (Jan PR 1): a `Jan-Agent/<ver>` User-Agent names the
// client and X-Session-Id carries its session, even though passthrough already
// walked a Jan body that names no session (the key is set to ""). A launched
// run adds X-Client-Name and the launch id through JAN_CUSTOM_HEADERS.
func TestCollectReadsJanAgentRequestsWithNoJanSpecificParsing(t *testing.T) {
	const session = "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b"
	c := testContext(t)
	c.Set(ClientSessionKey, "")
	c.Request.Header.Set("User-Agent", "Jan-Agent/0.8.4-55 (linux; x86_64)")
	c.Request.Header.Set("X-Session-Id", session)
	var e usagetracking.UsageEvent
	Collect(c).Apply(&e)
	if e.ClientName == nil || *e.ClientName != "jan-agent" {
		t.Fatalf("hand-run Jan label: %v", e.ClientName)
	}
	if e.ClientSessionID == nil || *e.ClientSessionID != session {
		t.Fatalf("hand-run Jan session: %v", e.ClientSessionID)
	}
	if e.LaunchID != nil {
		t.Fatalf("a hand-run request has no launch id: %v", *e.LaunchID)
	}

	c.Request.Header.Set("X-Client-Name", "jan-agent")
	c.Request.Header.Set(LaunchHeader, "9a8b7c6d5e4f30211203f4e5d6c7b8a9")
	e = usagetracking.UsageEvent{}
	Collect(c).Apply(&e)
	if e.ClientName == nil || *e.ClientName != "jan-agent" || e.LaunchID == nil || *e.LaunchID != "9a8b7c6d5e4f30211203f4e5d6c7b8a9" ||
		e.ClientSessionID == nil || *e.ClientSessionID != session {
		t.Fatalf("launched Jan: client %v launch %v session %v", e.ClientName, e.LaunchID, e.ClientSessionID)
	}

	// Jan Desktop's `Jan/<ver>` is not the agent.
	d := testContext(t)
	d.Request.Header.Set("User-Agent", "Jan/0.7.6")
	if m := Collect(d); m.ClientName != nil {
		t.Fatalf("Jan Desktop labelled: %v", *m.ClientName)
	}
}

func TestClientSessionBodyIsReadAtMostOnce(t *testing.T) {
	body := []byte(`{"model":"gpt","prompt_cache_key":"conv-from-raw-body"}`)
	// Nobody parsed the body yet: the captured raw body is the fallback.
	c := testContext(t)
	c.Set("tokamak_raw_request_body", body)
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != "conv-from-raw-body" {
		t.Fatalf("raw body fallback: %v", m.ClientSessionID)
	}
	// A handler already walked the body and found nothing: the raw body is
	// NOT read again, and a header still counts.
	c = testContext(t)
	c.Set("tokamak_raw_request_body", body)
	c.Set(ClientSessionKey, "")
	if m := Collect(c); m.ClientSessionID != nil {
		t.Fatalf("body re-parsed after the handler found nothing: %v", *m.ClientSessionID)
	}
	c.Request.Header.Set("X-Session-Id", "from-header")
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != "from-header" {
		t.Fatalf("header ignored after an empty body parse: %v", m.ClientSessionID)
	}
}

func TestClientSessionFromBodyReadsEveryDialect(t *testing.T) {
	cases := map[string]string{
		`{"model":"claude","metadata":{"user_id":"user_9b2f_account_5a6b_session_8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f"}}`: "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f",
		`{"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"abc-123\"}"}}`:                                     "abc-123",
		`{"model":"gpt","prompt_cache_key":"019a0b1c-conv","input":[]}`:                                                   "019a0b1c-conv",
		`{"metadata":{"session_id":"declared-1"},"prompt_cache_key":"ignored-when-declared"}`:                             "declared-1",
		`{"metadata":{"user_id":"plain-user"}}`:                                                                           "",
		`{"metadata":{"user_id":"user_x_session_has spaces"}}`:                                                            "",
		`[1,2,3]`:  "",
		`not json`: "",
		`{"prompt_cache_key":"` + strings.Repeat("a", 65) + `"}`: "",
	}
	for body, want := range cases {
		if got := ClientSessionFromBody([]byte(body)); got != want {
			t.Errorf("ClientSessionFromBody(%s) = %q, want %q", body, got, want)
		}
	}
}

func TestUpstreamRequestIDPrefersTheUpstreamHeader(t *testing.T) {
	up := map[string][]string{"Request-Id": {"req_011CTfixture"}}
	if got := UpstreamRequestID(up, "gw-1"); got == nil || *got != "req_011CTfixture" {
		t.Fatalf("upstream id: %v", got)
	}
	if got := UpstreamRequestID(nil, "gw-1"); got == nil || *got != "gw-1" {
		t.Fatalf("gateway fallback: %v", got)
	}
	if got := UpstreamRequestID(map[string][]string{"X-Request-Id": {"free text"}}, ""); got != nil {
		t.Fatalf("malformed id kept: %v", *got)
	}
}
