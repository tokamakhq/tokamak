// Package orgsso is the organization-admin surface of enterprise single
// sign-on (/v1/admin/active-org/sso). Auth owns the connection and its
// Keycloak identity provider; this handler decides who may change it and
// which domains it may claim — only domains the organization has verified by
// DNS (domain/orgdomain). Auth's answers, including its error codes, are
// passed through unchanged.
package orgsso

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/orgdomain"
)

// Auth is the connection store in auth (infra/auth.SSOClient).
type Auth interface {
	Configured() bool
	Do(ctx context.Context, method string, organizationID uint, suffix string, payload any) (int, []byte, error)
}

// Domains answers which domains the organization holds (domain/orgdomain)
// and serializes an SSO save with domain removal and revocation.
type Domains interface {
	List(ctx context.Context, organizationID uint) ([]orgdomain.Domain, error)
	WithDomainLock(ctx context.Context, organizationID uint, fn func(ctx context.Context) error) error
}

// Eligibility refuses personal and archived organizations.
type Eligibility interface {
	DomainClaimEligible(ctx context.Context, organizationID uint) (bool, error)
}

// Handler serves the SSO routes.
type Handler struct {
	auth     Auth
	domains  Domains
	eligible Eligibility
	audit    *audit.AdminAuditLogger
}

// NewHandler wires the handler; audit may be nil.
func NewHandler(auth Auth, domains Domains, eligible Eligibility, auditLogger *audit.AdminAuditLogger) *Handler {
	return &Handler{auth: auth, domains: domains, eligible: eligible, audit: auditLogger}
}

type connectionRequest struct {
	Protocol     string   `json:"protocol"`
	DisplayName  string   `json:"display_name"`
	MetadataURL  string   `json:"metadata_url"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Domains      []string `json:"domains"`
	Enabled      *bool    `json:"enabled"`
	Enforced     bool     `json:"enforced"`
}

func principal(c *gin.Context) (orgID, userID uint, email string) {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		if ar.Principal.OrgID > 0 {
			orgID = uint(ar.Principal.OrgID)
		}
		if ar.Principal.ID > 0 {
			userID = uint(ar.Principal.ID)
		}
		email = ar.Principal.Email
	}
	return orgID, userID, email
}

func (h *Handler) log(c *gin.Context, action string, orgID uint, payload any, status int) {
	if h.audit == nil {
		return
	}
	_, userID, email := principal(c)
	if email == "" {
		email = "user:" + strconv.FormatUint(uint64(userID), 10)
	}
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{AdminUserID: strconv.FormatUint(uint64(userID), 10), AdminEmail: email,
		Action: action, Resource: "organization_sso", ResourceID: strconv.FormatUint(uint64(orgID), 10), Payload: payload,
		StatusCode: status, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent()})
}

func (h *Handler) forward(c *gin.Context, method string, orgID uint, payload any) int {
	if !h.auth.Configured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "single sign-on is not available on this deployment", "code": "sso_unavailable"})
		return http.StatusServiceUnavailable
	}
	status, raw, err := h.auth.Do(c.Request.Context(), method, orgID, "", payload)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "the sign-in service is unavailable; try again shortly", "code": "sso_unavailable"})
		return http.StatusBadGateway
	}
	if status == http.StatusNoContent {
		c.Status(status)
		return status
	}
	c.Data(status, "application/json; charset=utf-8", raw)
	return status
}

func (h *Handler) requireEligible(c *gin.Context, orgID uint) bool {
	ok, err := h.eligible.DomainClaimEligible(c.Request.Context(), orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not read the organization"})
		return false
	}
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "personal accounts cannot configure single sign-on; switch to a shared organization", "code": "sso_not_allowed"})
		return false
	}
	return true
}

// Get answers GET /active-org/sso: {connection|null, service_provider}.
func (h *Handler) Get(c *gin.Context) {
	orgID, _, _ := principal(c)
	h.forward(c, http.MethodGet, orgID, nil)
}

// Put answers PUT /active-org/sso. Every domain must be verified for the
// active organization; the secret is never logged.
func (h *Handler) Put(c *gin.Context) {
	orgID, userID, _ := principal(c)
	var req connectionRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid single sign-on body", "code": "invalid_sso_connection"})
		return
	}
	if !h.requireEligible(c, orgID) {
		return
	}
	// Held across the verified-domain check and the save in auth: a domain
	// removed or revoked meanwhile would otherwise be re-attached to the
	// connection after its release (Remove and revocation take this lock).
	var status int
	err := h.domains.WithDomainLock(c.Request.Context(), orgID, func(ctx context.Context) error {
		held, err := h.domains.List(ctx, orgID)
		if err != nil {
			return err
		}
		verified := map[string]bool{}
		for _, d := range held {
			if d.Verified() {
				verified[d.Domain] = true
			}
		}
		var missing []string
		for i, d := range req.Domains {
			req.Domains[i] = strings.ToLower(strings.TrimSpace(d))
			if req.Domains[i] != "" && !verified[req.Domains[i]] {
				missing = append(missing, req.Domains[i])
			}
		}
		if len(missing) > 0 {
			status = http.StatusConflict
			c.JSON(status, gin.H{"error": "verify these domains first: " + strings.Join(missing, ", "), "code": "domain_not_verified"})
			return nil
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		payload := map[string]any{
			"protocol": req.Protocol, "display_name": req.DisplayName, "metadata_url": req.MetadataURL,
			"client_id": req.ClientID, "client_secret": req.ClientSecret, "domains": req.Domains,
			"enabled": enabled, "enforced": req.Enforced, "actor_user_id": userID,
		}
		status = h.forward(c, http.MethodPut, orgID, payload)
		h.log(c, "organization_sso.save", orgID, gin.H{"protocol": req.Protocol, "metadata_url": req.MetadataURL,
			"domains": req.Domains, "enabled": enabled, "enforced": req.Enforced, "client_secret_changed": req.ClientSecret != ""}, status)
		return nil
	})
	if err != nil && status == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not read the organization's domains"})
	}
}

// Delete answers DELETE /active-org/sso. It holds the same organization
// lock as Put, so a delete cannot land between a save's Keycloak write and
// its policy record.
func (h *Handler) Delete(c *gin.Context) {
	orgID, _, _ := principal(c)
	var status int
	err := h.domains.WithDomainLock(c.Request.Context(), orgID, func(context.Context) error {
		status = h.forward(c, http.MethodDelete, orgID, nil)
		return nil
	})
	if err != nil && status == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not lock the organization's single sign-on"})
		return
	}
	h.log(c, "organization_sso.delete", orgID, nil, status)
}
