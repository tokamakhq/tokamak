package usagemeta

import (
	"strings"
	"testing"
)

const claudeSession = "0b8f6f0e-8f5e-4c43-9a55-3b1f1a2f9c11"

// B9: X-Claude-Code-Session-Id attributes a request whose
// body carries no session, and changes nothing any earlier source attributed.
func TestClaudeCodeSessionHeaderIsTheLastFallback(t *testing.T) {
	// The passthrough handler walked the body and found no session.
	c := testContext(t)
	c.Set(ClientSessionKey, "")
	c.Request.Header.Set(ClaudeCodeSessionHeader, claudeSession)
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != claudeSession {
		t.Fatalf("header fallback: %v", m.ClientSessionID)
	}

	// A session the body carried wins.
	c.Set(ClientSessionKey, "session-from-body")
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != "session-from-body" {
		t.Fatalf("body must win over the header: %v", m.ClientSessionID)
	}

	// Every earlier header spelling wins too (Codex's Session-Id).
	c = testContext(t)
	c.Set(ClientSessionKey, "")
	c.Request.Header.Set("Session-Id", "codex-session")
	c.Request.Header.Set(ClaudeCodeSessionHeader, claudeSession)
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != "codex-session" {
		t.Fatalf("an earlier header must win: %v", m.ClientSessionID)
	}

	// Nobody parsed the body yet: the raw body's session still wins.
	c = testContext(t)
	c.Set("tokamak_raw_request_body", []byte(`{"metadata":{"user_id":"user_abc_account_def_session_`+claudeSession+`"}}`))
	c.Request.Header.Set(ClaudeCodeSessionHeader, "11111111-2222-3333-4444-555555555555")
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != claudeSession {
		t.Fatalf("raw body session must win over the header: %v", m.ClientSessionID)
	}
	// ...and a raw body with no session falls through to the header.
	c = testContext(t)
	c.Set("tokamak_raw_request_body", []byte(`{"model":"m"}`))
	c.Request.Header.Set(ClaudeCodeSessionHeader, claudeSession)
	if m := Collect(c); m.ClientSessionID == nil || *m.ClientSessionID != claudeSession {
		t.Fatalf("raw body without a session: %v", m.ClientSessionID)
	}
}

func TestClaudeCodeSessionHeaderIsLabelledNotTruncated(t *testing.T) {
	for _, bad := range []string{strings.Repeat("a", MaxClientSessionIDLength+1), "not a label", "  "} {
		c := testContext(t)
		c.Set(ClientSessionKey, "")
		c.Request.Header.Set(ClaudeCodeSessionHeader, bad)
		if m := Collect(c); m.ClientSessionID != nil {
			t.Fatalf("%q kept as %q", bad, *m.ClientSessionID)
		}
	}
	c := testContext(t)
	c.Set(ClientSessionKey, "")
	c.Request.Header.Set(ClaudeCodeSessionHeader, "  "+claudeSession+"  ")
	if got := ClientSession(c); got != claudeSession {
		t.Fatalf("trimmed id = %q", got)
	}
}
