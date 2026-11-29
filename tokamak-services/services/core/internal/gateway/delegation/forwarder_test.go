package delegation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

func newTestForwarder(t *testing.T) *Forwarder {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	m, err := NewMinter("kid", priv)
	if err != nil {
		t.Fatalf("new minter: %v", err)
	}
	return NewForwarder(m)
}

func authorizedRequest(sub string) contract.AuthorizedRequest {
	return contract.AuthorizedRequest{
		Principal: contract.Principal{
			ID:      0,
			Subject: sub,
			Type:    contract.PrincipalUser,
			Email:   "test@corp.test",
		},
		Permission: "core-access",
		RequestID:  "test-req",
	}
}

// TestMintForward_CoreAudienceAcceptedForToolCall pins the fix for
// the tool-call 401: the forwarder must now accept
// (tokamak-core, responses.tool-call) so the loopback /v1/mcp call
// from /v1/responses succeeds.
func TestMintForward_CoreAudienceAcceptedForToolCall(t *testing.T) {
	f := newTestForwarder(t)
	tok, err := f.MintForward(context.Background(), authorizedRequest("user-1"),
		contract.PurposeResponsesToolCall, contract.AudienceCore)
	if err != nil {
		t.Fatalf("expected core+responses.tool-call to be allowed, got %v", err)
	}
	if tok == "" {
		t.Fatalf("expected a token, got empty string")
	}
	// Sanity: it's a JWS (three base64-url chunks).
	if strings.Count(tok, ".") != 2 {
		t.Fatalf("token is not a JWS: %q", tok)
	}
}

// TestMintForward_CoreAudienceAcceptedForMCPConnector covers the
// second new allowlist entry — connector outbound MCP calls.
func TestMintForward_CoreAudienceAcceptedForMCPConnector(t *testing.T) {
	f := newTestForwarder(t)
	_, err := f.MintForward(context.Background(), authorizedRequest("user-2"),
		contract.PurposeMCPConnectorOutbound, contract.AudienceCore)
	if err != nil {
		t.Fatalf("expected core+mcp.connector.outbound to be allowed, got %v", err)
	}
}

// TestMintForward_RejectsUnknownAudience guards against accidental
// widening — random audiences must still be rejected.
func TestMintForward_RejectsUnknownAudience(t *testing.T) {
	f := newTestForwarder(t)
	_, err := f.MintForward(context.Background(), authorizedRequest("user-3"),
		contract.PurposeResponsesToolCall, "tokamak-rogue")
	if err == nil {
		t.Fatalf("expected unknown audience to be rejected")
	}
	if !strings.Contains(err.Error(), "audience") {
		t.Fatalf("expected audience-related error, got %v", err)
	}
}

// TestMintForward_RejectsUnknownPurposeForKnownAudience: even with
// a known audience, only allowlisted purposes are accepted.
func TestMintForward_RejectsUnknownPurposeForKnownAudience(t *testing.T) {
	f := newTestForwarder(t)
	_, err := f.MintForward(context.Background(), authorizedRequest("user-4"),
		"some.unknown.purpose", contract.AudienceCore)
	if err == nil {
		t.Fatalf("expected unknown purpose to be rejected")
	}
	if !strings.Contains(err.Error(), "purpose") {
		t.Fatalf("expected purpose-related error, got %v", err)
	}
}

// TestMintForward_RejectsEmptySubject — a bug-bait test for the
// Principal.ID = 0 + Subject = "" path. Forwarder must refuse to
// mint a token with no identifiable subject.
func TestMintForward_RejectsEmptySubject(t *testing.T) {
	f := newTestForwarder(t)
	ar := contract.AuthorizedRequest{
		Principal: contract.Principal{Type: contract.PrincipalUser},
	}
	_, err := f.MintForward(context.Background(), ar,
		contract.PurposeResponsesToolCall, contract.AudienceCore)
	if err == nil {
		t.Fatalf("expected empty subject to be rejected")
	}
	if !strings.Contains(err.Error(), "subject") {
		t.Fatalf("expected subject-related error, got %v", err)
	}
}

// TestForwarder_NilMinter — defensive nil-check on the Forwarder.
func TestForwarder_NilMinter(t *testing.T) {
	var f *Forwarder // zero-value
	_, err := f.MintForward(context.Background(), authorizedRequest("u"),
		contract.PurposeResponsesToolCall, contract.AudienceCore)
	if err == nil {
		t.Fatalf("expected nil forwarder to return error")
	}
}

// TestForwarder_NumericSubject covers the strconv.FormatInt fallback
// path when Principal.ID != 0 (services/applications use numeric IDs).
func TestForwarder_NumericSubject(t *testing.T) {
	f := newTestForwarder(t)
	ar := contract.AuthorizedRequest{
		Principal: contract.Principal{
			ID:    42,
			Type:  contract.PrincipalUser,
			Email: "user42@corp.test",
		},
		Permission: "core-access",
		RequestID:  "test-req-numeric",
	}
	tok, err := f.MintForward(context.Background(), ar,
		contract.PurposeResponsesToolCall, contract.AudienceCore)
	if err != nil {
		t.Fatalf("numeric subject mint: %v", err)
	}
	if tok == "" {
		t.Fatalf("expected token, got empty")
	}
	// Compile-time assertion: Forwarder conforms to contract interface.
	var _ contract.DelegationForwarder = (*Forwarder)(nil)
	// Use the unused import in this test file:
	_ = pkgdelegation.Issuer
}
