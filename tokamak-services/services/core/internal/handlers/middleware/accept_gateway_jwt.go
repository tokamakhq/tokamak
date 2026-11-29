// Package middleware holds the auth middleware that runs on core's
// gin engine. Plan §4.6: AcceptGatewayJWT is the ONLY auth middleware
// allowed in internal/core/... — depguard enforces that no other file
// inside internal/core/ imports services/pkg/authz/delegation.
//
// The flow: every inbound request to the core listener carries
// `Authorization: Bearer <gateway-jwt>`. AcceptGatewayJWT verifies the
// Ed25519 signature, audience, purpose, TTL, jti revocation, and
// custom claims, then sets contract.AuthorizedRequest on the gin
// context. Handlers read ar like in monolith mode. No special-casing.
package middleware

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"tokamak/contract"
	"tokamak/contract/agentattr"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/serviceaccount"
)

// AcceptGatewayJWTConfig pins the verifier behaviour at boot. The
// AllowedPurposes list intentionally includes the non-core-access
// purposes (mcp.connector.outbound, responses.tool-call) so connector
// MCPs that already mint their own delegated tokens continue to work
// — handler-level guards (RequireCoreAccessPurpose, see
// internalapi/handler.go) narrow per-prefix when stricter purpose is
// required.
type AcceptGatewayJWTConfig struct {
	AcceptedAudience string
	AllowedPurposes  []string
	PublicKeys       pkgdelegation.KeyResolver
	Revocation       pkgdelegation.RevocationChecker
}

// AcceptGatewayJWT is the gateway → core authentication middleware
// (plan §4.6). Returns a gin.HandlerFunc that:
//
//   - Reads `Authorization: Bearer <token>`. Missing → 401.
//   - Verifies the token against cfg via pkgdelegation.Verify.
//     Any failure → 401 (no 500s leak to clients).
//   - Translates the verified claims into a contract.AuthorizedRequest
//     and stores it on the gin context. Handlers read it via the
//     standard contract.AuthorizedRequestFromContext path; behavior is
//     identical to monolith mode.
//
// Metrics: every outcome (ok | missing | signature | audience |
// purpose | expired | revoked | other) increments a counter via the
// Recorder callback if non-nil. We accept a function rather than a
// concrete Prometheus type so this package stays import-light.
func AcceptGatewayJWT(cfg AcceptGatewayJWTConfig, recorder func(outcome string)) gin.HandlerFunc {
	if cfg.AcceptedAudience == "" {
		cfg.AcceptedAudience = "tokamak-core"
	}
	if len(cfg.AllowedPurposes) == 0 {
		cfg.AllowedPurposes = []string{
			contract.PurposeCoreAccess,
			contract.PurposeMCPConnectorOutbound,
			contract.PurposeResponsesToolCall,
		}
	}
	return func(c *gin.Context) {
		// Public probes and the static swagger surface are exempt:
		// they need to answer without a gateway envelope so
		// healthchecks + ops tools work in any mode. Plan §4.6 scopes
		// the verifier to authenticated routes only.
		switch {
		case c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/integrations/github/webhook":
			c.Next()
			return
		case c.FullPath() == "" && (c.Request.URL.Path == "/healthz" ||
			c.Request.URL.Path == "/readyz" ||
			c.Request.URL.Path == "/healthcheck"):
			c.Next()
			return
		case strings.HasPrefix(c.Request.URL.Path, "/healthz"),
			strings.HasPrefix(c.Request.URL.Path, "/readyz"),
			strings.HasPrefix(c.Request.URL.Path, "/healthcheck"),
			strings.HasPrefix(c.Request.URL.Path, "/api/swagger"),
			isTransitionalServiceOwnedPath(c.Request.URL.Path):
			c.Next()
			return
		}
		// Plan §4.1: child span linked to the inbound traceparent
		// extracted by the shared ExtractTraceparent middleware. With no
		// SDK installed this is a no-op span; with the SDK enabled it
		// surfaces the gateway-jwt verify outcome on the trace.
		ctx, span := otel.Tracer("tokamak-core/accept-gateway-jwt").Start(c.Request.Context(), "AcceptGatewayJWT")
		c.Request = c.Request.WithContext(ctx)
		defer span.End()

		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			record(recorder, "missing")
			span.SetAttributes(attribute.String("gateway.jwt.outcome", "missing"))
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		token = strings.TrimSpace(token)
		if token == "" {
			record(recorder, "missing")
			span.SetAttributes(attribute.String("gateway.jwt.outcome", "missing"))
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{
			AcceptedAudience: cfg.AcceptedAudience,
			AllowedPurposes:  cfg.AllowedPurposes,
			PublicKeys:       cfg.PublicKeys,
			Revocation:       cfg.Revocation,
		})
		if err != nil {
			outcome := classify(err)
			record(recorder, outcome)
			span.SetAttributes(attribute.String("gateway.jwt.outcome", outcome))
			log.Debug().Err(err).Str("outcome", outcome).Msg("[accept-gateway-jwt] reject")
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		if claims.TokamakMCPGrant != nil && c.Request.URL.Path != insightsaccess.Endpoint {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		ar := buildAR(claims)
		ar.DelegatedToken = token
		contract.SetAuthorizedRequest(c, ar)
		record(recorder, "ok")
		span.SetAttributes(
			attribute.String("gateway.jwt.outcome", "ok"),
			attribute.String("principal.type", string(ar.Principal.Type)),
			attribute.Int64("principal.organization_id", ar.Principal.OrgID),
		)
		c.Next()
	}
}

// isTransitionalServiceOwnedPath returns true for paths whose inbound
// auth is NOT a gateway-minted delegation JWT and must therefore bypass
// AcceptGatewayJWT entirely. Two narrow categories:
//
//   - Auth service surfaces (/api/auth, /auth, /v1/me/identity) — these
//     transit Core only when the gateway proxies them; the auth service
//     owns the credential check and emits Set-Cookie/identity payloads
//     that this verifier must not 401.
//   - OTLP telemetry ingest, authenticated by its own API-key middleware
//     (see below).
func isTransitionalServiceOwnedPath(path string) bool {
	switch {
	case strings.HasPrefix(path, "/api/auth"),
		strings.HasPrefix(path, "/auth"),
		path == "/v1/me/identity":
		return true
	}
	// OTLP telemetry ingest: the runner sends an X-API-Key that the
	// dedicated OTLPAPIKey middleware (registered alongside the route)
	// validates. AcceptGatewayJWT must not reject these — the gateway
	// forwards them unminted via isOTLPIngestPath. Pattern:
	// /v1/metrics/<taskId>/v1/{logs,metrics} and
	// /v1/telemetry/users/<userId>/v1/{logs,metrics}.
	if strings.HasSuffix(path, "/v1/logs") || strings.HasSuffix(path, "/v1/metrics") {
		if strings.HasPrefix(path, "/v1/metrics/") || strings.HasPrefix(path, "/v1/telemetry/users/") {
			return true
		}
	}
	return false
}

func record(f func(string), outcome string) {
	if f != nil {
		f(outcome)
	}
}

// classify maps a delegation.Verify error to a short metric tag. The
// tags match plan §4.6 ("ok | expired | aud | purpose | signature |
// missing") plus the explicit revocation/unknownKey buckets.
func classify(err error) string {
	if errors.Is(err, pkgdelegation.ErrAudienceMismatch) {
		return "audience"
	}
	if errors.Is(err, pkgdelegation.ErrPurposeNotAllowed) {
		return "purpose"
	}
	if errors.Is(err, pkgdelegation.ErrExpired) || errors.Is(err, pkgdelegation.ErrTTLTooLong) || errors.Is(err, pkgdelegation.ErrNotYetValid) {
		return "expired"
	}
	if errors.Is(err, pkgdelegation.ErrSignatureInvalid) {
		return "signature"
	}
	if errors.Is(err, pkgdelegation.ErrUnknownKey) {
		return "unknown_key"
	}
	if errors.Is(err, pkgdelegation.ErrJTIRevoked) {
		return "revoked"
	}
	if errors.Is(err, pkgdelegation.ErrRevocationUnavailable) {
		return "revocation_unavailable"
	}
	if errors.Is(err, pkgdelegation.ErrMissingClaim) || errors.Is(err, pkgdelegation.ErrMalformed) || errors.Is(err, pkgdelegation.ErrIssuerMismatch) {
		return "claims"
	}
	return "other"
}

// buildAR projects a verified Claims set onto contract.AuthorizedRequest.
// Numeric Subject parses back to int64 best-effort; non-numeric
// subjects (e.g. service principals identified by name) leave
// Principal.ID = 0 and surface the raw value on Principal.Subject.
func buildAR(claims *pkgdelegation.Claims) contract.AuthorizedRequest {
	id := int64(0)
	if claims.Subject != "" {
		if parsed, err := strconv.ParseInt(claims.Subject, 10, 64); err == nil {
			id = parsed
		}
	}
	permission := ""
	if len(claims.TokamakDelegationPermissions) > 0 {
		permission = claims.TokamakDelegationPermissions[0]
	}
	// When the dispatcher mints a core-access token it sets
	// permissions=[core-access] AND purpose=core-access. The handler-
	// level RequireCoreAccessPurpose guard reads AR.Permission, so we
	// surface the verified purpose there for the /v1/internal/* gate.
	if permission == "" {
		permission = claims.TokamakDelegationPurpose
	}
	orgID := claims.PrincipalOrganizationID()
	if orgID == 0 {
		orgID = claims.TokamakScopeOrganizationID
	}
	// The canonical api_keys id travels only on api_key principals (the
	// minter refuses any other combination). Guard here too so a
	// hand-crafted-but-validly-signed token cannot attach a key id — and
	// therefore future per-key spend attribution — to a session request.
	apiKeyID := ""
	keyClass := contract.KeyClassUnset
	agentType, agentID := "", ""
	agentRevision := int64(0)
	serviceAccountID := ""
	captureCap := ""
	serviceAccountName := ""
	if contract.PrincipalType(claims.TokamakPrincipalType) == contract.PrincipalAPIKey {
		serviceAccountID = strings.TrimSpace(claims.TokamakPrincipalServiceAccountID)
		// The agent's capture ceiling belongs to the agent: it is read only
		// with the agent id beside it, so a person's token cannot carry one.
		if serviceAccountID != "" {
			captureCap = strings.TrimSpace(claims.TokamakPrincipalCaptureCap)
			// Its display name likewise, and only in the shape auth issues:
			// it becomes the label on the agent's usage.
			if name := strings.TrimSpace(claims.TokamakPrincipalServiceAccountName); serviceaccount.ValidName(name) {
				serviceAccountName = name
			}
		}
		apiKeyID = strings.TrimSpace(claims.TokamakPrincipalAPIKeyID)
		// Same guard, same reason: the minter refuses to sign a class on a
		// non-api_key principal, and re-checking here means a
		// hand-crafted-but-validly-signed token cannot attach one either.
		// KeyClassUnset must never be read as "management" — during a rolling
		// deploy an api_key principal legitimately arrives without a class.
		keyClass = contract.KeyClass(strings.ToLower(strings.TrimSpace(claims.TokamakPrincipalCredentialClass)))
		// The agent classification rides only on api_key principals as well:
		// a session token must not be able to attribute its traffic to an
		// agent. The triple is carried whole or not at all — a malformed
		// identity, or one without the positive revision every assignment has,
		// is dropped rather than persisted, so the token_usage shape CHECK
		// (identity, its own type and a positive revision, together) can never
		// meet a half-stamped row from this path.
		if id := strings.TrimSpace(claims.TokamakPrincipalAgentID); agentattr.ValidIdentity(id) && claims.TokamakPrincipalAgentRevision > 0 {
			agentID = id
			agentType = string(agentattr.TypeOfIdentity(id))
			agentRevision = claims.TokamakPrincipalAgentRevision
		}
	}
	// The billing subject is NOT restricted to api_key principals: a session
	// bearer has a payer too (their active org). It is also NOT defaulted from
	// orgID — contract BS-3 forbids money from keying on either numeric org
	// id, and PB-8 keeps the two claims independent, so an absent subject must
	// stay absent and let the billing gate fail closed (PB-9).
	return contract.AuthorizedRequest{
		Principal: contract.Principal{
			MCPGrant:           claims.TokamakMCPGrant,
			ID:                 id,
			OrgID:              orgID,
			Type:               contract.PrincipalType(claims.TokamakPrincipalType),
			Email:              claims.TokamakPrincipalEmail,
			EmailVerified:      claims.TokamakEmailVerified && claims.TokamakPrincipalType == pkgdelegation.PrincipalUser,
			OnboardingEligible: claims.TokamakOnboardingEligible && claims.TokamakPrincipalType == pkgdelegation.PrincipalUser,
			Subject:            claims.Subject,
			APIKeyID:           apiKeyID,
			TeamID:             claims.TokamakPrincipalTeamID,
			// A2b: the credential's class and the billing subject it is bound to.
			KeyClass:         keyClass,
			BillingSubjectID: strings.TrimSpace(claims.TokamakBillingSubjectID),
			AgentType:        agentType,
			AgentID:          agentID,
			AgentRevision:    agentRevision,
			ServiceAccountID: serviceAccountID,
			CaptureCap:       captureCap,
			// The agent's name: a label only.
			ServiceAccountName: serviceAccountName,
		},
		Scope: contract.ScopeRef{
			Kind: contract.ScopeKind(claims.TokamakScopeKind),
			ID:   claims.TokamakScopeID,
		},
		Permission:      permission,
		SnapshotVersion: claims.TokamakSnapshotVersion,
		RequestID:       claims.TokamakRequestID,
	}
}
