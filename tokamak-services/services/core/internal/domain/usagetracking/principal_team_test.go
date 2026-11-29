package usagetracking

import (
	"context"
	"testing"

	"tokamak/contract"
)

// TestPrincipalTeamID pins that usage attribution reads the CREDENTIAL's
// container and nothing else.
//
// The plan's rule, which both OpenRouter and Anthropic follow: attribution is
// resolved at admission and written onto the fact row, never reconstructed by
// joining membership tables. A user in two teams has no determinate team for a
// past request, and no join can invent one.
func TestPrincipalTeamID(t *testing.T) {
	withPrincipal := func(p contract.Principal, scope contract.ScopeRef) context.Context {
		return contract.ContextWithAuthorizedRequest(context.Background(),
			contract.AuthorizedRequest{Principal: p, Scope: scope})
	}

	t.Run("returns the credential's container", func(t *testing.T) {
		ctx := withPrincipal(contract.Principal{ID: 1, OrgID: 7, TeamID: 20}, contract.ScopeRef{})
		got := PrincipalTeamID(ctx)
		if got == nil || *got != 20 {
			t.Fatalf("team = %v, want 20", got)
		}
	})

	t.Run("ignores a request-derived team scope", func(t *testing.T) {
		// The request says team 99; the credential says nothing. Usage must
		// NOT be attributed to 99 — that value originates in caller-controlled
		// input (path, body, query), which is why the gateway strips
		// X-Tokamak-Team-ID and why this reads the principal instead.
		ctx := withPrincipal(
			contract.Principal{ID: 1, OrgID: 7},
			contract.ScopeRef{Kind: contract.ScopeTeam, ID: 99},
		)
		if got := PrincipalTeamID(ctx); got != nil {
			t.Fatalf("team = %v, want nil; a request-derived scope must not attribute spend", got)
		}
	})

	t.Run("nil when there is no container", func(t *testing.T) {
		// A personal key with no default team, or a session caller. NULL is
		// recorded and read as "unattributed" rather than guessed at.
		ctx := withPrincipal(contract.Principal{ID: 1, OrgID: 7}, contract.ScopeRef{})
		if got := PrincipalTeamID(ctx); got != nil {
			t.Fatalf("team = %v, want nil", got)
		}
	})

	t.Run("nil without an authorized request", func(t *testing.T) {
		if got := PrincipalTeamID(context.Background()); got != nil {
			t.Fatalf("team = %v, want nil", got)
		}
	})
}
