// Package internalapi exposes the cluster-private /v1/internal/* surface
// that tokamak-gateway uses to resolve auth state, look up principals,
// rotate sessions, and trigger maintenance jobs without ever touching
// the Postgres credentials. Plan §4.5.
//
// Every endpoint here is reachable only when AcceptGatewayJWT (step
// 1.4) has populated contract.AuthorizedRequest from a delegation JWT
// whose purpose claim is "core-access". Handler-level middleware
// (RequireCoreAccessPurpose) re-asserts that constraint as defense in
// depth: a future code change that loosens AcceptGatewayJWT's purpose
// allowlist cannot accidentally expose /v1/internal/* to MCP-connector
// tokens.
package internalapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/domain/domainmapping"
	"tokamak/core/internal/domain/user"
)

// RefreshTokenSweeper is the narrow contract /v1/internal/sessions
// endpoints need on the gateway-owned refresh-token store. The concrete
// implementation lives in internal/infrastructure/auth; the interface
// is declared here so internal/core/ never imports
// internal/infrastructure/auth (depguard fence, plan §6.2).
type RefreshTokenSweeper interface {
	Validate(ctx context.Context, tokenHash string) (uint, error)
	Revoke(ctx context.Context, tokenHash string) error
	CleanExpired(ctx context.Context) error
}

// Handler holds the dependencies used by /v1/internal/* endpoints. Wire
// constructs one at boot via NewHandler; every method takes a gin
// context, reads inputs, and returns 4xx + a typed JSON error on
// failure or 200 + a result struct on success.
type Handler struct {
	apiKeyRepo        apikey.Repository
	userRepo          user.Repository
	users             *user.Service
	domains           *domainmapping.Service
	refreshTokenStore RefreshTokenSweeper
	runtimeConfig     *adminconfig.Service
}

// NewHandler builds the handler with its collaborators. All of these
// already exist in the wire graph; this constructor only collects them
// behind one struct so the route file stays terse.
func NewHandler(
	apiKeyRepo apikey.Repository,
	userRepo user.Repository,
	users *user.Service,
	domains *domainmapping.Service,
	refreshTokenStore RefreshTokenSweeper,
	runtimeConfig *adminconfig.Service,
) *Handler {
	return &Handler{
		apiKeyRepo:        apiKeyRepo,
		userRepo:          userRepo,
		users:             users,
		domains:           domains,
		refreshTokenStore: refreshTokenStore,
		runtimeConfig:     runtimeConfig,
	}
}

// errorBody is the consistent shape this package returns on failure.
type errorBody struct {
	Error string `json:"error"`
}

func writeError(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, errorBody{Error: msg})
}

// RequireCoreAccessPurpose rejects any request whose delegation JWT
// purpose isn't "core-access". This is the per-prefix guard plan §4.5
// calls out for /v1/internal/*. AcceptGatewayJWT may legitimately
// accept other purposes (mcp.connector.outbound, responses.tool-call)
// on other routes; this layer narrows the window further.
//
// The HTTPDispatcher mints core-access tokens carrying
// permissions=["core-access"] (or the route's explicit permission when
// AR.Permission is set). Either case is acceptable here as long as
// the verified purpose claim was core-access — the middleware reads
// it from the contract.AuthorizedRequest the AcceptGatewayJWT
// middleware populated upstream.
func RequireCoreAccessPurpose() gin.HandlerFunc {
	return func(c *gin.Context) {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok {
			writeError(c, http.StatusUnauthorized, "authorization required")
			return
		}
		// AcceptGatewayJWT stores the verified purpose on AR.Permission
		// when the token's only permission is a recognised purpose
		// (plan §4.6 invariant). MCP / tool-call tokens use other
		// purposes; the dispatcher minted ours with core-access.
		if !slices.Contains([]string{contract.PurposeCoreAccess}, ar.Permission) {
			writeError(c, http.StatusForbidden, "purpose=core-access required for /v1/internal/* endpoints")
			return
		}
		c.Next()
	}
}

// --- POST /v1/internal/principals/api-key ---

type apiKeyLookupRequest struct {
	Hash string `json:"hash" binding:"required"`
}

type principalResponse struct {
	PrincipalID int64                  `json:"principal_id"`
	Type        contract.PrincipalType `json:"type"`
	OrgID       int64                  `json:"org_id"`
	Email       string                 `json:"email,omitempty"`
	Scopes      []string               `json:"scopes,omitempty"`
	TTLSeconds  int64                  `json:"ttl_seconds,omitempty"`
}

// LookupAPIKey resolves an sk_* token's sha256 hash to its principal
// record. Gateway calls this on every API-key inbound it can't satisfy
// from its Redis cache. Plan §4.5.
func (h *Handler) LookupAPIKey(c *gin.Context) {
	var req apiKeyLookupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	hash := strings.TrimSpace(req.Hash)
	if !isHexSHA256(hash) {
		writeError(c, http.StatusBadRequest, "hash must be a 64-char lowercase hex sha256")
		return
	}
	key, err := h.apiKeyRepo.FindByHash(c.Request.Context(), hash)
	if err != nil || key == nil {
		writeError(c, http.StatusNotFound, "api key not found")
		return
	}
	ttl := int64(0)
	if !key.ExpiresAt.IsZero() {
		ttl = int64(time.Until(key.ExpiresAt).Seconds())
		if ttl < 0 {
			ttl = 0
		}
	}
	c.JSON(http.StatusOK, principalResponse{
		PrincipalID: int64(key.UserID), //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		Type:        contract.PrincipalAPIKey,
		OrgID:       0,
		TTLSeconds:  ttl,
	})
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// --- GET /v1/internal/principals/by-subject/:sub ---

// BySubject resolves a JWT sub claim to the internal user. The
// (issuer, subject) pair uniquely identifies a row in users; gateway
// supplies the sub it just verified against the JWT.
//
// Plan §4.5. The issuer is sourced from the JWT_ISSUER env so this
// matches the path the existing AuthMiddleware uses to look up users.
// We accept the sub as a query param ?issuer= override for unusual
// cases (Keycloak realm migrations), defaulting to the configured
// issuer.
func (h *Handler) BySubject(c *gin.Context) {
	sub := strings.TrimSpace(c.Param("sub"))
	if sub == "" {
		writeError(c, http.StatusBadRequest, "sub required")
		return
	}
	issuer := strings.TrimSpace(c.Query("issuer"))
	if issuer == "" {
		issuer = "tokamak"
	}
	u, err := h.userRepo.FindByIssuerAndSubject(c.Request.Context(), issuer, sub)
	if err != nil || u == nil {
		writeError(c, http.StatusNotFound, "user not found for subject")
		return
	}
	email := ""
	if u.Email != nil {
		email = *u.Email
	}
	c.JSON(http.StatusOK, principalResponse{
		PrincipalID: int64(u.ID), //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		Type:        contract.PrincipalUser,
		Email:       email,
	})
}

// The /v1/internal/principals/:principalId/access-snapshot endpoint is
// gone: the gateway authorizes via the auth service's permission
// snapshot, so core no longer serves RBAC snapshots.

// --- POST /v1/internal/sessions/rotate ---

type rotateRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

type rotateResponse struct {
	UserID int64 `json:"user_id"`
}

// SessionsRotate hashes + validates the inbound refresh token and
// revokes the old hash. Gateway then mints a new pair using its own
// JWT issuer. We do not return new tokens here because the gateway is
// the sole issuer in the split topology (plan §2.2 keeps JWT signing
// in gateway). Plan §4.5.
func (h *Handler) SessionsRotate(c *gin.Context) {
	var req rotateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(req.RefreshToken) == "" {
		writeError(c, http.StatusBadRequest, "refresh_token required")
		return
	}
	if h.refreshTokenStore == nil {
		writeError(c, http.StatusInternalServerError, "refresh token store unavailable")
		return
	}
	hash := sha256Hex(req.RefreshToken)
	userID, err := h.refreshTokenStore.Validate(c.Request.Context(), hash)
	if err != nil {
		writeError(c, http.StatusUnauthorized, "refresh token invalid or revoked")
		return
	}
	if err := h.refreshTokenStore.Revoke(c.Request.Context(), hash); err != nil {
		writeError(c, http.StatusInternalServerError, "revoke failed")
		return
	}
	c.JSON(http.StatusOK, rotateResponse{UserID: int64(userID)}) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// --- GET /v1/internal/domain-mappings/:domain ---

type domainMappingResponse struct {
	SourceDomain string   `json:"source_domain"`
	MappedTo     []string `json:"mapped_to"`
}

// DomainMapping returns the set of target domains the requested source
// is mapped to. Gateway uses this on first-login for org auto-
// enrollment when the user's email domain is aliased to a tenant
// domain. Plan §4.5.
func (h *Handler) DomainMapping(c *gin.Context) {
	domain := strings.TrimSpace(c.Param("domain"))
	if domain == "" {
		writeError(c, http.StatusBadRequest, "domain required")
		return
	}
	mapped, err := h.domains.FindMappedDomains(c.Request.Context(), domain)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "domain lookup failed")
		return
	}
	if mapped == nil {
		mapped = []string{}
	}
	c.JSON(http.StatusOK, domainMappingResponse{
		SourceDomain: domain,
		MappedTo:     mapped,
	})
}

// --- POST /v1/internal/sessions/sweep ---

type sweepResponse struct {
	Status string `json:"status"`
}

// SessionsSweep deletes refresh tokens whose expires_at has passed.
// Idempotent (DELETE WHERE expired). Called by gateway's
// refresh-token reaper job (step 1.5). Plan §4.7.
func (h *Handler) SessionsSweep(c *gin.Context) {
	if h.refreshTokenStore == nil {
		writeError(c, http.StatusInternalServerError, "refresh token store unavailable")
		return
	}
	if err := h.refreshTokenStore.CleanExpired(c.Request.Context()); err != nil {
		writeError(c, http.StatusInternalServerError, "sweep failed")
		return
	}
	c.JSON(http.StatusOK, sweepResponse{Status: "ok"})
}
