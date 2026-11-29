package usage

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/responses"
)

type usageLimitPolicyRequest struct {
	ScopeKind        usagelimits.ScopeKind        `json:"scope_kind"`
	OrganizationID   *uint                        `json:"organization_id,omitempty"`
	ScopeID          *uint                        `json:"scope_id,omitempty"`
	Allocation       *usagelimits.Allocation      `json:"allocation,omitempty"`
	WindowKind       *usagelimits.WindowKind      `json:"window_kind,omitempty"`
	WindowSeconds    *int                         `json:"window_seconds,omitempty"`
	RollingDays      *int                         `json:"rolling_days,omitempty"`
	StartsAt         *time.Time                   `json:"starts_at,omitempty"`
	EndsAt           *time.Time                   `json:"ends_at,omitempty"`
	TimeZone         string                       `json:"time_zone,omitempty"`
	ModelIDs         []string                     `json:"model_ids,omitempty"`
	ModelPatterns    []string                     `json:"model_patterns,omitempty"`
	Name             *string                      `json:"name,omitempty"`
	AlertThresholds  *[]int64                     `json:"alert_thresholds,omitempty"`
	LimitUSD         *decimal.Decimal             `json:"limit_usd,omitempty"`
	LimitRequests    *int64                       `json:"limit_requests,omitempty"`
	LimitTotalTokens *int64                       `json:"limit_total_tokens,omitempty"`
	Provider         *string                      `json:"provider,omitempty"`
	Model            *string                      `json:"model,omitempty"`
	Source           *string                      `json:"source,omitempty"`
	ExcludeOrgKey    bool                         `json:"exclude_org_key,omitempty"`
	Enabled          *bool                        `json:"enabled,omitempty"`
	EnforcementMode  *usagelimits.EnforcementMode `json:"enforcement_mode,omitempty"`
	Description      *string                      `json:"description,omitempty"`
	// TagMatch and TagKey: agent budgets only (usagelimits/tags.go).
	TagMatch *[]string `json:"tag_match,omitempty"`
	TagKey   *string   `json:"tag_key,omitempty"`
}

func (r usageLimitPolicyRequest) toPolicy() *usagelimits.Policy {
	enabled := true
	if r.Enabled != nil {
		enabled = *r.Enabled
	}
	allocation := usagelimits.AllocationShared
	if r.Allocation != nil {
		allocation = *r.Allocation
	}
	mode := usagelimits.EnforcementObserve
	if r.EnforcementMode != nil {
		mode = *r.EnforcementMode
	}
	windowKind := usagelimits.WindowFixed
	if r.WindowKind != nil {
		windowKind = *r.WindowKind
	}
	windowSeconds := usagelimits.DefaultWindowSeconds
	if r.WindowSeconds != nil {
		windowSeconds = *r.WindowSeconds
	}
	// Omitted means the defaults; an explicit [] means no alerts.
	thresholds := append([]int64(nil), usagelimits.DefaultAlertThresholds...)
	if r.AlertThresholds != nil {
		thresholds = append([]int64{}, (*r.AlertThresholds)...)
	}
	return &usagelimits.Policy{
		ScopeKind:        r.ScopeKind,
		ScopeID:          r.ScopeID,
		OrganizationID:   r.OrganizationID,
		Allocation:       allocation,
		WindowKind:       windowKind,
		WindowSeconds:    windowSeconds,
		RollingDays:      r.RollingDays,
		StartsAt:         r.StartsAt,
		EndsAt:           r.EndsAt,
		TimeZone:         r.TimeZone,
		ModelIDs:         r.ModelIDs,
		ModelPatterns:    r.ModelPatterns,
		Name:             r.Name,
		AlertThresholds:  thresholds,
		LimitUSD:         r.LimitUSD,
		LimitRequests:    r.LimitRequests,
		LimitTotalTokens: r.LimitTotalTokens,
		Provider:         r.Provider,
		Model:            r.Model,
		Source:           r.Source,
		ExcludeOrgKey:    r.ExcludeOrgKey,
		Enabled:          enabled,
		EnforcementMode:  mode,
		Description:      r.Description,
		TagMatch:         tagMatchOf(r.TagMatch),
		TagKey:           r.TagKey,
	}
}

type usageLimitPolicyPatchRequest struct {
	cleared          map[string]bool
	ScopeKind        *usagelimits.ScopeKind       `json:"scope_kind,omitempty"`
	OrganizationID   *uint                        `json:"organization_id,omitempty"`
	ScopeID          *uint                        `json:"scope_id,omitempty"`
	Allocation       *usagelimits.Allocation      `json:"allocation,omitempty"`
	WindowKind       *usagelimits.WindowKind      `json:"window_kind,omitempty"`
	WindowSeconds    *int                         `json:"window_seconds,omitempty"`
	RollingDays      *int                         `json:"rolling_days,omitempty"`
	StartsAt         *time.Time                   `json:"starts_at,omitempty"`
	EndsAt           *time.Time                   `json:"ends_at,omitempty"`
	TimeZone         *string                      `json:"time_zone,omitempty"`
	ModelIDs         *[]string                    `json:"model_ids,omitempty"`
	ModelPatterns    *[]string                    `json:"model_patterns,omitempty"`
	Name             *string                      `json:"name,omitempty"`
	AlertThresholds  *[]int64                     `json:"alert_thresholds,omitempty"`
	LimitUSD         *decimal.Decimal             `json:"limit_usd,omitempty"`
	LimitRequests    *int64                       `json:"limit_requests,omitempty"`
	LimitTotalTokens *int64                       `json:"limit_total_tokens,omitempty"`
	Provider         *string                      `json:"provider,omitempty"`
	Model            *string                      `json:"model,omitempty"`
	Source           *string                      `json:"source,omitempty"`
	ExcludeOrgKey    *bool                        `json:"exclude_org_key,omitempty"`
	Enabled          *bool                        `json:"enabled,omitempty"`
	EnforcementMode  *usagelimits.EnforcementMode `json:"enforcement_mode,omitempty"`
	Description      *string                      `json:"description,omitempty"`
	// TagMatch and TagKey: agent budgets only (usagelimits/tags.go).
	TagMatch *[]string `json:"tag_match,omitempty"`
	TagKey   *string   `json:"tag_key,omitempty"`
}

// Explicit null clears a nullable field; omission leaves it untouched.
func (r *usageLimitPolicyPatchRequest) UnmarshalJSON(raw []byte) error {
	type wire usageLimitPolicyPatchRequest
	var value wire
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*r = usageLimitPolicyPatchRequest(value)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	r.cleared = make(map[string]bool)
	for key, value := range fields {
		r.cleared[key] = string(value) == "null"
	}
	return nil
}

func (r usageLimitPolicyPatchRequest) toUpdate() usagelimits.PolicyUpdate {
	update := usagelimits.PolicyUpdate{
		ScopeKind:       r.ScopeKind,
		Allocation:      r.Allocation,
		WindowKind:      r.WindowKind,
		WindowSeconds:   r.WindowSeconds,
		ExcludeOrgKey:   r.ExcludeOrgKey,
		Enabled:         r.Enabled,
		EnforcementMode: r.EnforcementMode,
	}
	if r.ScopeID != nil {
		update.ScopeID = &r.ScopeID
	}
	if r.LimitUSD != nil || r.cleared["limit_usd"] {
		update.LimitUSD = &r.LimitUSD
	}
	if r.LimitRequests != nil || r.cleared["limit_requests"] {
		update.LimitRequests = &r.LimitRequests
	}
	if r.LimitTotalTokens != nil || r.cleared["limit_total_tokens"] {
		update.LimitTotalTokens = &r.LimitTotalTokens
	}
	if r.Provider != nil || r.cleared["provider"] {
		update.Provider = &r.Provider
	}
	if r.Model != nil || r.cleared["model"] {
		update.Model = &r.Model
	}
	if r.Source != nil || r.cleared["source"] {
		update.Source = &r.Source
	}
	if r.Description != nil || r.cleared["description"] {
		update.Description = &r.Description
	}
	// Changing the period kind usually means dropping the previous kind's
	// fields; null clears each, and so does a model list sent as null.
	if r.RollingDays != nil || r.cleared["rolling_days"] {
		update.RollingDays = &r.RollingDays
	}
	if r.StartsAt != nil || r.cleared["starts_at"] {
		update.StartsAt = &r.StartsAt
	}
	if r.EndsAt != nil || r.cleared["ends_at"] {
		update.EndsAt = &r.EndsAt
	}
	update.TimeZone = r.TimeZone
	if r.ModelIDs != nil || r.cleared["model_ids"] {
		ids := []string{}
		if r.ModelIDs != nil {
			ids = *r.ModelIDs
		}
		update.ModelIDs = &ids
	}
	if r.ModelPatterns != nil || r.cleared["model_patterns"] {
		patterns := []string{}
		if r.ModelPatterns != nil {
			patterns = *r.ModelPatterns
		}
		update.ModelPatterns = &patterns
	}
	if r.Name != nil || r.cleared["name"] {
		update.Name = &r.Name
	}
	if r.AlertThresholds != nil || r.cleared["alert_thresholds"] {
		thresholds := []int64{}
		if r.AlertThresholds != nil {
			thresholds = *r.AlertThresholds
		}
		update.AlertThresholds = &thresholds
	}
	if r.TagMatch != nil || r.cleared["tag_match"] {
		tags := tagMatchOf(r.TagMatch)
		update.TagMatch = &tags
	}
	if r.TagKey != nil || r.cleared["tag_key"] {
		update.TagKey = &r.TagKey
	}
	return update
}

func tagMatchOf(tags *[]string) []string {
	if tags == nil {
		return []string{}
	}
	return append([]string{}, (*tags)...)
}

func (h *UsageHandler) ListUsageLimitPolicies(c *gin.Context) {
	if h.limitService == nil {
		c.JSON(http.StatusOK, gin.H{"policies": []usagelimits.Policy{}})
		return
	}
	policies, err := h.limitService.ListPolicies(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list usage limit policies"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"policies": policies})
}

// usageLimitPolicyResponse keeps the policy fields at the top level (the
// pre-hierarchy response shape) and adds optional write warnings.
type usageLimitPolicyResponse struct {
	usagelimits.Policy
	Warnings *usagelimits.WriteWarnings `json:"warnings,omitempty"`
}

func toPolicyResponse(result *usagelimits.PolicyWriteResult) usageLimitPolicyResponse {
	resp := usageLimitPolicyResponse{}
	if result != nil {
		if result.Policy != nil {
			resp.Policy = *result.Policy
		}
		resp.Warnings = result.Warnings
	}
	return resp
}

// writeUsageLimitWriteError maps hierarchy clamp violations to 422 so the
// form can render per-field errors, typed validation errors to 400 with
// their message, and keeps anything else (persistence failures) opaque —
// raw driver errors like "SQLSTATE 22003" must not reach the client.
func writeUsageLimitWriteError(c *gin.Context, err error) {
	var clampErr *usagelimits.ClampError
	if errors.As(err, &clampErr) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":      "limit_exceeds_parent",
			"violations": clampErr.Violations,
		})
		return
	}
	if unknown, ok := usagelimits.IsUnknownModels(err); ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":          "unknown_model",
			"message":        "these models are not in the catalog: " + strings.Join(unknown.Models, ", "),
			"unknown_models": unknown.Models,
		})
		return
	}
	var validationErr *usagelimits.ValidationError
	if errors.As(err, &validationErr) {
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErr.Message})
		return
	}
	if errors.Is(err, usagelimits.ErrPolicyNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "usage limit policy not found"})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save usage limit policy"})
}

func (h *UsageHandler) CreateUsageLimitPolicy(c *gin.Context) {
	var req usageLimitPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	policy := req.toPolicy()
	if !h.platformAgentTargetOK(c, *policy) {
		return
	}
	result, err := h.limitService.CreatePolicy(c.Request.Context(), policy)
	if err != nil {
		writeUsageLimitWriteError(c, err)
		return
	}
	c.JSON(http.StatusCreated, toPolicyResponse(result))
}

func (h *UsageHandler) UpdateUsageLimitPolicy(c *gin.Context) {
	id, ok := parseInt64Path(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id is required"})
		return
	}
	var req usageLimitPolicyPatchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	update := req.toUpdate()
	existing, err := h.limitService.GetPolicy(c.Request.Context(), id)
	if err != nil || existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "policy not found"})
		return
	}
	merged := *existing
	usagelimits.ApplyPatch(&merged, usagelimits.PolicyPatch(update))
	if !h.platformAgentTargetOK(c, merged) {
		return
	}
	result, err := h.limitService.UpdatePolicy(c.Request.Context(), id, update)
	if err != nil {
		writeUsageLimitWriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, toPolicyResponse(result))
}

// platformAgentTargetOK checks an agent budget written through the platform
// routes the way the tenant routes do: the target must back a live agent of
// the budget's organization. Other scopes pass through to the repository's
// own checks. It writes the refusal and returns false.
func (h *UsageHandler) platformAgentTargetOK(c *gin.Context, policy usagelimits.Policy) bool {
	if policy.ScopeKind != usagelimits.ScopeAgent || policy.ScopeID == nil || policy.OrganizationID == nil {
		return true
	}
	ok, err := h.agentInOrg(c.Request.Context(), *policy.ScopeID, *policy.OrganizationID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "failed to verify the budget's agent"})
		return false
	}
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "budget target does not belong to the organization"})
		return false
	}
	return true
}

// GetEffectiveUsageLimits resolves the merged (min-wins) limits that apply
// to a scope, with the source scope per dimension. Platform-admin variant;
// scoped variants validate containment before delegating here.
func (h *UsageHandler) GetEffectiveUsageLimits(c *gin.Context) {
	kind, scopeID, ok := parseEffectiveScope(c)
	if !ok {
		return
	}
	result, err := h.limitService.EffectiveLimitsForScope(c.Request.Context(), kind, scopeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve effective usage limits"})
		return
	}
	c.JSON(http.StatusOK, result)
}

func parseEffectiveScope(c *gin.Context) (usagelimits.ScopeKind, *uint, bool) {
	kind := usagelimits.ScopeKind(strings.TrimSpace(c.Query("scope_kind")))
	switch kind {
	case usagelimits.ScopePlatform, usagelimits.ScopeOrganization, usagelimits.ScopeUser, usagelimits.ScopeTeam, usagelimits.ScopeAgent:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid scope_kind"})
		return "", nil, false
	}
	var scopeID *uint
	if kind != usagelimits.ScopePlatform {
		scopeID = parseUintQuery(c, "scope_id")
		if scopeID == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "scope_id is required for non-platform scopes"})
			return "", nil, false
		}
	}
	return kind, scopeID, true
}

// parseUintQuery reads a positive integer nomination from the QUERY STRING
// only. GET /v1/usage/limits/current used to read the X-Tokamak-*-ID headers
// too (parseUintHeaderOrQuery): nothing upstream authenticates those, the
// gateway strips them, and a direct cluster-internal caller setting one was the
// last forgery channel into a usage subject. Zero and garbage are "no
// nomination".
func parseUintQuery(c *gin.Context, query string) *uint {
	raw := strings.TrimSpace(c.Query(query))
	if raw == "" {
		return nil
	}
	parsed, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || parsed == 0 {
		return nil
	}
	v := uint(parsed)
	return &v
}

func (h *UsageHandler) DeleteUsageLimitPolicy(c *gin.Context) {
	id, ok := parseInt64Path(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id is required"})
		return
	}
	if err := h.limitService.DeletePolicy(c.Request.Context(), id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete usage limit policy"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *UsageHandler) ResetUsageLimitWindow(c *gin.Context) {
	id, ok := parseInt64Path(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id is required"})
		return
	}
	window, err := h.limitService.ResetWindow(c.Request.Context(), id)
	if err != nil {
		// The reset has no client-caused failure — the id parsed, and the service
		// vocabulary has no not-found for a window — so what reaches here is the
		// store's own error. Logged with the id and answered generically, like the
		// other write paths in this handler: `err.Error()` forwarded a "connection
		// reset" or a statement timeout to the caller verbatim.
		log.Error().Err(err).Int64("window_id", id).Msg("[usage] could not reset the usage limit window")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to reset usage limit window"})
		return
	}
	c.JSON(http.StatusOK, window)
}

func (h *UsageHandler) GetCurrentUsageLimitStatus(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if h.limitService == nil {
		c.JSON(http.StatusOK, usagelimits.CheckResult{Allowed: true})
		return
	}
	// UNTRUSTED SUBJECT NOMINATION — CLOSED.
	//
	// The nomination channel is validated against the caller's MEMBERSHIPS rather
	// than trusted, which is the same membership validation Phase 3's P3
	// specifies and the same check the org-admin variants make through
	// orgContainment / policyInOrg (limits_scoped.go).
	//
	// Both halves of the old hole are closed, and they were different holes.
	// The HEADER channel (`X-Tokamak-Organization-ID`, `X-Tokamak-Team-ID`) no
	// longer exists in core at all: the gateway strips those headers inbound, so
	// they were only ever reachable by a direct cluster-internal call, and a
	// header nobody upstream authenticates is not a nomination but a forgery
	// channel. The QUERY channel stays, validated below, because it is the one a
	// multi-org caller legitimately uses; it was never shut before, since the
	// gateway forwards query strings untouched and this route had no policy
	// entry, so `?organization_id=<victim>` reached ResolveSubject and returned
	// that tenant's spend caps and consumption. The `/v1/usage` policy rows stop
	// the parameter reaching the AUTHORIZATION scope as well — but the rows alone
	// would not have closed this handler, because the parameter still arrives on
	// the request either way.
	//
	// The legacy team_id query remains accepted but never nominates a budget
	// subject. Only credential-bound team attribution is eligible here.
	// Organization budget administrators use the separately scoped workspace.
	//
	// The gateway's cross-module drift guard (server/caller_scope_headers_test.go)
	// walks core's source for X-Tokamak-*-ID reads; it now expects to find NONE,
	// and it proves its own pattern against a fixture so an empty result cannot be
	// the guard going quietly green. A new header read here would fail it.
	orgID, ok := h.currentStatusOrg(c, user.ID)
	if !ok {
		return
	}
	var teamID *uint
	if ar, exists := contract.AuthorizedRequestFromContext(c); exists && orgID != nil && uint(ar.Principal.OrgID) == *orgID { //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		teamID = usagetracking.PrincipalTeamID(c.Request.Context())
	}
	// Read-only preview of a default-team key. This separate, membership-checked
	// parameter never influences inference and preserves legacy team_id behavior.
	if raw := strings.TrimSpace(c.Query("budget_team_id")); raw != "" {
		id, valid := parseEntityFilter(c, "budget_team_id", raw)
		if !valid {
			return
		}
		if orgID == nil || h.teamService == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": "team budget preview unavailable"})
			return
		}
		t, err := h.teamService.GetTeam(c.Request.Context(), *orgID, id)
		if err != nil {
			responses.HandleError(c, err, "failed to resolve budget team")
			return
		}
		if t == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "team not found"})
			return
		}
		member, err := h.teamService.Membership(c.Request.Context(), t.ID, user.ID)
		if err != nil {
			responses.HandleError(c, err, "failed to check budget team membership")
			return
		}
		if member == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": "team budget previews require membership"})
			return
		}
		teamID = &id
	}
	subject := h.limitService.ResolveSubject(c.Request.Context(), user.ID, orgID, teamID)
	status, err := h.limitService.CurrentStatus(c.Request.Context(), usagelimits.CheckRequest{
		Subject: subject,
		Match: usagelimits.Match{
			Provider: c.Query("provider"),
			Model:    c.Query("model"),
			Source:   c.Query("source"),
		},
		Amount: usagelimits.Amount{Requests: 1},
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get usage limit status"})
		return
	}
	c.JSON(http.StatusOK, status)
}

// currentStatusOrg resolves which organization's spend caps and consumption
// GET /v1/usage/limits/current answers about, from the VERIFIED principal.
//
// It returns the nil-able org id ResolveSubject takes, plus false when it has
// already written a refusal.
//
// # Why a nomination is validated rather than dropped
//
// The org-admin variants take the active org and nothing else
// (requireActiveOrg + orgContainment). This route cannot: it is the member-facing
// read the dashboard calls, and a user who belongs to several organizations has a
// legitimate reason to ask about one that is not the one they last switched to —
// the same reason `?organization_id=` was accepted in the first place. Dropping
// the parameter outright would silently change what a multi-org caller sees
// rather than refusing them, which is the worse failure: they would read another
// org's caps as their own with no error to notice.
//
// So a nomination is answered only when the caller is a MEMBER
// (limitService.UserInOrg, the same predicate policyInOrg uses at user scope),
// and a miss is a 403 rather than a 404. A 403 is right here and would be wrong
// on the generation read: the subject of the refusal is the CALLER's membership,
// which they already know about, so it is not an oracle over anybody else's
// data — the same distinction requireActiveOrg already draws with "no active
// organization".
//
// # Why the ACTIVE org is checked too
//
// An UNNOMINATED request answers about the principal's active org, and that id
// is NOT proof of membership. The JWT's organization_id is the RBAC/analytics
// scope (PB-8) and it SURVIVES the user's removal from the org — auth keeps it
// and drops the billing subject, see docs/reference/billing.md on
// `principal_provisioning` — so a former member who simply omitted the query
// parameter used to read their old org's spend caps and consumption here with
// no membership check at all. The nominated branch verified the id the caller
// typed and then trusted the id the token carried, which is the same id from a
// less honest source. Both now go through UserInOrg.
//
// A stale ACTIVE org is not refused, it is DROPPED: nil lets ResolveSubject fall
// back to the caller's sole organization (ResolveSingleOrganizationForUser),
// which reads the caller's own live memberships and so was never the hole. A
// 403 is right for a nomination because the caller CHOSE that id; the active org
// was chosen by a token minted before the removal, and refusing a request that
// asked for nothing in particular would make the dashboard's default read fail
// for exactly the user who most needs to see their remaining org. When the same
// stale id is nominated explicitly it is refused like any other non-membership.
func (h *UsageHandler) currentStatusOrg(c *gin.Context, userID uint) (*uint, bool) {
	nominated := parseUintQuery(c, "organization_id")
	active := activeOrgIDFromContext(c)
	if nominated == nil {
		if active == 0 {
			return nil, true
		}
		member, ok := h.currentStatusMember(c, userID, active)
		if !ok {
			return nil, false
		}
		if !member {
			return nil, true
		}
		return &active, true
	}
	member, ok := h.currentStatusMember(c, userID, *nominated)
	if !ok {
		return nil, false
	}
	if !member {
		c.JSON(http.StatusForbidden, gin.H{"error": "organization is outside your access"})
		return nil, false
	}
	return nominated, true
}

// currentStatusMember is the one membership predicate both branches of
// currentStatusOrg share. It returns false in its second result when it has
// already written the refusal.
//
// A membership check that could not be answered is NOT a pass, on either
// branch: the nomination is an id the caller chose, and the active org is an id
// whose whole problem is that it may no longer be true.
func (h *UsageHandler) currentStatusMember(c *gin.Context, userID, orgID uint) (bool, bool) {
	member, err := h.limitService.UserInOrg(c.Request.Context(), userID, orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify organization access"})
		return false, false
	}
	return member, true
}

func parseInt64Path(c *gin.Context, name string) (int64, bool) {
	raw := strings.TrimSpace(c.Param(name))
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}
