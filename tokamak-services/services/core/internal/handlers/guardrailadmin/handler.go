// Package guardrailadmin is the HTTP surface of guardrails: an organization's
// admins manage their own policies, key bindings, settings and matches
// (/v1/admin/active-org/guardrail*), and platform admins see a content-free
// summary per organization and hold the platform-wide enforcement switch
// (/v1/admin/organizations/:id/guardrails, /v1/admin/guardrails/*). Rule
// definitions and matched content never reach the platform side. Every write
// is audit-logged.
package guardrailadmin

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/guardrail"
)

// Handler serves the guardrail routes.
type Handler struct {
	svc   *guardrail.Service
	audit *audit.AdminAuditLogger
	orgs  guardrail.FeatureSource
}

// NewHandler wires the handler; audit may be nil.
func NewHandler(svc *guardrail.Service, orgs guardrail.FeatureSource, auditLogger *audit.AdminAuditLogger) *Handler {
	return &Handler{svc: svc, audit: auditLogger, orgs: orgs}
}

func activeOrg(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

func actor(c *gin.Context) (string, string) {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		who := ar.Principal.Email
		if who == "" {
			who = "user:" + strconv.FormatInt(ar.Principal.ID, 10)
		}
		return strconv.FormatInt(ar.Principal.ID, 10), who
	}
	return "", "unknown"
}

func (h *Handler) log(c *gin.Context, action string, orgID uint, payload any, status int, err error) {
	if h.audit == nil {
		return
	}
	id, who := actor(c)
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{AdminUserID: id, AdminEmail: who, Action: action,
		Resource: "organization_guardrails", ResourceID: strconv.FormatUint(uint64(orgID), 10), Payload: payload,
		StatusCode: status, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent(), Error: err})
}

func fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, guardrail.ErrInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": strings.TrimPrefix(err.Error(), guardrail.ErrInvalid.Error()+": "), "code": "invalid_guardrail"})
	case errors.Is(err, guardrail.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "guardrail not found", "code": "not_found"})
	case errors.Is(err, guardrail.ErrConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "the guardrail was changed by someone else; reload and try again", "code": "version_conflict"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "guardrail request failed"})
	}
}

// orgFor resolves the active organization and requires the feature for
// writes. Reads answer with feature_enabled so the page can explain.
func (h *Handler) orgFor(c *gin.Context, requireFeature bool) (uint, bool) {
	orgID := activeOrg(c)
	if orgID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no active organization", "code": "organization_required"})
		return 0, false
	}
	if requireFeature && !h.featureOn(c, orgID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "guardrails are not enabled for this organization; a platform admin turns them on",
			"code": "feature_disabled"})
		return 0, false
	}
	return orgID, true
}

func (h *Handler) featureOn(c *gin.Context, orgID uint) bool {
	on, err := h.orgs.FeatureEnabled(c.Request.Context(), orgID, guardrail.FeatureKey)
	return err == nil && on
}

// ── DTOs ────────────────────────────────────────────────────────────────────

type policyDTO struct {
	guardrail.Policy
	BoundKeys  int   `json:"bound_keys"`
	Matches7d  int64 `json:"matches_7d"`
	RulesCount int   `json:"rules_count"`
}

type policyInput struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Enabled     *bool            `json:"enabled"`
	IsDefault   bool             `json:"is_default"`
	Rules       []guardrail.Rule `json:"rules"`
	// AllowUnscreenedVoice defaults to false when omitted: a PUT that leaves
	// it out turns unscreened voice off, the safe direction.
	AllowUnscreenedVoice bool   `json:"allow_unscreened_voice"`
	Version              int    `json:"version"`
	Note                 string `json:"note"`
}

func (in policyInput) toPolicy() guardrail.Policy {
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return guardrail.Policy{Name: in.Name, Description: in.Description, Enabled: enabled, IsDefault: in.IsDefault, Rules: in.Rules,
		AllowUnscreenedVoice: in.AllowUnscreenedVoice}
}

const maxBody = 1 << 20

func bind(c *gin.Context, v any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody+(64<<10))
	if err := c.ShouldBindJSON(v); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body", "code": "invalid_body"})
		return false
	}
	return true
}

// ── organization routes ─────────────────────────────────────────────────────

// Overview godoc
// @Summary      Guardrails overview for the active organization
// @Description  Policies with their bound-key counts and 7-day match counts, the platform enforcement mode, and whether the feature is on.
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails [get]
func (h *Handler) Overview(c *gin.Context) {
	orgID, ok := h.orgFor(c, false)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	out := gin.H{"feature_enabled": h.featureOn(c, orgID), "policies": []policyDTO{}, "cloak_available": h.svc.CloakAvailable()}
	plat, err := h.svc.Platform(ctx)
	if err != nil {
		fail(c, err)
		return
	}
	out["enforcement"] = plat.Enforcement
	if !out["feature_enabled"].(bool) {
		c.JSON(http.StatusOK, gin.H{"data": out})
		return
	}
	pols, err := h.svc.List(ctx, orgID)
	if err != nil {
		fail(c, err)
		return
	}
	binds, err := h.svc.Bindings(ctx, orgID)
	if err != nil {
		fail(c, err)
		return
	}
	stats, err := h.svc.Stats(ctx, orgID, 7)
	if err != nil {
		fail(c, err)
		return
	}
	bound := map[string]int{}
	for _, b := range binds {
		bound[b.PolicyID]++
	}
	dtos := make([]policyDTO, 0, len(pols))
	for _, p := range pols {
		dtos = append(dtos, policyDTO{Policy: p, BoundKeys: bound[p.PublicID], Matches7d: stats.PerPolicy[p.PublicID], RulesCount: len(p.Rules)})
	}
	out["policies"] = dtos
	out["stats"] = stats
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// Meta godoc
// @Summary      Guardrail editor catalog
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/meta [get]
func (h *Handler) Meta(c *gin.Context) {
	if _, ok := h.orgFor(c, false); !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.svc.Catalog()})
}

// Create godoc
// @Summary      Create a guardrail
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Success      201 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails [post]
func (h *Handler) Create(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in policyInput
	if !bind(c, &in) {
		return
	}
	_, who := actor(c)
	p, err := h.svc.Create(c.Request.Context(), orgID, in.toPolicy(), who)
	if err != nil {
		h.log(c, "guardrail.create", orgID, gin.H{"name": in.Name}, http.StatusBadRequest, err)
		fail(c, err)
		return
	}
	h.log(c, "guardrail.create", orgID, gin.H{"policy": p.PublicID, "name": p.Name, "rules": len(p.Rules),
		"allow_unscreened_voice": p.AllowUnscreenedVoice}, http.StatusCreated, nil)
	c.JSON(http.StatusCreated, gin.H{"data": p})
}

// Get godoc
// @Summary      Get a guardrail
// @Tags         Guardrails
// @Produce      json
// @Param        policyId path string true "Guardrail id"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/{policyId} [get]
func (h *Handler) Get(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	p, err := h.svc.Get(c.Request.Context(), orgID, c.Param("policyId"))
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// Update godoc
// @Summary      Update a guardrail (creates a new version)
// @Description  The body's version (or If-Match) must be the current version; otherwise 409.
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Param        policyId path string true "Guardrail id"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/{policyId} [put]
func (h *Handler) Update(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in policyInput
	if !bind(c, &in) {
		return
	}
	expect := in.Version
	if v, err := strconv.Atoi(strings.Trim(c.GetHeader("If-Match"), `"W/`)); err == nil && v > 0 {
		expect = v
	}
	_, who := actor(c)
	p, err := h.svc.Update(c.Request.Context(), orgID, c.Param("policyId"), in.toPolicy(), expect, who, in.Note)
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadRequest
	}
	h.log(c, "guardrail.update", orgID, gin.H{"policy": c.Param("policyId"), "expected_version": expect,
		"allow_unscreened_voice": in.AllowUnscreenedVoice}, status, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// Delete godoc
// @Summary      Delete a guardrail
// @Tags         Guardrails
// @Param        policyId path string true "Guardrail id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/{policyId} [delete]
func (h *Handler) Delete(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	err := h.svc.Delete(c.Request.Context(), orgID, c.Param("policyId"))
	h.log(c, "guardrail.delete", orgID, gin.H{"policy": c.Param("policyId")}, http.StatusNoContent, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// SetDefault godoc
// @Summary      Make a guardrail the organization default
// @Tags         Guardrails
// @Param        policyId path string true "Guardrail id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/{policyId}/default [post]
func (h *Handler) SetDefault(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	_, who := actor(c)
	err := h.svc.SetDefault(c.Request.Context(), orgID, c.Param("policyId"), who)
	h.log(c, "guardrail.set_default", orgID, gin.H{"policy": c.Param("policyId")}, http.StatusNoContent, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// History godoc
// @Summary      A guardrail's version history
// @Tags         Guardrails
// @Produce      json
// @Param        policyId path string true "Guardrail id"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/{policyId}/history [get]
func (h *Handler) History(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	hist, err := h.svc.History(c.Request.Context(), orgID, c.Param("policyId"))
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": hist})
}

// Revert godoc
// @Summary      Revert a guardrail to an earlier version (as a new version)
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Param        policyId path string true "Guardrail id"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/{policyId}/revert [post]
func (h *Handler) Revert(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in struct {
		Version int `json:"version"`
	}
	if !bind(c, &in) {
		return
	}
	if in.Version < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "version is required", "code": "invalid_body"})
		return
	}
	_, who := actor(c)
	p, err := h.svc.Revert(c.Request.Context(), orgID, c.Param("policyId"), in.Version, who)
	h.log(c, "guardrail.revert", orgID, gin.H{"policy": c.Param("policyId"), "to_version": in.Version}, http.StatusOK, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// Test godoc
// @Summary      Run a guardrail over sample input (sandbox)
// @Description  Nothing is forwarded, recorded or charged. Pass policy_id or an unsaved policy.
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/test [post]
func (h *Handler) Test(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in struct {
		PolicyID string       `json:"policy_id"`
		Policy   *policyInput `json:"policy"`
		Format   string       `json:"format"`
		Input    string       `json:"input"`
	}
	if !bind(c, &in) {
		return
	}
	var p guardrail.Policy
	switch {
	case in.Policy != nil:
		p = in.Policy.toPolicy()
		if p.Name == "" {
			p.Name = "draft"
		}
	case in.PolicyID != "":
		stored, err := h.svc.Get(c.Request.Context(), orgID, in.PolicyID)
		if err != nil {
			fail(c, err)
			return
		}
		p = *stored
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "policy_id or policy is required", "code": "invalid_body"})
		return
	}
	res, err := h.svc.Test(c.Request.Context(), orgID, p, in.Format, in.Input)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

// Bindings godoc
// @Summary      API keys with their own guardrail
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/bindings [get]
func (h *Handler) Bindings(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	b, err := h.svc.Bindings(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err)
		return
	}
	if b == nil {
		b = []guardrail.Binding{}
	}
	c.JSON(http.StatusOK, gin.H{"data": b})
}

// Bind godoc
// @Summary      Give an API key its own guardrail
// @Tags         Guardrails
// @Accept       json
// @Param        apiKeyId path string true "API key id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/bindings/{apiKeyId} [put]
func (h *Handler) Bind(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in struct {
		PolicyID string `json:"policy_id"`
		KeyName  string `json:"key_name"`
	}
	if !bind(c, &in) {
		return
	}
	_, who := actor(c)
	err := h.svc.Bind(c.Request.Context(), orgID, c.Param("apiKeyId"), in.KeyName, in.PolicyID, who)
	h.log(c, "guardrail.bind_key", orgID, gin.H{"api_key_id": c.Param("apiKeyId"), "policy": in.PolicyID}, http.StatusNoContent, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Unbind godoc
// @Summary      Return an API key to the organization default guardrail
// @Tags         Guardrails
// @Param        apiKeyId path string true "API key id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/bindings/{apiKeyId} [delete]
func (h *Handler) Unbind(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	err := h.svc.Unbind(c.Request.Context(), orgID, c.Param("apiKeyId"))
	h.log(c, "guardrail.unbind_key", orgID, gin.H{"api_key_id": c.Param("apiKeyId")}, http.StatusNoContent, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func eventFilter(c *gin.Context) guardrail.EventFilter {
	atoi := func(k string) int {
		n, _ := strconv.Atoi(c.Query(k))
		return n
	}
	before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
	return guardrail.EventFilter{Days: atoi("days"), PolicyID: c.Query("policy_id"), Action: c.Query("action"),
		Stage: c.Query("stage"), APIKeyID: c.Query("api_key_id"), RuleID: c.Query("rule_id"), Before: before, Limit: atoi("limit")}
}

// Events godoc
// @Summary      Guardrail matches, newest first
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/events [get]
func (h *Handler) Events(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	evs, err := h.svc.Events(c.Request.Context(), orgID, eventFilter(c))
	if err != nil {
		fail(c, err)
		return
	}
	var next string
	if len(evs) > 0 {
		next = strconv.FormatInt(evs[len(evs)-1].ID, 10)
	}
	c.JSON(http.StatusOK, gin.H{"data": evs, "next_cursor": next})
}

// Stats godoc
// @Summary      Guardrail match statistics
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrails/events/stats [get]
func (h *Handler) Stats(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	days, _ := strconv.Atoi(c.Query("days"))
	st, err := h.svc.Stats(c.Request.Context(), orgID, days)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": st})
}

// Export godoc
// @Summary      Export guardrail matches as CSV
// @Tags         Guardrails
// @Produce      text/csv
// @Success      200 {string} string
// @Router       /v1/admin/active-org/guardrails/events/export [get]
func (h *Handler) Export(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	f := eventFilter(c)
	f.Limit = 200
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="guardrail-matches-%s.csv"`, time.Now().UTC().Format("20060102")))
	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{"time", "policy", "policy_version", "rule", "rule_type", "entity", "action", "stage", "path", "route",
		"model", "api_key_id", "user_id", "execution_id", "false_positive"})
	for page := 0; page < 50; page++ {
		evs, err := h.svc.Events(c.Request.Context(), orgID, f)
		if err != nil || len(evs) == 0 {
			break
		}
		for _, e := range evs {
			_ = w.Write([]string{e.CreatedAt.UTC().Format(time.RFC3339), csvSafe(e.PolicyName), strconv.Itoa(e.PolicyVersion),
				csvSafe(e.RuleID), e.RuleType, csvSafe(e.Entity), e.Action, e.Stage, csvSafe(e.JSONPath), e.Route, csvSafe(e.Model),
				e.APIKeyID, e.UserID, e.ExecutionID, strconv.FormatBool(e.FalsePositive)})
		}
		f.Before = evs[len(evs)-1].ID
	}
	w.Flush()
}

// csvSafe keeps a spreadsheet from evaluating a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// MarkFalsePositive godoc
// @Summary      Mark a match as a false positive
// @Tags         Guardrails
// @Param        eventId path string true "Event id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/events/{eventId}/false-positive [post]
func (h *Handler) MarkFalsePositive(c *gin.Context) { h.markFP(c, true) }

// UnmarkFalsePositive godoc
// @Summary      Clear a false-positive mark
// @Tags         Guardrails
// @Param        eventId path string true "Event id"
// @Success      204
// @Router       /v1/admin/active-org/guardrails/events/{eventId}/false-positive [delete]
func (h *Handler) UnmarkFalsePositive(c *gin.Context) { h.markFP(c, false) }

func (h *Handler) markFP(c *gin.Context, mark bool) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	_, who := actor(c)
	err := h.svc.MarkFalsePositive(c.Request.Context(), orgID, c.Param("eventId"), who, mark)
	h.log(c, "guardrail.false_positive", orgID, gin.H{"event": c.Param("eventId"), "mark": mark}, http.StatusNoContent, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// GetSettings godoc
// @Summary      The organization's guardrail settings
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrail-settings [get]
func (h *Handler) GetSettings(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	s, err := h.svc.Settings(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": s, "cloak_available": h.svc.CloakAvailable()})
}

// UpdateSettings godoc
// @Summary      Change the organization's guardrail settings
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrail-settings [put]
func (h *Handler) UpdateSettings(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	var in guardrail.Settings
	if !bind(c, &in) {
		return
	}
	_, who := actor(c)
	s, err := h.svc.SaveSettings(c.Request.Context(), orgID, in, who)
	h.log(c, "guardrail.settings", orgID, gin.H{"fail_mode": in.FailMode, "log_matched_content": in.LogMatchedContent,
		"retention_days": in.RetentionDays}, http.StatusOK, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": s})
}

// RotateCloakKey godoc
// @Summary      Rotate the organization's cloak key (every stand-in changes)
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/active-org/guardrail-settings/rotate-cloak-key [post]
func (h *Handler) RotateCloakKey(c *gin.Context) {
	orgID, ok := h.orgFor(c, true)
	if !ok {
		return
	}
	_, who := actor(c)
	s, err := h.svc.RotateCloakKey(c.Request.Context(), orgID, who)
	h.log(c, "guardrail.rotate_cloak_key", orgID, gin.H{"version": s.CloakKeyVersion}, http.StatusOK, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": s})
}

// ── platform routes (content-free) ─────────────────────────────────────────

func platformOrg(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid organization id"})
		return 0, false
	}
	return uint(id), true
}

// PlatformOrgSummary godoc
// @Summary      One organization's guardrail summary (platform, counts only)
// @Tags         Guardrails
// @Produce      json
// @Param        id path int true "Organization id"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/organizations/{id}/guardrails [get]
func (h *Handler) PlatformOrgSummary(c *gin.Context) {
	orgID, ok := platformOrg(c)
	if !ok {
		return
	}
	s, err := h.svc.OrgSummary(c.Request.Context(), orgID, 7)
	if err != nil {
		fail(c, err)
		return
	}
	plat, _ := h.svc.Platform(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"data": s, "enforcement": plat.Enforcement})
}

// PlatformOverview godoc
// @Summary      Guardrails across organizations (platform, counts only)
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/guardrails/organizations [get]
func (h *Handler) PlatformOverview(c *gin.Context) {
	list, err := h.svc.OrgSummaries(c.Request.Context(), 7)
	if err != nil {
		fail(c, err)
		return
	}
	plat, err := h.svc.Platform(c.Request.Context())
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": list, "platform": plat, "ruleset_version": guardrail.RulesetVersion,
		"secret_rules": guardrail.SecretRuleCount(), "entities": len(guardrail.EntityCatalog()),
		"cloak_available": h.svc.CloakAvailable(), "resolve_errors": h.svc.ResolveErrors(), "events_dropped": h.svc.Dropped()})
}

// GetPlatform godoc
// @Summary      The platform-wide guardrail enforcement switch
// @Tags         Guardrails
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/guardrails/platform [get]
func (h *Handler) GetPlatform(c *gin.Context) {
	p, err := h.svc.Platform(c.Request.Context())
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// UpdatePlatform godoc
// @Summary      Set platform-wide guardrail enforcement (enforce, flag_only, off)
// @Tags         Guardrails
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/admin/guardrails/platform [put]
func (h *Handler) UpdatePlatform(c *gin.Context) {
	var in struct {
		Enforcement string `json:"enforcement"`
	}
	if !bind(c, &in) {
		return
	}
	_, who := actor(c)
	p, err := h.svc.SavePlatform(c.Request.Context(), in.Enforcement, who)
	h.log(c, "guardrail.platform_enforcement", 0, gin.H{"enforcement": in.Enforcement}, http.StatusOK, err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}
