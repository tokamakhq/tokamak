// Package orgdomains is the HTTP surface of verified organization domains
// (/v1/admin/active-org/domains): an organization's admins add a domain, read
// the DNS TXT record that proves it, verify it, switch email auto-join on or
// off, and remove it. Every write is audit-logged.
package orgdomains

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/orgdomain"
)

// Handler serves the domain routes.
type Handler struct {
	svc   *orgdomain.Service
	audit *audit.AdminAuditLogger
}

// NewHandler wires the handler; audit may be nil.
func NewHandler(svc *orgdomain.Service, auditLogger *audit.AdminAuditLogger) *Handler {
	return &Handler{svc: svc, audit: auditLogger}
}

// DomainResponse is one claim as the console shows it. The token is the
// organization's own proof material, so its admins may read it.
type DomainResponse struct {
	ID             string     `json:"id"`
	Domain         string     `json:"domain"`
	Status         string     `json:"status"`
	Method         string     `json:"verification_method"`
	AutoJoin       bool       `json:"auto_join"`
	RecordName     string     `json:"record_name"`
	RecordValue    string     `json:"record_value"`
	VerifiedAt     *time.Time `json:"verified_at,omitempty"`
	LastCheckedAt  *time.Time `json:"last_checked_at,omitempty"`
	LastCheckError string     `json:"last_check_error,omitempty"`
	FailingSince   *time.Time `json:"failing_since,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

func toResponse(d *orgdomain.Domain) DomainResponse {
	return DomainResponse{
		ID: d.PublicID, Domain: d.Domain, Status: d.Status, Method: d.Method, AutoJoin: d.AutoJoin,
		RecordName: d.RecordName(), RecordValue: d.RecordValue(), VerifiedAt: d.VerifiedAt,
		LastCheckedAt: d.LastCheckedAt, LastCheckError: d.LastCheckError, FailingSince: d.FailingSince,
		CreatedAt: d.CreatedAt,
	}
}

func principal(c *gin.Context) (orgID uint, userID uint, email string) {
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

func (h *Handler) log(c *gin.Context, action string, orgID uint, payload any, status int, err error) {
	if h.audit == nil {
		return
	}
	_, userID, email := principal(c)
	who := email
	if who == "" {
		who = "user:" + strconv.FormatUint(uint64(userID), 10)
	}
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{AdminUserID: strconv.FormatUint(uint64(userID), 10), AdminEmail: who,
		Action: action, Resource: "organization_domains", ResourceID: strconv.FormatUint(uint64(orgID), 10), Payload: payload,
		StatusCode: status, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent(), Error: err})
}

// fail maps domain errors to responses. verified carries the row a failed
// verification recorded, so the page can show what was checked.
func fail(c *gin.Context, err error, row *orgdomain.Domain) int {
	status, code, msg := http.StatusInternalServerError, "domain_request_failed", "domain request failed"
	switch {
	case errors.Is(err, orgdomain.ErrInvalid):
		status, code, msg = http.StatusBadRequest, "invalid_domain", strings.TrimPrefix(err.Error(), orgdomain.ErrInvalid.Error()+": ")
	case errors.Is(err, orgdomain.ErrPublic):
		status, code, msg = http.StatusBadRequest, "public_email_domain", "public email provider domains such as gmail.com cannot be claimed"
	case errors.Is(err, orgdomain.ErrNotEligible):
		status, code, msg = http.StatusForbidden, "domain_claim_not_allowed", "personal accounts cannot claim domains; switch to a shared organization"
	case errors.Is(err, orgdomain.ErrNotFound):
		status, code, msg = http.StatusNotFound, "not_found", "domain not found"
	case errors.Is(err, orgdomain.ErrExists):
		status, code, msg = http.StatusConflict, "domain_exists", "this organization already added that domain"
	case errors.Is(err, orgdomain.ErrClaimed):
		status, code, msg = http.StatusConflict, "domain_claimed", "another organization has already verified this domain"
	case errors.Is(err, orgdomain.ErrNotVerified):
		status, code, msg = http.StatusConflict, "domain_not_verified", "verify the domain before turning on auto-join"
	case errors.Is(err, orgdomain.ErrDNSMismatch):
		status, code, msg = http.StatusUnprocessableEntity, "verification_record_not_found", "the TXT record was not found yet; DNS changes can take a few minutes"
	case errors.Is(err, orgdomain.ErrDNSUnavailable):
		status, code, msg = http.StatusBadGateway, "dns_lookup_failed", "the DNS lookup failed; try again shortly"
	}
	body := gin.H{"error": msg, "code": code}
	if row != nil {
		body["domain"] = toResponse(row)
	}
	c.JSON(status, body)
	return status
}

// List answers GET /active-org/domains.
func (h *Handler) List(c *gin.Context) {
	orgID, _, _ := principal(c)
	rows, err := h.svc.List(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err, nil)
		return
	}
	out := make([]DomainResponse, len(rows))
	for i := range rows {
		out[i] = toResponse(&rows[i])
	}
	c.JSON(http.StatusOK, gin.H{"domains": out})
}

// Add answers POST /active-org/domains {"domain": "..."}.
func (h *Handler) Add(c *gin.Context) {
	orgID, userID, _ := principal(c)
	var req struct {
		Domain string `json:"domain"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body must be {\"domain\": \"example.com\"}", "code": "invalid_domain"})
		return
	}
	d, err := h.svc.Add(c.Request.Context(), orgID, userID, req.Domain)
	if err != nil {
		h.log(c, "organization_domain.add", orgID, gin.H{"domain": req.Domain}, fail(c, err, nil), err)
		return
	}
	h.log(c, "organization_domain.add", orgID, gin.H{"domain": d.Domain, "id": d.PublicID}, http.StatusCreated, nil)
	c.JSON(http.StatusCreated, toResponse(d))
}

// Verify answers POST /active-org/domains/:domainId/verify.
func (h *Handler) Verify(c *gin.Context) {
	orgID, _, _ := principal(c)
	id := c.Param("domainId")
	d, err := h.svc.Verify(c.Request.Context(), orgID, id)
	if err != nil {
		h.log(c, "organization_domain.verify", orgID, gin.H{"id": id}, fail(c, err, d), err)
		return
	}
	h.log(c, "organization_domain.verify", orgID, gin.H{"id": id, "domain": d.Domain}, http.StatusOK, nil)
	c.JSON(http.StatusOK, toResponse(d))
}

// Update answers PATCH /active-org/domains/:domainId {"auto_join": bool}.
func (h *Handler) Update(c *gin.Context) {
	orgID, _, _ := principal(c)
	id := c.Param("domainId")
	var req struct {
		AutoJoin *bool `json:"auto_join"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.AutoJoin == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body must be {\"auto_join\": true|false}", "code": "invalid_request"})
		return
	}
	d, err := h.svc.SetAutoJoin(c.Request.Context(), orgID, id, *req.AutoJoin)
	if err != nil {
		h.log(c, "organization_domain.auto_join", orgID, gin.H{"id": id, "auto_join": *req.AutoJoin}, fail(c, err, nil), err)
		return
	}
	h.log(c, "organization_domain.auto_join", orgID, gin.H{"id": id, "domain": d.Domain, "auto_join": d.AutoJoin}, http.StatusOK, nil)
	c.JSON(http.StatusOK, toResponse(d))
}

// Remove answers DELETE /active-org/domains/:domainId. Members stay.
func (h *Handler) Remove(c *gin.Context) {
	orgID, _, _ := principal(c)
	id := c.Param("domainId")
	if err := h.svc.Remove(c.Request.Context(), orgID, id); err != nil {
		h.log(c, "organization_domain.remove", orgID, gin.H{"id": id}, fail(c, err, nil), err)
		return
	}
	h.log(c, "organization_domain.remove", orgID, gin.H{"id": id}, http.StatusNoContent, nil)
	c.Status(http.StatusNoContent)
}
