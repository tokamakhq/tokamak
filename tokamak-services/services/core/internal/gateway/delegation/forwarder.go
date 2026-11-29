package delegation

import (
	"context"
	"fmt"
	"strconv"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// Forwarder satisfies contract.DelegationForwarder. Wraps the Minter
// + an audience/purpose allowlist so handlers only need to know which
// outbound call they're about to make.
type Forwarder struct {
	minter *Minter

	// allowedAudiences is the closed set every MintForward call must
	// match. Defends against accidental mis-routing.
	allowedAudiences map[string]struct{}

	// allowedPurposesByAudience maps audience → permitted purposes.
	// A token's purpose must appear in the audience's set.
	allowedPurposesByAudience map[string]map[string]struct{}
}

// NewForwarder builds a Forwarder around the given Minter and applies
// the default audience+purpose allowlist that mirrors plan §5.4.
//
// Production deployments may extend the allowlist by calling Allow
// before serving traffic; once the gateway is running the lists are
// frozen.
func NewForwarder(minter *Minter) *Forwarder {
	f := &Forwarder{
		minter:                    minter,
		allowedAudiences:          map[string]struct{}{},
		allowedPurposesByAudience: map[string]map[string]struct{}{},
	}
	f.Allow(contract.AudienceMCP, contract.PurposeMCPConnectorOutbound)
	f.Allow(contract.AudienceMCP, contract.PurposeResponsesToolCall)
	f.Allow(contract.AudienceMedia, contract.PurposeMediaScan)
	f.Allow(contract.AudienceImage, contract.PurposeImageGenerate)
	f.Allow(contract.AudienceLLMAPI, contract.PurposeChatOutbound)
	f.Allow(contract.AudienceLLMAPI, contract.PurposeResponsesToolCall)
	f.Allow(contract.AudienceLLMAPI, contract.PurposeTaskAgentOutbound)
	// In the current deployment /v1/mcp is hosted on the core engine
	// (no separate tokamak-mcp service yet), so AcceptGatewayJWT on the
	// inbound chain verifies aud=tokamak-core. Tokens minted for the
	// `responses.tool-call` flow must therefore also be accepted with
	// audience=tokamak-core, otherwise the loopback tool call hits 401
	// on every tool invocation.
	f.Allow(contract.AudienceCore, contract.PurposeResponsesToolCall)
	f.Allow(contract.AudienceCore, contract.PurposeMCPConnectorOutbound)
	return f
}

// Allow registers an (audience, purpose) tuple as a legitimate
// delegated-token target. Called from gateway startup; not safe to
// call concurrently with MintForward.
func (f *Forwarder) Allow(audience, purpose string) {
	if audience == "" || purpose == "" {
		return
	}
	f.allowedAudiences[audience] = struct{}{}
	if _, ok := f.allowedPurposesByAudience[audience]; !ok {
		f.allowedPurposesByAudience[audience] = map[string]struct{}{}
	}
	f.allowedPurposesByAudience[audience][purpose] = struct{}{}
}

// MintForward implements contract.DelegationForwarder.
func (f *Forwarder) MintForward(_ context.Context, ar contract.AuthorizedRequest, purpose, audience string) (string, error) {
	if f == nil || f.minter == nil {
		return "", fmt.Errorf("delegation.Forwarder: minter unavailable")
	}
	if _, ok := f.allowedAudiences[audience]; !ok {
		return "", fmt.Errorf("delegation.Forwarder: audience %q not on allowlist", audience)
	}
	if _, ok := f.allowedPurposesByAudience[audience][purpose]; !ok {
		return "", fmt.Errorf("delegation.Forwarder: purpose %q not allowed for audience %q", purpose, audience)
	}

	// Fall back to the JWT subject when the numeric id isn't populated
	// yet (gateway middleware may set Subject before the user-row
	// lookup runs).
	subject := strconv.FormatInt(ar.Principal.ID, 10)
	if ar.Principal.ID == 0 {
		subject = ar.Principal.Subject
	}
	if subject == "" {
		return "", fmt.Errorf("delegation.Forwarder: subject required to mint token")
	}

	return f.minter.Mint(MintRequest{
		Subject: subject,
		Type:    pkgdelegation.PrincipalType(ar.Principal.Type),
		Email:   ar.Principal.Email,
		OrgID:   ar.Principal.OrgID,
		// The credential's container travels with the credential. Dropping it
		// here silently re-scoped a re-minted hop to "no team", so usage
		// attributed downstream lost the team dimension the inbound token
		// carried — invisibly, because a zero TeamID is also what a
		// legitimately team-less credential looks like.
		PrincipalTeamID: ar.Principal.TeamID,
		Audience:        audience,
		Purpose:         purpose,
		Permissions:     []string{ar.Permission},
		Snapshot:        ar.SnapshotVersion,
		RequestID:       ar.RequestID,
	})
}

// Compile-time conformance check.
var _ contract.DelegationForwarder = (*Forwarder)(nil)
