package delegation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// TestPrincipalTeamClaimIsDistinctFromRequestScope pins the difference the
// tenancy plan depends on: the CREDENTIAL's container versus a REQUEST-derived
// team id.
//
// tokamak.scope.parent_team_id is resolved from the path, body and query, all
// of which are caller-controlled. tokamak.principal.team_id is derived from the
// authenticated key. Only the second may be trusted for usage attribution or
// budget — which is why the gateway strips X-Tokamak-Team-ID on the way in.
//
// They are minted from separate request fields, so a caller cannot make one
// masquerade as the other.
func TestPrincipalTeamClaimIsDistinctFromRequestScope(t *testing.T) {
	claims, err := mintAndVerify(t, func(req *MintRequest) {
		req.PrincipalTeamID = 20   // the credential's container
		req.ScopeParentTeamID = 99 // what the request nominated
	}, nil)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.TokamakPrincipalTeamID != 20 {
		t.Errorf("principal team = %d, want 20 (the credential's container)",
			claims.TokamakPrincipalTeamID)
	}
	if claims.TokamakScopeParentTeamID != 99 {
		t.Errorf("scope parent team = %d, want 99 (the request's subject)",
			claims.TokamakScopeParentTeamID)
	}
	if claims.TokamakPrincipalTeamID == claims.TokamakScopeParentTeamID {
		t.Error("the two team claims must not collapse into one another")
	}
}

// TestPrincipalTeamClaimOmittedWhenZero keeps session callers and pre-existing
// tokens working: a personal key with no default team, and any token minted
// before this claim existed, carry no team and must not read as team 0.
func TestPrincipalTeamClaimOmittedWhenZero(t *testing.T) {
	claims, err := mintAndVerify(t, func(req *MintRequest) {
		req.PrincipalTeamID = 0
	}, nil)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.TokamakPrincipalTeamID != 0 {
		t.Errorf("principal team = %d, want 0 when unset", claims.TokamakPrincipalTeamID)
	}
}

// TestForwarderPreservesPrincipalTeam pins the claim across the RE-MINT hop.
//
// The claim being mintable is not the same as it surviving. Core verifies an
// inbound delegation token, projects it onto an AuthorizedRequest, and mints a
// FRESH token to forward onward; a field the minter supports but MintForward
// never sets is dropped there, silently. Silently because a zero TeamID is
// also what a legitimately team-less credential looks like — nothing errors,
// usage downstream just stops carrying the team.
func TestForwarderPreservesPrincipalTeam(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	const kid = "kid-forward"
	minter, err := NewMinter(kid, priv)
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}

	tok, err := NewForwarder(minter).MintForward(context.Background(),
		contract.AuthorizedRequest{
			Principal: contract.Principal{
				ID:     7,
				Type:   "user",
				Email:  "alice@example.com",
				OrgID:  3,
				TeamID: 20,
			},
			Permission: "chat.send",
			RequestID:  "req-forward",
		},
		contract.PurposeChatOutbound, contract.AudienceLLMAPI)
	if err != nil {
		t.Fatalf("MintForward: %v", err)
	}

	claims, err := pkgdelegation.Verify(tok, pkgdelegation.VerifyOptions{
		AcceptedAudience: contract.AudienceLLMAPI,
		AllowedPurposes:  []string{contract.PurposeChatOutbound},
		PublicKeys:       NewJWKS(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       NewMemoryRevocation(),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.TokamakPrincipalTeamID != 20 {
		t.Errorf("principal team after re-mint = %d, want 20 — the container was dropped on the forward hop",
			claims.TokamakPrincipalTeamID)
	}
}
