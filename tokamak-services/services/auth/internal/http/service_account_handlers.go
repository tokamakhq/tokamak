package httpapi

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	authrbac "tokamak/auth/internal/domain/rbac"
	"tokamak/auth/internal/domain/serviceaccount"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract"
	"tokamak/contract/insightsaccess"
)

// Agents on service accounts over HTTP.
//
//	GET    /auth/service-accounts                       list (view)
//	POST   /auth/service-accounts                       create + first key (manage the requested owner)
//	GET    /auth/service-accounts/{id}                  one agent (view)
//	PATCH  /auth/service-accounts/{id}                  edit, CAS on expected_revision (manage)
//	DELETE /auth/service-accounts/{id}                  revoke keys, soft delete (manage)
//	POST   /auth/service-accounts/{id}/disable|enable   (manage)
//	GET    /auth/service-accounts/{id}/keys             (manage)
//	POST   /auth/service-accounts/{id}/keys             one-time secret (manage)
//	DELETE /auth/service-accounts/{id}/keys/{keyId}     revoke (manage)
//	GET    /auth/service-accounts/{id}/activity         audit trail (manage)
//
// View is org.members.view (every member) or any agent authority. Manage
// follows the agent's owner (serviceaccount.Authority): an organization agent
// needs org.agents.manage (org owner/admin); a team's agent needs that or
// team.admin at that exact team (the team's owner/admin). The service
// enforces it per agent; responses carry can_manage so the UI follows it.
//
// Everything acts in the caller's ACTIVE organization, the org the gateway
// and web client agree on, and is checked here against auth's own RBAC store.
// Platform standing never satisfies an org check (the wall). An agent id from
// another organization reads as 404. Nothing returns a secret except the
// create responses, once, and nothing returns a key hash.

const permOrgMembersView = serviceaccount.PermView

type serviceAccountCreator struct {
	Name string `json:"name,omitempty"`
	Left bool   `json:"left_organization"`
}

type serviceAccountResponse struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Description string                `json:"description"`
	TeamID      int64                 `json:"team_id,omitempty"`
	Status      string                `json:"status"`
	Revision    int64                 `json:"revision"`
	ActiveKeys  int                   `json:"active_keys"`
	LastUsedAt  *time.Time            `json:"last_used_at,omitempty"`
	CreatedAt   time.Time             `json:"created_at"`
	UpdatedAt   time.Time             `json:"updated_at"`
	DisabledAt  *time.Time            `json:"disabled_at,omitempty"`
	CreatedBy   serviceAccountCreator `json:"created_by"`
	// CanManage reports whether the caller may change this agent, its keys
	// and its lifecycle (the agent's owner decides who may; see Authority).
	CanManage bool `json:"can_manage"`
	// PrincipalUserID is the backing principal's numeric id, the value
	// token_usage.user_id carries for this agent's requests. The Agents page
	// filters usage with it, including the clients seen on its keys.
	PrincipalUserID int64 `json:"principal_user_id"`
	// CaptureMode is the agent's data-capture ceiling: inherit,
	// metadata_only or off.
	CaptureMode string `json:"capture_mode"`
}

type serviceAccountKeyResponse struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Suffix     string     `json:"suffix"`
	Kind       string     `json:"kind"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type createServiceAccountRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	TeamID      int64  `json:"team_id"`
	CaptureMode string `json:"capture_mode"`
	FirstKey    *struct {
		Name          string `json:"name"`
		ExpiresInDays int    `json:"expires_in_days"`
	} `json:"first_key"`
}

type updateServiceAccountRequest struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	Name             *string `json:"name"`
	Description      *string `json:"description"`
	CaptureMode      *string `json:"capture_mode"`
}

type createServiceAccountKeyRequest struct {
	Name          string `json:"name"`
	ExpiresInDays int    `json:"expires_in_days"`
}

func toServiceAccountResponse(a serviceaccount.Account, authority serviceaccount.Authority) serviceAccountResponse {
	return serviceAccountResponse{
		CanManage: authority.CanManage(a),
		ID:        a.PublicID, Name: a.Name, Description: a.Description, TeamID: a.TeamID,
		Status: a.Status(), Revision: a.Revision, ActiveKeys: a.ActiveKeys, LastUsedAt: a.LastUsedAt,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, DisabledAt: a.DisabledAt,
		CreatedBy:       serviceAccountCreator{Name: a.CreatedByName, Left: a.CreatedByLeft},
		PrincipalUserID: a.PrincipalUserID,
		CaptureMode:     a.CaptureMode.Stored(),
	}
}

func toServiceAccountKeyResponse(k apikey.Key, now time.Time) serviceAccountKeyResponse {
	status := "active"
	switch {
	case k.RevokedAt != nil:
		status = "revoked"
	case k.DisabledAt != nil:
		status = "disabled"
	case !k.ExpiresAt.After(now):
		status = "expired"
	}
	return serviceAccountKeyResponse{
		ID: k.ID, Name: k.Name, Prefix: k.Prefix, Suffix: k.Suffix, Kind: string(k.Kind), Status: status,
		CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt,
	}
}

// serviceAccountPath splits /auth/service-accounts[/{id}[/{action}[/{keyId}]]].
func serviceAccountPath(path string) (id, action, keyID string, ok bool) {
	var rest string
	switch {
	case path == "/auth/service-accounts" || path == "/api/auth/service-accounts":
		return "", "", "", true
	case strings.HasPrefix(path, "/auth/service-accounts/"):
		rest = strings.TrimPrefix(path, "/auth/service-accounts/")
	case strings.HasPrefix(path, "/api/auth/service-accounts/"):
		rest = strings.TrimPrefix(path, "/api/auth/service-accounts/")
	default:
		return "", "", "", false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" || len(parts) > 3 {
		return "", "", "", false
	}
	id = parts[0]
	if len(parts) >= 2 {
		action = parts[1]
	}
	if len(parts) == 3 {
		if action != "keys" || parts[2] == "" {
			return "", "", "", false
		}
		keyID = parts[2]
	}
	return id, action, keyID, true
}

// handleServiceAccountRoutes dispatches the agent surface.
func handleServiceAccountRoutes(c *gin.Context, authz *authorizer, svc *application.ServiceAccountService) bool {
	if svc == nil {
		return false
	}
	id, action, keyID, ok := serviceAccountPath(c.Request.URL.Path)
	if !ok {
		return false
	}
	m := c.Request.Method
	switch {
	case id == "" && m == http.MethodGet:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { listServiceAccounts(c, svc, cl) })
	case id == "" && m == http.MethodPost:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { createServiceAccount(c, svc, cl) })
	case action == "" && m == http.MethodGet:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { getServiceAccount(c, svc, cl, id) })
	case action == "" && m == http.MethodPatch:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { updateServiceAccount(c, svc, cl, id) })
	case action == "" && m == http.MethodDelete:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { deleteServiceAccount(c, svc, cl, id) })
	case (action == "disable" || action == "enable") && m == http.MethodPost:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { setServiceAccountDisabled(c, svc, cl, id, action == "disable") })
	case action == "keys" && keyID == "" && m == http.MethodGet:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { listServiceAccountKeys(c, svc, cl, id) })
	case action == "keys" && keyID == "" && m == http.MethodPost:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { createServiceAccountKey(c, svc, cl, id) })
	case action == "keys" && keyID != "" && m == http.MethodDelete:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { revokeServiceAccountKey(c, svc, cl, id, keyID) })
	case action == "activity" && m == http.MethodGet:
		withAgentCaller(c, authz, svc, func(cl agentCaller) { serviceAccountActivity(c, svc, cl, id) })
	default:
		return false
	}
	return true
}

type agentCaller struct {
	UserID    int64
	OrgID     int64
	Authority serviceaccount.Authority
	// Permissions are the caller's MCP-conveyable organization permissions
	// (usage and insights); an MCP token never carries more.
	Permissions []string
}

// withAgentCaller resolves the caller, their active organization and their
// agent authority there, then runs next — or answers 401/403/400 and does
// not. It admits anyone who may VIEW agents; whether the caller may change a
// given agent is decided per agent by the service from cl.Authority.
func withAgentCaller(c *gin.Context, authz *authorizer, svc *application.ServiceAccountService, next func(agentCaller)) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if authz == nil || authz.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return
	}
	orgID := user.ActiveOrganizationID
	if orgID <= 0 {
		if identity, _, err := authz.storeIdentity(c.Request.Context(), c.Request.Header); err == nil {
			orgID = authz.withDefaultActiveOrg(c.Request.Context(), identity).organizationID()
		}
	}
	if orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no active organization", "code": "organization_required"})
		return
	}
	snapshot, err := authz.permissionSnapshot(c.Request.Context(), c.Request.Header)
	if err != nil {
		status := http.StatusBadGateway
		if credentialRejected(err) {
			status = http.StatusUnauthorized
		}
		c.JSON(status, gin.H{"error": "permission snapshot unavailable"})
		return
	}
	scope := contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}
	authority, err := svc.Authority(c.Request.Context(), orgID,
		authrbac.Can(snapshot, scope, serviceaccount.PermManage), teamAdminIDs(snapshot))
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	if !authority.Any() && !authrbac.Can(snapshot, scope, permOrgMembersView) {
		c.JSON(http.StatusForbidden, gin.H{"error": "agents are visible to members of the organization", "code": "permission_denied"})
		return
	}
	permissions := []string{}
	for _, permission := range []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission} {
		if authrbac.Can(snapshot, scope, permission) {
			permissions = append(permissions, permission)
		}
	}
	next(agentCaller{UserID: user.ID, OrgID: orgID, Authority: authority, Permissions: permissions})
}

// teamAdminIDs lists the teams where the snapshot holds team.admin, in any
// organization; the service narrows them to the active one. Exact buckets
// only: a parent team's admin is not an admin of its sub-teams.
func teamAdminIDs(snapshot authrbac.Snapshot) []int64 {
	var out []int64
	for key, perms := range snapshot.Permissions {
		raw, ok := strings.CutPrefix(key, string(contract.ScopeTeam)+":")
		if !ok || !perms[serviceaccount.PermTeamManage] {
			continue
		}
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// manageableTeamIDs is the sorted team list a caller below organization
// standing may create agents in; empty for an org owner/admin, who reach
// every team.
func manageableTeamIDs(a serviceaccount.Authority) []int64 {
	out := []int64{}
	if a.Organization {
		return out
	}
	for id := range a.Teams {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func listServiceAccounts(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller) {
	accounts, err := svc.List(c.Request.Context(), cl.OrgID)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	out := make([]serviceAccountResponse, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, toServiceAccountResponse(a, cl.Authority))
	}
	c.JSON(http.StatusOK, gin.H{
		"organization_id": cl.OrgID,
		// can_manage: the caller may create an agent somewhere. Which owners
		// they may pick: the organization when can_manage_org_agents, else
		// only manageable_team_ids.
		"can_manage":            cl.Authority.Any(),
		"can_manage_org_agents": cl.Authority.Organization,
		"manageable_team_ids":   manageableTeamIDs(cl.Authority),
		"agents":                out,
	})
}

func createServiceAccount(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller) {
	var req createServiceAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body", "code": "invalid_request"})
		return
	}
	in := application.CreateServiceAccountInput{
		OrganizationID: cl.OrgID, ActorID: cl.UserID, Authority: cl.Authority,
		Name: req.Name, Description: req.Description, TeamID: req.TeamID, CaptureMode: req.CaptureMode,
	}
	if req.FirstKey != nil {
		if !validExpiryDays(req.FirstKey.ExpiresInDays) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "expires_in_days must be between 1 and 365", "code": "invalid_expiry"})
			return
		}
		in.FirstKeyName = strings.TrimSpace(req.FirstKey.Name)
		if in.FirstKeyName == "" {
			in.FirstKeyName = "default"
		}
		in.KeyTTL = time.Duration(req.FirstKey.ExpiresInDays) * 24 * time.Hour
	}
	created, err := svc.Create(c.Request.Context(), in)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	resp := gin.H{"agent": toServiceAccountResponse(created.Account, cl.Authority)}
	if created.Key != nil {
		resp["key"] = toServiceAccountKeyResponse(*created.Key, time.Now())
		resp["secret"] = created.Secret
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, resp)
}

func getServiceAccount(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	a, err := svc.Get(c.Request.Context(), cl.OrgID, id)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"agent": toServiceAccountResponse(a, cl.Authority), "can_manage": cl.Authority.CanManage(a)})
}

func updateServiceAccount(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	var req updateServiceAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body", "code": "invalid_request"})
		return
	}
	if req.ExpectedRevision == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected_revision is required", "code": "invalid_request"})
		return
	}
	a, err := svc.Update(c.Request.Context(), cl.OrgID, id, cl.UserID, cl.Authority, application.UpdateServiceAccountInput{
		ExpectedRevision: *req.ExpectedRevision, Name: req.Name, Description: req.Description,
		CaptureMode: req.CaptureMode,
	})
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"agent": toServiceAccountResponse(a, cl.Authority)})
}

func deleteServiceAccount(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	if err := svc.Delete(c.Request.Context(), cl.OrgID, id, cl.UserID, cl.Authority); err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func setServiceAccountDisabled(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string, disabled bool) {
	a, err := svc.SetDisabled(c.Request.Context(), cl.OrgID, id, disabled, cl.UserID, cl.Authority)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"agent": toServiceAccountResponse(a, cl.Authority)})
}

func listServiceAccountKeys(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	keys, err := svc.ListKeys(c.Request.Context(), cl.OrgID, id, cl.Authority)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	now := time.Now()
	out := make([]serviceAccountKeyResponse, 0, len(keys))
	for _, k := range keys {
		out = append(out, toServiceAccountKeyResponse(k, now))
	}
	c.JSON(http.StatusOK, gin.H{"keys": out})
}

func createServiceAccountKey(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	var req createServiceAccountKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body", "code": "invalid_request"})
		return
	}
	if !validExpiryDays(req.ExpiresInDays) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expires_in_days must be between 1 and 365", "code": "invalid_expiry"})
		return
	}
	key, secret, err := svc.CreateKey(c.Request.Context(), cl.OrgID, id, cl.UserID, cl.Authority, req.Name,
		time.Duration(req.ExpiresInDays)*24*time.Hour)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, gin.H{"key": toServiceAccountKeyResponse(key, time.Now()), "secret": secret})
}

func revokeServiceAccountKey(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id, keyID string) {
	if err := svc.RevokeKey(c.Request.Context(), cl.OrgID, id, keyID, cl.UserID, cl.Authority); err != nil {
		writeServiceAccountError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func serviceAccountActivity(c *gin.Context, svc *application.ServiceAccountService, cl agentCaller, id string) {
	events, err := svc.Activity(c.Request.Context(), cl.OrgID, id, cl.Authority)
	if err != nil {
		writeServiceAccountError(c, err)
		return
	}
	if events == nil {
		events = []authpostgres.ServiceAccountEvent{}
	}
	c.JSON(http.StatusOK, gin.H{"events": events})
}

// validExpiryDays admits 0 (the default lifetime) or 1–365 days. The service
// still clamps to the platform's key TTL ceiling.
func validExpiryDays(days int) bool { return days >= 0 && days <= 365 }

func writeServiceAccountError(c *gin.Context, err error) {
	type mapped struct {
		status int
		code   string
	}
	table := []struct {
		target error
		out    mapped
	}{
		{serviceaccount.ErrInvalidName, mapped{http.StatusBadRequest, "invalid_name"}},
		{serviceaccount.ErrInvalidDescription, mapped{http.StatusBadRequest, "invalid_description"}},
		{serviceaccount.ErrInvalidCaptureMode, mapped{http.StatusBadRequest, "invalid_capture_mode"}},
		{serviceaccount.ErrTeamNotInOrg, mapped{http.StatusBadRequest, "team_not_in_organization"}},
		{serviceaccount.ErrNameTaken, mapped{http.StatusConflict, "name_taken"}},
		{serviceaccount.ErrNotFound, mapped{http.StatusNotFound, "agent_not_found"}},
		{serviceaccount.ErrKeyNotFound, mapped{http.StatusNotFound, "key_not_found"}},
		{serviceaccount.ErrUnavailable, mapped{http.StatusConflict, "agent_unavailable"}},
		{serviceaccount.ErrRevisionStale, mapped{http.StatusConflict, "revision_stale"}},
		{serviceaccount.ErrKeyLimit, mapped{http.StatusConflict, "key_limit"}},
		{serviceaccount.ErrOrgAgentNotPermitted, mapped{http.StatusForbidden, "permission_denied"}},
		{serviceaccount.ErrTeamAgentNotPermitted, mapped{http.StatusForbidden, "permission_denied"}},
		{apikey.ErrIssuanceRate, mapped{http.StatusTooManyRequests, "issuance_rate"}},
		{apikey.ErrInvalidRequest, mapped{http.StatusBadRequest, "invalid_request"}},
		{application.ErrAuthDisabled, mapped{http.StatusServiceUnavailable, "auth_disabled"}},
	}
	for _, row := range table {
		if errors.Is(err, row.target) {
			c.JSON(row.out.status, gin.H{"error": err.Error(), "code": row.out.code})
			return
		}
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "agent request failed", "code": "internal_error"})
}

// refuseServicePrincipal keeps agent keys off every account route. An agent
// key calls models through the gateway; it must not mint keys, read
// identities, switch organizations or administer anything. Only the
// credential-check endpoints the gateway itself calls stay open to it.
func refuseServicePrincipal(c *gin.Context, store *authpostgres.Store) bool {
	if store == nil {
		return false
	}
	path, method := c.Request.URL.Path, c.Request.Method
	if strings.Contains(path, "/internal/") ||
		(method == http.MethodPost && (path == "/api/auth/authorize" || path == "/api/auth/validate-api-key" || path == "/auth/validate-api-key")) ||
		(method == http.MethodGet && (path == "/api/auth/identity" || path == "/v1/me/identity")) {
		return false
	}
	raw := strings.TrimSpace(c.Request.Header.Get("X-API-Key"))
	if raw == "" {
		raw = bearerToken(c.Request.Header.Get("Authorization"))
	}
	isAgent, err := store.IsServiceAccountKey(c.Request.Context(), raw)
	if err != nil || !isAgent {
		return false
	}
	c.JSON(http.StatusForbidden, gin.H{"error": serviceaccount.ErrForbidden.Error(), "code": "service_account_forbidden"})
	return true
}
