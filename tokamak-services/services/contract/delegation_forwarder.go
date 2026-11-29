package contract

import "context"

// DelegationForwarder produces a freshly-minted bearer token for an
// outbound call made by the gateway on behalf of an authenticated
// caller. Plan §5.4: handlers must NOT read raw Authorization /
// X-API-Key from the inbound request to forward downstream — they
// request a delegated token from the gateway minter instead.
//
// The interface lives in `contract` so handler packages (which sit on
// what will become the core side) can depend on it without crossing
// the gateway/core import fence. The concrete implementation lives in
// internal/gateway/delegation/.
type DelegationForwarder interface {
	// MintForward returns a token (suitable for use as
	// `Authorization: Bearer <token>`) that the caller can attach
	// to an outbound HTTP call. Purpose and audience must be on the
	// gateway's allowlist for the chosen consumer (see plan §5.4).
	//
	// The returned token is short-lived (default 60s, hard cap 300s).
	// Callers should mint per-request, not cache.
	MintForward(ctx context.Context, ar AuthorizedRequest, purpose, audience string) (string, error)
}

// Outbound purposes — kept here so handler packages reference shared
// constants instead of magic strings.
const (
	PurposeMCPConnectorOutbound = "mcp.connector.outbound"
	PurposeResponsesToolCall    = "responses.tool-call"
	PurposeMediaScan            = "media.scan"
	PurposeImageGenerate        = "image.generate.outbound"
	PurposeChatOutbound         = "chat.outbound"
	PurposeTaskAgentOutbound    = "task-agent.outbound"

	// PurposeCoreAccess is the gateway→core envelope purpose (plan §2.2).
	// Every request the HTTPDispatcher proxies to tokamak-core carries
	// `purpose=core-access` in its delegation JWT. AcceptGatewayJWT on
	// the core engine accepts only purpose ∈ { core-access,
	// mcp.connector.outbound, responses.tool-call } and rejects everything
	// else with 401.
	PurposeCoreAccess = "core-access"

	// PurposeBillingAccess is the gateway→billing envelope purpose. Every
	// request the gateway proxies to tokamak-billing carries
	// `purpose=billing-access`; billing's AcceptGatewayJWT accepts only
	// this purpose and rejects everything else with 401.
	PurposeBillingAccess = "billing-access"
)

// Outbound audiences.
const (
	AudienceMCP    = "tokamak-mcp"
	AudienceMedia  = "tokamak-media"
	AudienceImage  = "tokamak-image"
	AudienceLLMAPI = "tokamak-llm-api"

	// AudienceCore is the cluster-private core service. The gateway
	// HTTPDispatcher uses it on every proxied request; only tokens whose
	// aud claim equals this string are accepted by core's
	// AcceptGatewayJWT middleware.
	AudienceCore = "tokamak-core"

	// AudienceBilling is the cluster-private billing service. The gateway
	// mints it on every /v1/billing/* hop; only tokens whose aud claim
	// equals this string are accepted by billing's AcceptGatewayJWT.
	AudienceBilling = "tokamak-billing"
)
