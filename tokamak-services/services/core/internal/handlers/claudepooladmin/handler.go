// Package claudepooladmin is the platform-admin surface of the Claude Pool:
// per-organization enable/disable with its policy, and credential
// registration. It is mounted under the /v1/admin/organizations/:id family, so
// the gateway's admin.workspace.manage / platform-scope policy already gates it.
//
// Only admins add credentials (decision D3). End users have no pool surface at
// all: the pool is invisible to them by design.
//
// This package must not import infra/inference: it reaches no provider, so it
// needs no entry in the billingroute registry, and the conformance test that
// discovers provider-reaching handler packages stays untouched.
package claudepooladmin

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/responses"
)

// Handler serves the admin routes.
type Handler struct {
	service *claudepool.Service
	audit   *audit.AdminAuditLogger
}

// NewHandler wires the handler. audit may be nil.
func NewHandler(service *claudepool.Service, auditLogger *audit.AdminAuditLogger) *Handler {
	return &Handler{service: service, audit: auditLogger}
}

// ── DTOs ────────────────────────────────────────────────────────────────────

type settingsDTO struct {
	OrganizationID  uint   `json:"organization_id"`
	Enabled         bool   `json:"enabled"`
	CredentialOrder string `json:"credential_order"`
	// PlatformEnabled tells the console whether the switch can be turned on at
	// all; when false the UI explains that the operator has to set the env var.
	PlatformEnabled bool `json:"platform_enabled"`
}

type updateSettingsRequest struct {
	Enabled         *bool  `json:"enabled"`
	CredentialOrder string `json:"credential_order"`
}

type credentialDTO struct {
	ID                 int64      `json:"id"`
	Alias              string     `json:"alias"`
	Shared             bool       `json:"shared"`
	TokenHint          string     `json:"token_hint"`
	TokenType          string     `json:"token_type"`
	Status             string     `json:"status"`
	UserID             *uint      `json:"user_id,omitempty"`
	CreatedBy          uint       `json:"created_by"`
	AccountFingerprint string     `json:"account_fingerprint,omitempty"`
	RateLimitedUntil   *time.Time `json:"rate_limited_until,omitempty"`
	Util5h             *float64   `json:"util_5h,omitempty"`
	Util7d             *float64   `json:"util_7d,omitempty"`
	UtilResetAt        *time.Time `json:"util_reset_at,omitempty"`
	LastUsedAt         *time.Time `json:"last_used_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	// Today is pooled usage attributed to this credential since 00:00 UTC.
	Today *usageDTO `json:"today,omitempty"`
}

type usageDTO struct {
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
	CostUSD  string `json:"cost_usd"`
}

type addCredentialRequest struct {
	Token string `json:"token"`
	Alias string `json:"alias"`
	// UserID optionally names the member whose own requests prefer this token.
	UserID *uint `json:"user_id"`
	// Shared (default true) makes the token usable by every member; false limits
	// it to UserID.
	Shared *bool `json:"shared"`
}

type summaryDTO struct {
	Settings          settingsDTO `json:"settings"`
	ActiveCredentials int         `json:"active_credentials"`
	TotalCredentials  int         `json:"total_credentials"`
	Today             usageDTO    `json:"today"`
}

func (h *Handler) toSettingsDTO(s *claudepool.OrgSettings) settingsDTO {
	return settingsDTO{
		OrganizationID:  s.OrganizationID,
		Enabled:         s.Enabled,
		CredentialOrder: string(s.CredentialOrder),
		PlatformEnabled: h.service.PlatformEnabled(),
	}
}

func toCredentialDTO(c claudepool.Credential, today map[int64]claudepool.UsageSummary) credentialDTO {
	d := credentialDTO{
		ID:                 c.ID,
		Alias:              c.Alias,
		Shared:             c.Shared,
		TokenHint:          c.TokenHint,
		TokenType:          c.TokenType,
		Status:             c.Status,
		UserID:             c.UserID,
		CreatedBy:          c.CreatedBy,
		AccountFingerprint: c.AccountFingerprint,
		RateLimitedUntil:   c.RateLimitedUntil,
		Util5h:             c.Util5h,
		Util7d:             c.Util7d,
		UtilResetAt:        c.UtilResetAt,
		LastUsedAt:         c.LastUsedAt,
		CreatedAt:          c.CreatedAt,
	}
	if u, ok := today[c.ID]; ok {
		d.Today = &usageDTO{Requests: u.Requests, Tokens: u.Tokens, CostUSD: u.CostUSD}
	}
	return d
}

// ── helpers ─────────────────────────────────────────────────────────────────

func parseOrgID(c *gin.Context) (uint, bool) {
	id64, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id64 == 0 {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid organization id", err, "c1a7e2d4-6b3f-4a58-9d0e-2f1a3b4c5d6e"), "invalid organization id")
		return 0, false
	}
	return uint(id64), true
}

func parseCredentialID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("credentialId"), 10, 64)
	if err != nil || id <= 0 {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "invalid credential id", err, "d2b8f3e5-7c40-4b69-8e1f-3a2b4c5d6e7f"), "invalid credential id")
		return 0, false
	}
	return id, true
}

// platformGate answers 404 when the pool is off platform-wide, so the surface
// does not exist on a deployment that never enabled it.
func (h *Handler) platformGate(c *gin.Context) bool {
	if h.service.PlatformEnabled() {
		return true
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error":   "claude_pool_disabled",
		"message": "The Claude Pool is not enabled on this platform (TOKAMAK_CLAUDE_POOL_ENABLED).",
	})
	return false
}

func actorOf(c *gin.Context) (uint, string) {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		return 0, ""
	}
	return uint(ar.Principal.ID), ar.Principal.Email //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
}

func (h *Handler) auditLog(c *gin.Context, action, resourceID string, payload any, status int, err error) {
	if h.audit == nil {
		return
	}
	uid, email := actorOf(c)
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{
		AdminUserID: strconv.FormatUint(uint64(uid), 10),
		AdminEmail:  email,
		Action:      action,
		Resource:    "claude_pool",
		ResourceID:  resourceID,
		Payload:     payload,
		StatusCode:  status,
		IPAddress:   c.ClientIP(),
		UserAgent:   c.Request.UserAgent(),
		Error:       err,
	})
}

// ── routes ──────────────────────────────────────────────────────────────────

// GetSettings — GET /v1/admin/organizations/:id/claude-pool
func (h *Handler) GetSettings(c *gin.Context) {
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	st, err := h.service.Settings(c.Request.Context(), orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to read claude pool settings")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.toSettingsDTO(st)})
}

// UpdateSettings — PUT /v1/admin/organizations/:id/claude-pool
//
// This is the admin's ONE decision surface: on/off plus the policy (which
// clients the pool serves, and whether the pool or the provider key goes
// first). Users never see any of it.
func (h *Handler) UpdateSettings(c *gin.Context) {
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	var req updateSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Enabled == nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "request body must carry enabled, and optionally credential_order", err,
			"e3c9a4f6-8d51-4c7a-9f20-4b3c5d6e7f80"), "invalid request body")
		return
	}
	if *req.Enabled && !h.platformGate(c) {
		return
	}
	actor, _ := actorOf(c)
	st, err := h.service.UpdateSettings(c.Request.Context(), orgID, claudepool.SettingsInput{
		Enabled:         *req.Enabled,
		CredentialOrder: claudepool.CredentialOrder(strings.TrimSpace(req.CredentialOrder)),
	}, actor)
	h.auditLog(c, "claude_pool.settings.update", strconv.FormatUint(uint64(orgID), 10), req, statusOf(err), err)
	if err != nil {
		responses.HandleError(c, err, "failed to update claude pool settings")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.toSettingsDTO(st)})
}

// ListCredentials — GET /v1/admin/organizations/:id/claude-pool/credentials
func (h *Handler) ListCredentials(c *gin.Context) {
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	if !h.platformGate(c) {
		return
	}
	ctx := c.Request.Context()
	rows, err := h.service.ListCredentials(ctx, orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to list claude pool credentials")
		return
	}
	summary, err := h.service.Summary(ctx, orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to summarize claude pool usage")
		return
	}
	out := make([]credentialDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, toCredentialDTO(r, summary.PerCredentialToday))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// AddCredential — POST /v1/admin/organizations/:id/claude-pool/credentials
//
// The token is validated upstream, encrypted and stored. The response never
// carries it — alias, last four characters and status only.
func (h *Handler) AddCredential(c *gin.Context) {
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	if !h.platformGate(c) {
		return
	}
	var req addCredentialRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Token) == "" {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler,
			platformerrors.ErrorTypeValidation, "request body must carry a token", err, "f4d0b5a7-9e62-4d8b-8031-5c4d6e7f8091"), "invalid request body")
		return
	}
	actor, _ := actorOf(c)
	cred, err := h.service.AddCredential(c.Request.Context(), orgID, claudepool.AddCredentialInput{
		Token:  req.Token,
		Alias:  req.Alias,
		UserID: req.UserID,
		Shared: req.Shared,
	}, actor)
	// The audit payload deliberately omits the token.
	h.auditLog(c, "claude_pool.credential.add", strconv.FormatUint(uint64(orgID), 10),
		gin.H{"alias": req.Alias, "user_id": req.UserID, "shared": req.Shared}, statusOf(err), err)
	if err != nil {
		responses.HandleError(c, err, "failed to register claude pool credential")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": toCredentialDTO(*cred, nil)})
}

// SetCredentialStatus — POST /v1/admin/organizations/:id/claude-pool/credentials/:credentialId/{pause,resume,revoke}
func (h *Handler) SetCredentialStatus(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := parseOrgID(c)
		if !ok {
			return
		}
		if !h.platformGate(c) {
			return
		}
		id, ok := parseCredentialID(c)
		if !ok {
			return
		}
		cred, err := h.service.SetCredentialStatus(c.Request.Context(), orgID, id, action)
		h.auditLog(c, "claude_pool.credential."+action, strconv.FormatInt(id, 10), nil, statusOf(err), err)
		if err != nil {
			responses.HandleError(c, err, "failed to update claude pool credential")
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": toCredentialDTO(*cred, nil)})
	}
}

// Summary — GET /v1/admin/organizations/:id/claude-pool/summary
func (h *Handler) Summary(c *gin.Context) {
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	s, err := h.service.Summary(c.Request.Context(), orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to summarize claude pool")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": summaryDTO{
		Settings:          h.toSettingsDTO(&s.Settings),
		ActiveCredentials: s.ActiveCredentials,
		TotalCredentials:  s.TotalCredentials,
		Today:             usageDTO{Requests: s.Today.Requests, Tokens: s.Today.Tokens, CostUSD: s.Today.CostUSD},
	}})
}

func statusOf(err error) int {
	if err != nil {
		return http.StatusBadRequest
	}
	return http.StatusOK
}

// LegacyLaunchAuthStub answers an older CLI's GET /v1/agent-pool/launch-auth
// with 404 and an upgrade hint. It NEVER returns a token: the pool is
// server-side now, and the older CLI treats a 404 as "no pooled credential" and
// offers the router path. Remove once older CLIs have upgraded.
func LegacyLaunchAuthStub(c *gin.Context) {
	c.JSON(http.StatusNotFound, gin.H{
		"error":   "pool_moved_server_side",
		"message": "The Claude Pool is now applied automatically by the Tokamak router. Run `tokamak update` and launch again.",
	})
}
