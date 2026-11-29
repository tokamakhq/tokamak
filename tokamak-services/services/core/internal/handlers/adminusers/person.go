// person.go — the platform console's People directory and the page it opens
// on one person.
//
// Authorization: every route here is registered inside the /v1/admin group,
// which runs RequireAdmin, and the gateway's policy table gates the
// /v1/admin/users prefix on admin.users.manage. Nothing in this file lowers
// that bar, and nothing here is reachable org-scoped — the Platform ->
// Organization wall stays where it is, because these reads are ABOUT a person
// rather than about an organization's traffic.
//
// Shape: core answers identity, memberships, usage, failures, logins and the
// activity timeline from its own tables; auth answers keys, credential leases
// and suspension. The two halves are merged here, and the auth half is
// best-effort on every read — a People page with an unknown key column beats
// no People page at all.
package adminusers

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/authz"
	"tokamak/core/internal/domain/persondirectory"
	middleware "tokamak/core/internal/middleware"
)

// AuthDirectory is the consumer-side port for the auth facts the console
// shows. The production implementation is the HTTP client in
// internal/infra/auth, which the handler tree must not import at all (plan
// §5.7 depguard fence) — so the shapes are declared in domain/persondirectory
// and both sides refer to them there, the same way the RBAC admin port is
// stated in terms of domain/rbac types.
type AuthDirectory interface {
	UserAPIKeys(ctx context.Context, userID uint) ([]persondirectory.AuthAPIKey, error)
	UserSessions(ctx context.Context, userID uint) (persondirectory.AuthSessions, error)
	UserOrganizations(ctx context.Context, userID uint) ([]persondirectory.AuthOrg, error)
	DirectorySummaries(ctx context.Context, userIDs []uint) (map[uint]persondirectory.AuthSummary, error)
	AllDisabledUserIDs(ctx context.Context) (map[uint]bool, error)
	RevokeUserSessions(ctx context.Context, userID uint) (int64, error)
}

// PersonHandler serves the directory list, the person page and the audit
// reader.
type PersonHandler struct {
	directory *persondirectory.Service
	authDir   AuthDirectory
	audit     *audit.AdminAuditLogger
	access    authz.AccessReader
}

func NewPersonHandler(
	directory *persondirectory.Service,
	authDir AuthDirectory,
	auditLogger *audit.AdminAuditLogger,
	access authz.AccessReader,
) *PersonHandler {
	return &PersonHandler{directory: directory, authDir: authDir, audit: auditLogger, access: access}
}

// ── wire shapes ──────────────────────────────────────────────────────

type activityDTO struct {
	At     *time.Time `json:"at,omitempty"`
	Kind   string     `json:"kind,omitempty"`
	Client string     `json:"client,omitempty"`
}

type usageDTO struct {
	Requests     int64      `json:"requests"`
	Tokens       int64      `json:"tokens"`
	PromptTokens int64      `json:"prompt_tokens"`
	OutputTokens int64      `json:"output_tokens"`
	CostUSD      float64    `json:"cost_usd"`
	ActiveDays   int        `json:"active_days"`
	LastRequest  *time.Time `json:"last_request_at,omitempty"`
}

type errorsDTO struct {
	Total          int64   `json:"total"`
	Failed         int64   `json:"failed"`
	Rate           float64 `json:"rate"`
	DominantClass  string  `json:"dominant_class,omitempty"`
	DominantStatus int     `json:"dominant_status,omitempty"`
	WindowHours    int     `json:"window_hours"`
}

type membershipDTO struct {
	OrganizationID uint       `json:"organization_id"`
	PublicID       string     `json:"public_id,omitempty"`
	Name           string     `json:"name"`
	Slug           string     `json:"slug,omitempty"`
	Role           string     `json:"role,omitempty"`
	IsPersonal     bool       `json:"is_personal"`
	IsOwner        bool       `json:"is_owner"`
	JoinedAt       *time.Time `json:"joined_at,omitempty"`
}

type keysDTO struct {
	Total        int64      `json:"total"`
	Live         int64      `json:"live"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	FirstCreated *time.Time `json:"first_created_at,omitempty"`
	Known        bool       `json:"known"`
}

// personDTO is a SUPERSET of the DTO the old /v1/admin/users list returned.
// The original field names and types are kept exactly — both frontends read
// them and an older console must keep working against a newer core.
type personDTO struct {
	ID          string  `json:"id"`
	Email       *string `json:"email,omitempty"`
	Username    *string `json:"username,omitempty"`
	Name        *string `json:"name,omitempty"`
	Picture     *string `json:"picture,omitempty"`
	Object      string  `json:"object"`
	IsAdmin     bool    `json:"is_admin"`
	Enabled     bool    `json:"enabled"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	LastLoginAt *string `json:"last_login_at,omitempty"`

	// Added by the directory.
	Provider     string          `json:"provider,omitempty"`
	LastActivity activityDTO     `json:"last_activity"`
	LoginCount   int64           `json:"login_count"`
	Usage        usageDTO        `json:"usage"`
	Errors       errorsDTO       `json:"errors"`
	Spark        []int64         `json:"spark,omitempty"`
	Memberships  []membershipDTO `json:"memberships"`
	Keys         keysDTO         `json:"keys"`
	LiveSessions int64           `json:"live_sessions"`
	OrgCount     int64           `json:"org_count"`
	// PrimaryOrg is the organization the row's pill shows: a real company
	// wins over the auto-provisioned personal org, and "individual" is the
	// absence of any company rather than a kind of its own.
	PrimaryOrg         string `json:"primary_org,omitempty"`
	PrimaryOrgRole     string `json:"primary_org_role,omitempty"`
	PrimaryOrgPersonal bool   `json:"primary_org_is_personal"`
	// PlatformRoles are the person's direct platform-scope roles from auth;
	// null when auth did not answer (unknown), [] when they hold none.
	PlatformRoles []string `json:"platform_roles"`
	// OrgTeams is set only when the list is narrowed to one organization
	// (org_id): the person's teams there, with their tree path.
	OrgTeams []orgTeamRefDTO `json:"org_teams,omitempty"`
	// OrgDisabled / OrgDisabledAt are set only with org_id: whether the
	// person's membership in that organization is disabled, and since when.
	// A disabled member is listed only with include_disabled=true.
	OrgDisabled   *bool      `json:"org_disabled,omitempty"`
	OrgDisabledAt *time.Time `json:"org_disabled_at,omitempty"`
}

// ── the list ─────────────────────────────────────────────────────────

// ListUsers serves GET /v1/admin/users.
//
// Replaces the previous handler and keeps its contract: limit, offset, search
// and ids behave exactly as before, and every field the old response carried
// is still present with the same name. `enabled` is now honoured — it was
// accepted and silently ignored, so the console's Enabled / Disabled filter
// did nothing.
//
// @Summary      List people (platform directory)
// @Description  All filters are ANDed in SQL before pagination. org_id accepts the numeric id or the org public id; team_id (+ include_descendants) requires org_id and must belong to it; org_role is a comma list of owner, admin, billing_admin, member (owner = organizations.owner_id); platform_role is a comma list of platform role names and/or none, resolved from auth (502 when auth cannot answer).
// @Tags         Admin People
// @Produce      json
// @Param        limit                query  int     false  "Page size (max 200)"
// @Param        offset               query  int     false  "Offset"
// @Param        search               query  string  false  "Name, email or username"
// @Param        activity             query  string  false  "active_today | idle_14d | never_logged_in | never_requested | errors_24h"
// @Param        sort                 query  string  false  "last_active | created | requests | name"
// @Param        enabled              query  bool    false  "Only enabled (true) or suspended (false) accounts"
// @Param        personal_only        query  bool    false  "Only people in no company organization"
// @Param        org_id               query  string  false  "Organization id or public id"
// @Param        team_id              query  string  false  "Team id or public id (requires org_id)"
// @Param        include_descendants  query  bool    false  "With team_id: include sub-teams"
// @Param        org_role             query  string  false  "Comma list: owner,admin,billing_admin,member"
// @Param        platform_role        query  string  false  "Comma list of platform roles and/or none"
// @Param        include_disabled     query  bool    false  "With org_id: also list members disabled in that organization (rows carry org_disabled / org_disabled_at)"
// @Success      200  {object}  map[string]interface{}
// @Failure      400  {object}  map[string]interface{}
// @Failure      502  {object}  map[string]interface{}
// @Router       /v1/admin/users [get]
func (h *PersonHandler) ListUsers(c *gin.Context) {
	if h == nil || h.directory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "directory unavailable"})
		return
	}
	ctx := c.Request.Context()

	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	window := parseWindow(c)

	q := persondirectory.ListQuery{
		Limit:        limit,
		Offset:       offset,
		Search:       strings.TrimSpace(c.Query("search")),
		Activity:     strings.TrimSpace(c.Query("activity")),
		Sort:         strings.TrimSpace(c.Query("sort")),
		PersonalOnly: isTruthy(c.Query("personal_only")),
		Window:       window,
	}
	if ids := explicitPersonIDs(c); len(ids) > 0 {
		h.listUsersByID(c, ids, window)
		return
	}
	// org_id (numeric or public id), team_id, include_descendants, org_role
	// and platform_role — person_filters.go.
	emptyFilter, ok := h.applyDirectoryFilters(c, &q)
	if !ok {
		return
	}

	// Suspension lives in auth, so the filter needs auth's complete suspended
	// set BEFORE the query runs — see ListQuery.Suspended. An auth that
	// cannot answer means the filter cannot be honoured, and silently
	// returning an unfiltered page under a filtered heading would be a wrong
	// answer rather than a missing one, so it is reported instead. This is
	// the one read on this page that does not degrade.
	if raw := strings.TrimSpace(c.Query("enabled")); raw != "" {
		if h.authDir == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth service not configured"})
			return
		}
		disabled, derr := h.authDir.AllDisabledUserIDs(ctx)
		if derr != nil {
			c.JSON(http.StatusBadGateway, gin.H{
				"error": "cannot apply the enabled filter: auth did not answer which accounts are suspended",
			})
			return
		}
		suspended := !isTruthy(raw)
		q.Suspended = &suspended
		q.SuspendedIDs = make([]uint, 0, len(disabled))
		for id := range disabled {
			q.SuspendedIDs = append(q.SuspendedIDs, id)
		}
		// Deterministic order keeps the generated SQL stable across requests,
		// which matters for statement caching and for readable logs.
		sort.Slice(q.SuspendedIDs, func(i, j int) bool { return q.SuspendedIDs[i] < q.SuspendedIDs[j] })
	}

	var result persondirectory.ListResult
	if emptyFilter {
		result.People = []persondirectory.Person{}
	} else {
		var err error
		result, err = h.directory.List(ctx, q)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list users"})
			return
		}
	}
	h.writePeoplePage(c, result, window)
}

// listUsersByID is the by-id lookup the old handler supported: a caller asking
// for specific people gets exactly those, unpaged and unfiltered. It answers
// before any list filter is resolved, so a filter parameter that needs auth
// (platform_role) or names an unknown org cannot fail a lookup that ignores
// it anyway.
func (h *PersonHandler) listUsersByID(c *gin.Context, ids []uint, window persondirectory.Window) {
	var result persondirectory.ListResult
	for _, id := range ids {
		p, err := h.directory.Detail(c.Request.Context(), id, window)
		if err != nil || p == nil {
			continue
		}
		result.People = append(result.People, p.Person)
	}
	result.Total = int64(len(result.People))
	h.writePeoplePage(c, result, window)
}

func (h *PersonHandler) writePeoplePage(c *gin.Context, result persondirectory.ListResult, window persondirectory.Window) {
	people := h.mergeAuthFacts(c.Request.Context(), result.People)
	c.JSON(http.StatusOK, gin.H{
		"data":  people,
		"total": result.Total,
		"window": gin.H{
			"start": window.Start.Format(time.RFC3339),
			"end":   window.End.Format(time.RFC3339),
		},
	})
}

// explicitPersonIDs parses the `ids` by-id lookup parameter.
func explicitPersonIDs(c *gin.Context) []uint {
	var ids []uint
	if raw := strings.TrimSpace(c.Query("ids")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if id, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
				ids = append(ids, uint(id))
			}
		}
	}
	return ids
}

// mergeAuthFacts folds auth's per-user roll-up into the rows and converts to
// the wire shape. A failing auth leaves Keys.Known false, which the console
// renders as "—" rather than as zero keys.
func (h *PersonHandler) mergeAuthFacts(ctx context.Context, people []persondirectory.Person) []personDTO {
	ids := make([]uint, 0, len(people))
	for i := range people {
		ids = append(ids, people[i].ID)
	}
	var summaries map[uint]persondirectory.AuthSummary
	if h.authDir != nil && len(ids) > 0 {
		if s, err := h.authDir.DirectorySummaries(ctx, ids); err == nil {
			summaries = s
		}
	}

	out := make([]personDTO, 0, len(people))
	for i := range people {
		p := people[i]
		dto := toPersonDTO(p)
		if s, ok := summaries[p.ID]; ok {
			dto.Enabled = !s.Disabled
			dto.IsAdmin = s.PlatformAdmin
			dto.PlatformRoles = s.PlatformRoles
			dto.Keys = keysDTO{
				Total:        s.KeysTotal,
				Live:         s.KeysLive,
				LastUsedAt:   s.LastKeyUsedAt,
				FirstCreated: s.FirstKeyCreatedAt,
				Known:        true,
			}
			dto.LiveSessions = s.LiveSessions
			dto.OrgCount = s.OrgCount
			if dto.PrimaryOrg == "" {
				dto.PrimaryOrg = s.PrimaryOrgName
				dto.PrimaryOrgRole = s.PrimaryOrgRole
				dto.PrimaryOrgPersonal = s.PrimaryOrgPersonal
			}
		}
		out = append(out, dto)
	}
	return out
}

// ── the person page ──────────────────────────────────────────────────

// GetUser serves GET /v1/admin/users/:id — the endpoint that used to answer
// 501 Not Implemented.
func (h *PersonHandler) GetUser(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	window := parseWindow(c)

	detail, err := h.directory.Detail(ctx, userID, window)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load user"})
		return
	}
	if detail == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}

	dto := h.mergeAuthFacts(ctx, []persondirectory.Person{detail.Person})[0]

	// Auth's mirror of the memberships, reported alongside core's own rather
	// than instead of it: when the two disagree the operator is looking at a
	// sync gap, and collapsing them would hide exactly the fault they came to
	// find.
	var authOrgs []persondirectory.AuthOrg
	if h.authDir != nil {
		authOrgs, _ = h.authDir.UserOrganizations(ctx, userID)
	}

	body := gin.H{
		"user":               dto,
		"organizations":      dto.Memberships,
		"auth_organizations": authOrgs,
		"daily":              detail.Daily,
		"breakdown":          detail.Breakdown,
		"window": gin.H{
			"start": window.Start.Format(time.RFC3339),
			"end":   window.End.Format(time.RFC3339),
		},
	}
	if detail.LoginHistoryFrom != nil {
		body["login_history_from"] = detail.LoginHistoryFrom.Format(time.RFC3339)
	}
	c.JSON(http.StatusOK, body)
}

// ListUserAPIKeys serves GET /v1/admin/users/:id/api-keys.
func (h *PersonHandler) ListUserAPIKeys(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	if h.authDir == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth service not configured"})
		return
	}
	keys, err := h.authDir.UserAPIKeys(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to load api keys from auth"})
		return
	}
	if keys == nil {
		keys = []persondirectory.AuthAPIKey{}
	}
	c.JSON(http.StatusOK, gin.H{"data": keys, "total": len(keys)})
}

// ListUserSessions serves GET /v1/admin/users/:id/sessions.
func (h *PersonHandler) ListUserSessions(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	if h.authDir == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth service not configured"})
		return
	}
	ctx := c.Request.Context()
	sessions, err := h.authDir.UserSessions(ctx, userID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to load sessions from auth"})
		return
	}
	if sessions.Sessions == nil {
		sessions.Sessions = []persondirectory.AuthSession{}
	}
	if sessions.CLILogins == nil {
		sessions.CLILogins = []persondirectory.AuthCLILogin{}
	}

	// Core's own login history is the durable half of this answer: auth keeps
	// leases, core keeps the record that a session began. Returned together
	// so the tab reads as one story.
	logins, _ := h.directory.ListLoginEvents(ctx, userID, parseWindow(c), 100)
	history := make([]gin.H, 0, len(logins))
	for _, l := range logins {
		history = append(history, gin.H{
			"at":          l.OccurredAt.Format(time.RFC3339),
			"method":      l.Method,
			"provider":    l.Provider,
			"client_name": l.ClientName,
			"ip_hash":     l.IPHash,
			"user_agent":  l.UserAgent,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"data":          sessions.Sessions,
		"live":          sessions.Live,
		"cli_logins":    sessions.CLILogins,
		"cli_ephemeral": true,
		"login_history": history,
	})
}

// RevokeUserSessions serves POST /v1/admin/users/:id/sessions/revoke.
//
// The one mutation in this file. Audited, and self-targeting is refused for
// the same reason self-deactivation is: an operator who signed themselves out
// would lose the session they need to undo it.
func (h *PersonHandler) RevokeUserSessions(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	if h.authDir == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth service not configured"})
		return
	}
	if principal, found := middleware.PrincipalFromContext(c); found {
		if selfID, perr := strconv.ParseUint(principal.ID, 10, 64); perr == nil && uint(selfID) == userID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot revoke your own sessions"})
			return
		}
	}

	revoked, err := h.authDir.RevokeUserSessions(c.Request.Context(), userID)
	if err != nil {
		h.logAudit(c, "revoke_user_sessions", "user", fmt.Sprintf("%d", userID),
			gin.H{"revoked": 0}, http.StatusBadGateway, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to revoke sessions"})
		return
	}
	h.logAudit(c, "revoke_user_sessions", "user", fmt.Sprintf("%d", userID),
		gin.H{"revoked": revoked}, http.StatusOK, nil)
	c.JSON(http.StatusOK, gin.H{"revoked": revoked})
}

// GetUserUsage serves GET /v1/admin/users/:id/usage.
func (h *PersonHandler) GetUserUsage(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	window := parseWindow(c)

	detail, err := h.directory.Detail(ctx, userID, window)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load usage"})
		return
	}
	if detail == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"usage":     toUsageDTO(detail.Person.Usage),
		"errors":    toErrorsDTO(detail.Person.Errors),
		"daily":     detail.Daily,
		"breakdown": detail.Breakdown,
		// Every figure above is METERED — core's own token_usage, the billing
		// authority. Client-reported Insights telemetry measures something else
		// and is never blended in.
		"basis": "metered",
		"window": gin.H{
			"start": window.Start.Format(time.RFC3339),
			"end":   window.End.Format(time.RFC3339),
		},
	})
}

// GetUserActivity serves GET /v1/admin/users/:id/activity.
func (h *PersonHandler) GetUserActivity(c *gin.Context) {
	userID, ok := pathUserID(c)
	if !ok {
		return
	}
	window := parseWindow(c)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))

	var kinds []string
	if raw := strings.TrimSpace(c.Query("kinds")); raw != "" {
		kinds = strings.Split(raw, ",")
	}

	events, err := h.directory.Timeline(c.Request.Context(), userID, window, kinds, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load activity"})
		return
	}
	if events == nil {
		events = []persondirectory.ActivityEvent{}
	}
	c.JSON(http.StatusOK, gin.H{
		"data":  events,
		"total": len(events),
		"window": gin.H{
			"start": window.Start.Format(time.RFC3339),
			"end":   window.End.Format(time.RFC3339),
		},
	})
}

// DirectoryStats serves GET /v1/admin/directory/stats — the header strip.
//
// Mounted under /directory rather than /users/stats on purpose: a static
// segment sitting beside the :id wildcard is the kind of route pair that
// resolves differently depending on registration order, and "stats" is a
// plausible user id shape to a router that gets it wrong.
func (h *PersonHandler) DirectoryStats(c *gin.Context) {
	stats, err := h.directory.Stats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load directory stats"})
		return
	}
	body := gin.H{
		"total":           stats.Total,
		"active_today":    stats.ActiveToday,
		"idle_14d":        stats.Idle14d,
		"never_requested": stats.NeverRequested,
		"never_logged_in": stats.NeverLoggedIn,
		"errors_24h":      stats.WithErrors24h,
	}
	// Suspended accounts are auth's count; absent when auth cannot be
	// reached, so the tile says "unknown" instead of "none".
	if h.authDir != nil {
		if disabled, err := h.authDir.AllDisabledUserIDs(c.Request.Context()); err == nil {
			body["disabled"] = len(disabled)
			body["enabled"] = stats.Total - int64(len(disabled))
		}
	}
	c.JSON(http.StatusOK, body)
}

// ListAudit serves GET /v1/admin/audit.
//
// The core audit_logs table has been written since the schema and read
// by nothing: every impersonation, suspension, role change, platform-setting
// edit and Claude-pool action went into a table with no reader. This is that
// reader.
func (h *PersonHandler) ListAudit(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	q := persondirectory.AuditQuery{
		Actor:      strings.TrimSpace(c.Query("actor")),
		Action:     strings.TrimSpace(c.Query("action")),
		Resource:   strings.TrimSpace(c.Query("resource_type")),
		ResourceID: strings.TrimSpace(c.Query("resource_id")),
		Limit:      limit,
		Offset:     offset,
	}
	if t, ok := parseTime(c.Query("from")); ok {
		q.From = t
	}
	if t, ok := parseTime(c.Query("to")); ok {
		q.To = t
	}

	entries, total, err := h.directory.ListAudit(c.Request.Context(), q)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list audit log"})
		return
	}
	if entries == nil {
		entries = []persondirectory.AuditEntry{}
	}
	c.JSON(http.StatusOK, gin.H{"data": entries, "total": total})
}

// ── helpers ──────────────────────────────────────────────────────────

func (h *PersonHandler) logAudit(c *gin.Context, action, resourceType, resourceID string, payload any, status int, err error) {
	if h == nil || h.audit == nil {
		return
	}
	principal, _ := middleware.PrincipalFromContext(c)
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{
		AdminUserID: principal.ID,
		AdminEmail:  principal.Email,
		Action:      action,
		Resource:    resourceType,
		ResourceID:  resourceID,
		Payload:     payload,
		StatusCode:  status,
		IPAddress:   c.ClientIP(),
		UserAgent:   c.Request.UserAgent(),
		Error:       err,
	})
}

func pathUserID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user ID"})
		return 0, false
	}
	return uint(id), true
}

// parseWindow reads the period every count on the page is measured over.
// Accepts either explicit start_date / end_date, or a `window` shorthand
// ("7d", "30d", "90d"). Defaults to 30 days.
func parseWindow(c *gin.Context) persondirectory.Window {
	end := time.Now().UTC()
	start := end.AddDate(0, 0, -30)

	if raw := strings.TrimSpace(c.Query("window")); raw != "" {
		if days, err := strconv.Atoi(strings.TrimSuffix(raw, "d")); err == nil && days > 0 {
			if days > 92 {
				days = 92
			}
			start = end.AddDate(0, 0, -days)
		}
	}
	if t, ok := parseTime(c.Query("start_date")); ok {
		start = t
	}
	if t, ok := parseTime(c.Query("end_date")); ok {
		end = t
	}
	if !start.Before(end) {
		start = end.AddDate(0, 0, -30)
	}
	return persondirectory.Window{Start: start, End: end}
}

// parseTime accepts RFC3339 and bare dates, the two shapes the console sends.
func parseTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func isTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func toPersonDTO(p persondirectory.Person) personDTO {
	dto := personDTO{
		ID:        fmt.Sprintf("%d", p.ID),
		Object:    "user",
		Enabled:   true,
		CreatedAt: p.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt: p.CreatedAt.Format("2006-01-02T15:04:05Z"),
		Provider:  p.Provider,
		LastActivity: activityDTO{
			At:     p.LastActivity.At,
			Kind:   p.LastActivity.Kind,
			Client: p.LastActivity.Client,
		},
		LoginCount:  p.LoginCount,
		Usage:       toUsageDTO(p.Usage),
		Errors:      toErrorsDTO(p.Errors),
		Spark:       p.Spark,
		Memberships: toMembershipDTOs(p.Memberships),
	}
	if p.OrgTeams != nil {
		dto.OrgTeams = toOrgTeamRefDTOs(p.OrgTeams)
	}
	if p.OrgState != nil {
		disabled := p.OrgState.Disabled
		dto.OrgDisabled = &disabled
		dto.OrgDisabledAt = p.OrgState.DisabledAt
	}
	if p.Email != "" {
		v := p.Email
		dto.Email = &v
	}
	if p.Username != "" {
		v := p.Username
		dto.Username = &v
	}
	if p.Name != "" {
		v := p.Name
		dto.Name = &v
	}
	if p.Picture != "" {
		v := p.Picture
		dto.Picture = &v
	}
	if p.LastLoginAt != nil {
		v := p.LastLoginAt.Format("2006-01-02T15:04:05Z")
		dto.LastLoginAt = &v
	}
	// Core's own memberships decide the pill; auth's roll-up only fills it
	// when core has none, so a row never claims an organization core cannot
	// corroborate.
	for _, m := range p.Memberships {
		if !m.IsPersonal {
			dto.PrimaryOrg = m.Name
			dto.PrimaryOrgRole = m.Role
			dto.PrimaryOrgPersonal = false
			break
		}
	}
	if dto.PrimaryOrg == "" && len(p.Memberships) > 0 {
		dto.PrimaryOrg = p.Memberships[0].Name
		dto.PrimaryOrgRole = p.Memberships[0].Role
		dto.PrimaryOrgPersonal = p.Memberships[0].IsPersonal
	}
	dto.OrgCount = int64(len(p.Memberships))
	return dto
}

func toUsageDTO(u persondirectory.UsageStat) usageDTO {
	return usageDTO{
		Requests:     u.Requests,
		Tokens:       u.Tokens,
		PromptTokens: u.PromptTokens,
		OutputTokens: u.OutputTokens,
		CostUSD:      u.CostUSD,
		ActiveDays:   u.ActiveDays,
		LastRequest:  u.LastRequest,
	}
}

func toErrorsDTO(e persondirectory.ErrorStat) errorsDTO {
	return errorsDTO{
		Total:          e.Total,
		Failed:         e.Failed,
		Rate:           e.Rate(),
		DominantClass:  e.DominantClass,
		DominantStatus: e.DominantStatus,
		WindowHours:    24,
	}
}

func toMembershipDTOs(in []persondirectory.Membership) []membershipDTO {
	out := make([]membershipDTO, 0, len(in))
	for _, m := range in {
		out = append(out, membershipDTO{
			OrganizationID: m.OrganizationID,
			PublicID:       m.PublicID,
			Name:           m.Name,
			Slug:           m.Slug,
			Role:           m.Role,
			IsPersonal:     m.IsPersonal,
			IsOwner:        m.IsOwner,
			JoinedAt:       m.JoinedAt,
		})
	}
	return out
}
