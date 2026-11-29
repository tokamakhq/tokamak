package delegation

import (
	"testing"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// The agent classification rides only on api_key principals: minted when auth
// reported one, omitted entirely for an unassigned key, and refused outright
// on any other principal type.
func TestMintCarriesAgentAttributionForAPIKeys(t *testing.T) {
	m := newTestMinter(t)
	req := baseReq()
	req.Type = pkgdelegation.PrincipalAPIKey
	req.APIKeyID = "11111111-1111-1111-1111-111111111111"
	req.AgentType = "custom"
	req.AgentID = " custom:0123456789abcdef "
	req.AgentRevision = 4
	signed, err := m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	claims := parseUnsignedClaims(t, signed)
	if claims.TokamakPrincipalAgentType != "custom" || claims.TokamakPrincipalAgentID != "custom:0123456789abcdef" || claims.TokamakPrincipalAgentRevision != 4 {
		t.Fatalf("agent claims not minted: type=%q id=%q rev=%d",
			claims.TokamakPrincipalAgentType, claims.TokamakPrincipalAgentID, claims.TokamakPrincipalAgentRevision)
	}

	// Unassigned key: the claims are absent, never defaulted.
	req.AgentType, req.AgentID, req.AgentRevision = "", "", 0
	signed, err = m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	claims = parseUnsignedClaims(t, signed)
	if claims.TokamakPrincipalAgentType != "" || claims.TokamakPrincipalAgentID != "" || claims.TokamakPrincipalAgentRevision != 0 {
		t.Fatalf("unassigned key must mint no agent claims: %+v", claims)
	}
}

func TestMintRefusesAgentAttributionOnNonAPIKeyPrincipals(t *testing.T) {
	m := newTestMinter(t)
	for name, mutate := range map[string]func(*MintRequest){
		"user with agent id":        func(r *MintRequest) { r.Type = pkgdelegation.PrincipalUser; r.AgentID = "codex" },
		"user with agent type":      func(r *MintRequest) { r.Type = pkgdelegation.PrincipalUser; r.AgentType = "codex" },
		"service with agent rev":    func(r *MintRequest) { r.Type = pkgdelegation.PrincipalService; r.AgentRevision = 2 },
		"user with only whitespace": func(r *MintRequest) { r.Type = pkgdelegation.PrincipalUser; r.AgentID = "  " },
	} {
		req := baseReq()
		mutate(&req)
		_, err := m.Mint(req)
		if name == "user with only whitespace" {
			if err != nil {
				t.Fatalf("%s: whitespace is empty, must mint: %v", name, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s: expected refusal", name)
		}
	}
}

// The minter validates the agent claim's shape itself: a caller that skipped
// server.go's agentAttribution() cannot get a malformed or inconsistent
// classification signed.
func TestMintRefusesMalformedAgentAttribution(t *testing.T) {
	m := newTestMinter(t)
	for name, mutate := range map[string]func(*MintRequest){
		"malformed identity":     func(r *MintRequest) { r.AgentType = "custom"; r.AgentID = "custom:zz"; r.AgentRevision = 1 },
		"unknown type":           func(r *MintRequest) { r.AgentType = "gpt"; r.AgentID = "gpt"; r.AgentRevision = 1 },
		"type disagrees with id": func(r *MintRequest) { r.AgentType = "codex"; r.AgentID = "claude_code"; r.AgentRevision = 1 },
		"custom label as type":   func(r *MintRequest) { r.AgentType = "custom"; r.AgentID = "codex"; r.AgentRevision = 1 },
		"revision zero":          func(r *MintRequest) { r.AgentType = "codex"; r.AgentID = "codex"; r.AgentRevision = 0 },
		"revision negative":      func(r *MintRequest) { r.AgentType = "codex"; r.AgentID = "codex"; r.AgentRevision = -1 },
		"type without identity":  func(r *MintRequest) { r.AgentType = "codex" },
		"revision without id":    func(r *MintRequest) { r.AgentRevision = 3 },
	} {
		req := baseReq()
		req.Type = pkgdelegation.PrincipalAPIKey
		req.APIKeyID = "11111111-1111-1111-1111-111111111111"
		mutate(&req)
		if _, err := m.Mint(req); err == nil {
			t.Fatalf("%s: expected refusal", name)
		}
	}
	// The well-formed built-in shape still mints.
	req := baseReq()
	req.Type = pkgdelegation.PrincipalAPIKey
	req.APIKeyID = "11111111-1111-1111-1111-111111111111"
	req.AgentType, req.AgentID, req.AgentRevision = "claude_code", "claude_code", 1
	if _, err := m.Mint(req); err != nil {
		t.Fatalf("well-formed built-in attribution must mint: %v", err)
	}
}
