package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"tokamak/auth/internal/domain/sso"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	authrbac "tokamak/auth/internal/domain/rbac"
	"tokamak/auth/internal/infrastructure/corecompat"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract"
	"tokamak/contract/billingcontract"
)

// orgStore is the subset of the auth store the organization-switcher handlers
// need. Kept as an interface so the handlers can be unit-tested with a fake.
type orgStore interface {
	ListUserOrganizations(ctx context.Context, userID int64) ([]identity.OrganizationMembership, error)
	SetActiveOrganization(ctx context.Context, userID, orgID int64) error
}

type authorizer struct {
	core        *corecompat.Client
	store       *authpostgres.Store
	orgs        orgStore
	adminEmails map[string]struct{}
}

type identityResponse struct {
	TeamID             int64  `json:"team_id,omitempty"`
	ID                 string `json:"id"`
	Subject            string `json:"subject"`
	Username           string `json:"username,omitempty"`
	Email              string `json:"email,omitempty"`
	EmailVerified      bool   `json:"email_verified"`
	OnboardingEligible bool   `json:"onboarding_eligible"`
	Name               string `json:"name,omitempty"`
	Picture            string `json:"picture,omitempty"`
	AuthMethod         string `json:"auth_method,omitempty"`
	// APIKeyID is the CANONICAL api_keys.id (UUID) of the credential the
	// caller authenticated with, empty for every non-API-key shape. The
	// gateway mints it into the delegation JWT
	// (tokamak.principal.api_key_id) so downstream services can attribute
	// spend to a specific key.
	APIKeyID string `json:"api_key_id,omitempty"`
	// KeyClass mirrors api_keys.kind ("inference" | "management") and is
	// empty for non-API-key credentials. The gateway enforces class routing
	// on it: a management key is refused on inference routes. Empty must
	// never be read as "management".
	KeyClass string `json:"key_class,omitempty"`
	// AgentType / AgentID / AgentRevision are the key's manual agent
	// classification as it stood when this credential was
	// validated. Empty for non-API-key credentials and unassigned keys. The
	// gateway mints them as tokamak.principal.agent_* for usage attribution.
	AgentType     string `json:"agent_type,omitempty"`
	AgentID       string `json:"agent_id,omitempty"`
	AgentRevision int64  `json:"agent_revision,omitempty"`
	// ServiceAccountID is the owning agent's public id (sa_…) when the
	// credential is an agent key. The gateway mints it as
	// tokamak.principal.service_account_id; core admits the agent's backing
	// principal, which has no email, on it.
	ServiceAccountID string `json:"service_account_id,omitempty"`
	// CaptureCap is that agent's data-capture ceiling (inherit,
	// metadata_only or off). The gateway mints it as
	// tokamak.principal.capture_cap; core can only lower capture with it.
	CaptureCap string `json:"capture_cap,omitempty"`
	// BillingSubjectID is the canonical billing subject (`org_…`) that pays
	// for requests made with this credential — contract BS-1/PB-7. The
	// gateway mints it as the tokamak.billing.subject_id delegation claim.
	//
	// Empty means the principal is UNBOUND ⇒ free-models-only (PB-3). It is
	// NOT interchangeable with organization_id below (PB-8): that one is a
	// numeric RBAC/analytics scope, ambiguous between core's and auth's
	// independently-sequenced org tables (BS-3), and for an API key it can
	// resolve to a live active org that the key does not bill.
	BillingSubjectID     string `json:"billing_subject_id,omitempty"`
	OrganizationID       int64  `json:"organization_id"`
	OrgID                int64  `json:"org_id"`
	ActiveOrganizationID int64  `json:"active_organization_id"`
	RBACVersion          int64  `json:"rbac_version"`
	// IsAdmin is true when the caller has platform-admin standing.
	// Resolution: email is in SYSTEM_ADMIN_EMAIL OR the RBAC catalog
	// grants the principal a platform-scope admin permission (admin.*
	// or org.admin). Frontend's checkAdminStatus reads `is_admin` so
	// the route guard for /admin/* and the admin sidebar gates rely
	// on this field being populated.
	IsAdmin bool `json:"is_admin"`
	// HasInternalAccess gates the internal-only usage dashboards
	// (/v1/admin/usage, e.g. the usage leaderboard). It is true for
	// platform admins OR any caller whose email is in an internal domain
	// (INTERNAL_EMAIL, empty by default), matching tokamak-core's
	// RequireInternalEmail. Deliberately broader than IsAdmin: non-admin
	// internal users must still pass.
	HasInternalAccess bool `json:"has_internal_access"`
	// Roles surfaces coarse access roles the web app's access gate reads.
	// Today it carries "invited_users" for externally-invited accounts that
	// were approved through the auth invite flow, so the frontend admits
	// them without an internal email. Omitted when empty.
	Roles []string `json:"roles,omitempty"`
}

type permissionsResponse struct {
	Data permissionSnapshot `json:"data"`
}

type permissionSnapshot = authrbac.Snapshot

func newAuthorizer(coreURL string, coreCompat bool, adminEmails []string, store ...*authpostgres.Store) *authorizer {
	var authStore *authpostgres.Store
	if len(store) > 0 {
		authStore = store[0]
	}
	emails := make(map[string]struct{}, len(adminEmails))
	for _, raw := range adminEmails {
		email := strings.ToLower(strings.TrimSpace(raw))
		if email != "" {
			emails[email] = struct{}{}
		}
	}
	out := &authorizer{
		store:       authStore,
		adminEmails: emails,
	}
	if authStore != nil {
		out.orgs = authStore
	}
	if coreCompat {
		out.core = corecompat.NewClient(coreURL)
	}
	return out
}

func (a *authorizer) handle(c *gin.Context) {
	var req contract.AuthorizationCheckRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid authorization check payload"})
		return
	}
	if !hasCallerCredential(c.Request) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}

	identity, err := a.identity(c.Request.Context(), c.Request.Header)
	if writeProvisioningRefusal(c, err) {
		// The gateway calls /authorize on every request, so this is the second
		// place a pending_org key must not be reported as an authorization
		// failure — a 401/502 here is indistinguishable from a broken
		// credential or a broken auth service.
		return
	}
	if err != nil {
		status := http.StatusBadGateway
		if credentialRejected(err) {
			status = http.StatusUnauthorized
		}
		c.JSON(status, gin.H{"error": "identity validation failed"})
		return
	}
	identity = a.withDefaultActiveOrg(c.Request.Context(), identity)

	// Org-scoped routes with no resolved scope id must authorize against the
	// caller's ACTIVE organization, which is the org Core will act on
	// (contract.Principal.OrgID → orgscope). The gateway pins scope.Kind=org
	// with no id for static admin routes (ScopeStatic → scope.ID=0).
	//
	// The bind is UNCONDITIONAL, not "only when req.OrganizationID == 0":
	// OrganizationID reaches us from the gateway's request-scope resolution,
	// which reads organization_id out of the query string and body. Honoring a
	// caller-supplied value let an admin of org B send
	// `?organization_id=B` at an org-A surface — auth checked org B, Core wrote
	// org A. The gateway now strips it for ScopeStatic routes; overriding here
	// too means neither service alone has to be right.
	if req.Scope.Kind == contract.ScopeOrg && req.Scope.ID == 0 {
		req.OrganizationID = identity.organizationID()
	}
	if workspace := a.store.WorkspaceOrganizationID(); workspace != 0 {
		targetOrg := req.OrganizationID
		if req.Scope.Kind == contract.ScopeOrg && req.Scope.ID != 0 {
			targetOrg = req.Scope.ID
		}
		outsideWorkspace := (req.Scope.Kind == contract.ScopeOrg || req.Scope.Kind == contract.ScopeTeam) &&
			(identity.organizationID() != workspace || (targetOrg != 0 && targetOrg != workspace))
		if outsideWorkspace {
			c.JSON(http.StatusOK, contract.AuthorizationCheckResponse{Reason: "workspace access denied"})
			return
		}
	}

	permissions := authrbac.RequestedPermissions(req)
	if len(permissions) == 0 {
		c.JSON(http.StatusOK, contract.AuthorizationCheckResponse{
			Allowed:         true,
			SnapshotVersion: identity.RBACVersion,
			OrganizationID:  identity.organizationID(),
		})
		return
	}

	// SYSTEM_ADMIN_EMAIL operators are platform admins everywhere else
	// (populateAdminFlags' is_admin, core's RequireAdmin, JWT roles) —
	// the permission gate must agree, or an allowlisted admin whose RBAC
	// rows haven't been seeded yet (e.g. the preview-login account, or an
	// operator added to the env list between deploys) passes the /admin/*
	// route guard but 403s on every platform admin API behind it.
	//
	// The allowlist grants PLATFORM standing only. Letting an env var carry
	// its holder into an organization's own surfaces would reopen the wall
	// through the back: an org's members, roles and settings answer to that
	// org's admins, and a platform operator enters by impersonating its owner.
	if a.isAdminEmail(identity.Email) && adminEmailAllowsScope(req.Scope.Kind) {
		c.JSON(http.StatusOK, contract.AuthorizationCheckResponse{
			Allowed:         true,
			Permissions:     permissions,
			SnapshotVersion: identity.RBACVersion,
			OrganizationID:  identity.organizationID(),
		})
		return
	}

	snapshot, err := a.permissionSnapshot(c.Request.Context(), c.Request.Header)
	if err != nil {
		status := http.StatusBadGateway
		if credentialRejected(err) {
			status = http.StatusUnauthorized
		}
		c.JSON(status, gin.H{"error": "permission snapshot unavailable"})
		return
	}

	allowed, matched := authrbac.Allows(snapshot, req, permissions)
	response := contract.AuthorizationCheckResponse{
		Allowed:         allowed,
		Permission:      matched,
		Permissions:     permissions,
		SnapshotVersion: int64(snapshot.Version),
		OrganizationID:  identity.organizationID(),
	}
	if !allowed {
		response.Reason = "permission denied"
		c.JSON(http.StatusForbidden, response)
		return
	}
	c.JSON(http.StatusOK, response)
}

func (a *authorizer) identity(ctx context.Context, headers http.Header) (identityResponse, error) {
	if identity, ok, err := a.storeIdentity(ctx, headers); ok || fatalStoreError(err) {
		return identity, err
	}
	if a.core == nil {
		return identityResponse{}, authpostgres.ErrInvalidCredential
	}
	var out identityResponse
	err := a.core.GetJSON(ctx, headers, "/api/auth/identity", &out)
	return out, err
}

func (a *authorizer) permissionSnapshot(ctx context.Context, headers http.Header) (permissionSnapshot, error) {
	identity, ok, err := a.storeIdentity(ctx, headers)
	if err != nil && fatalStoreError(err) {
		return permissionSnapshot{}, err
	}
	if ok {
		if snapshot, ok, err := a.storePermissionSnapshot(ctx, identity.ID); ok || fatalStoreError(err) {
			return snapshot, err
		}
	}
	if a.core == nil {
		// User exists but has no RBAC assignments yet (e.g. fresh OIDC
		// upsert before any role grant). Return an empty-but-valid
		// snapshot so downstream Allows() correctly resolves to
		// "permission denied" (403), not "permission snapshot
		// unavailable" (502).
		if ok {
			return permissionSnapshot{
				UserID:      identityUserID(identity),
				Permissions: map[string]map[string]bool{},
				Version:     int(identity.RBACVersion),
			}, nil
		}
		return permissionSnapshot{}, authpostgres.ErrPermissionSnapshotEmpty
	}
	var out permissionsResponse
	err = a.core.GetJSON(ctx, headers, "/v1/me/permissions", &out)
	return out.Data, err
}

// identityUserID converts the identity's string id into the uint shape the
// snapshot carries. Returns 0 when the id is not parseable.
func identityUserID(identity identityResponse) uint {
	id, err := strconv.ParseUint(identity.ID, 10, 64)
	if err != nil {
		return 0
	}
	return uint(id)
}

func (a *authorizer) storeIdentity(ctx context.Context, headers http.Header) (identityResponse, bool, error) {
	if a.store == nil {
		return identityResponse{}, false, authpostgres.ErrNoCredential
	}
	if raw := bearerToken(headers.Get("Authorization")); raw != "" {
		identity, ok, err := a.store.IdentityFromBearer(ctx, raw)
		if ok || err != nil {
			return identityFromStore(identity), ok, err
		}
	}
	if raw := strings.TrimSpace(headers.Get("X-API-Key")); raw != "" {
		identity, ok, err := a.store.ValidateAPIKey(ctx, raw)
		if ok || err != nil {
			return identityFromStore(identity), ok, err
		}
	}
	return identityResponse{}, false, authpostgres.ErrNoCredential
}

func (a *authorizer) storePermissionSnapshot(ctx context.Context, userID string) (permissionSnapshot, bool, error) {
	if a.store == nil {
		return permissionSnapshot{}, false, authpostgres.ErrNoCredential
	}
	snapshot, ok, err := a.store.PermissionSnapshot(ctx, userID)
	if !ok || err != nil {
		return permissionSnapshot{}, ok, err
	}
	return permissionSnapshot(snapshot), true, nil
}

func (i identityResponse) organizationID() int64 {
	switch {
	case i.OrganizationID != 0:
		return i.OrganizationID
	case i.ActiveOrganizationID != 0:
		return i.ActiveOrganizationID
	default:
		return i.OrgID
	}
}

// withDefaultActiveOrg defaults a caller's active organization to their first
// active membership when none is explicitly set (active_organization_id is
// NULL). Without this a multi-org member who has never switched orgs resolves
// to org 0, which makes core's org-scoped repositories skip the
// organization_id filter and fall back to an UNFILTERED, cross-org read (and
// default-org write) — the data-isolation hazard on the per-org admin surfaces
// (verified: a no-active-org caller saw every org's prompt templates).
//
// Single-org deployments are unaffected: the only membership is the only org,
// so the resolved scope is identical to the previous fail-open. The membership
// lookup only runs when no org is set, so it adds no cost to the common path.
func (a *authorizer) withDefaultActiveOrg(ctx context.Context, identity identityResponse) identityResponse {
	if identity.organizationID() != 0 || a.orgs == nil || identity.ID == "" {
		return identity
	}
	userID, err := strconv.ParseInt(identity.ID, 10, 64)
	if err != nil || userID <= 0 {
		return identity
	}
	orgs, err := a.orgs.ListUserOrganizations(ctx, userID)
	if err != nil || len(orgs) == 0 {
		return identity
	}
	identity.ActiveOrganizationID = resolveActiveOrgID(orgs)
	if (identity.AuthMethod == "jwt" || identity.AuthMethod == "oidc") && identity.BillingSubjectID == "" {
		for _, org := range orgs {
			if org.ID == identity.ActiveOrganizationID {
				identity.BillingSubjectID = org.PublicID
				break
			}
		}
	}
	return identity
}

// resolveActiveOrgID picks the organization a caller is acting in when
// users.active_organization_id is NULL — someone who has never switched.
//
// Prefer an org already flagged active (defensive); otherwise the first the
// store returns, which is deterministic because ListUserOrganizations orders
// by name. Shared with the switcher list so the two cannot disagree: the list
// reported `active: false` on every row for a caller who had never switched,
// while GET /v1/me/identity reported one of them as their active org, so the
// UI showed no organization selected while every request acted inside one.
func resolveActiveOrgID(orgs []identity.OrganizationMembership) int64 {
	if len(orgs) == 0 {
		return 0
	}
	for _, o := range orgs {
		if o.Active {
			return o.ID
		}
	}
	for _, org := range orgs {
		if org.IsPersonal && org.Role == "owner" {
			return org.ID
		}
	}
	return orgs[0].ID
}

func hasCallerCredential(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Authorization")) != "" || strings.TrimSpace(r.Header.Get("X-API-Key")) != ""
}

// writeProvisioningRefusal answers a credential whose org provisioning has
// not reached ACTIVE, and reports whether it wrote a response.
//
// This exists because every other credential failure in this file collapses
// into 401 "invalid credential", and that answer is actively wrong here. A
// pending_org key is a PERFECTLY GOOD credential whose personal org does not
// exist yet; telling its owner the key is invalid sends them off to
// regenerate it, which mints a second key on the same intent and does not
// help. Contract PP-2 requires the two distinguishable answers instead:
//
//   - 503 + Retry-After while provisioning is in progress. Deliberately not
//     402 — per plan §4.3 the "buy more credits" response is reserved for
//     confirmed insufficiency, and this is a platform-side delay.
//   - 403 once provisioning cannot succeed (BLOCKED / FAILED / ABANDONED).
//
// It is called BEFORE the fatalStoreError check on every path that resolves a
// credential, because these errors are fatal by that predicate's reckoning
// and would otherwise be swallowed into the 401.
func writeProvisioningRefusal(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, sso.ErrRequired):
		c.JSON(http.StatusForbidden, gin.H{"error": sso.ErrRequired.Error(), "code": "sso_required"})
		return true
	case errors.Is(err, sso.ErrDomainMismatch):
		c.JSON(http.StatusForbidden, gin.H{"error": sso.ErrDomainMismatch.Error(), "code": "sso_domain_mismatch"})
		return true
	case errors.Is(err, apikey.ErrDefaultTeamUnavailable):
		c.JSON(http.StatusForbidden, gin.H{"error": apikey.ErrDefaultTeamUnavailable.Error(), "code": "default_team_unavailable"})
		return true
	case errors.Is(err, apikey.ErrOrgProvisioningPending):
		c.Header("Retry-After", provisioningRetryAfterSeconds)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": apikey.ErrOrgProvisioningPending.Error(),
			"code":  billingcontract.CodeOrgProvisioningPending,
		})
		return true
	case errors.Is(err, apikey.ErrOrgProvisioningFailed):
		c.JSON(http.StatusForbidden, gin.H{
			"error": apikey.ErrOrgProvisioningFailed.Error(),
			"code":  billingcontract.CodeOrgProvisioningFailed,
		})
		return true
	default:
		return false
	}
}

func (a *authorizer) handleIdentity(c *gin.Context) bool {
	identity, ok, err := a.storeIdentity(c.Request.Context(), c.Request.Header)
	if writeProvisioningRefusal(c, err) {
		return true
	}
	if err != nil && fatalStoreError(err) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credential"})
		return true
	}
	if !ok {
		return false
	}
	identity = a.withDefaultActiveOrg(c.Request.Context(), identity)
	identity = a.populateAdminFlags(c.Request.Context(), identity)
	identity, err = withOnboardingEligibility(c.Request.Context(), identity, c.Query("include_onboarding") == "true", a.store.OnboardingEligible)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "onboarding eligibility unavailable"})
		return true
	}
	c.JSON(http.StatusOK, identity)
	return true
}

func withOnboardingEligibility(ctx context.Context, identity identityResponse, requested bool, lookup func(context.Context, int64) (bool, error)) (identityResponse, error) {
	identity.OnboardingEligible = false
	if !requested || (identity.AuthMethod != "jwt" && identity.AuthMethod != "oidc") {
		return identity, nil
	}
	userID, err := strconv.ParseInt(identity.ID, 10, 64)
	if err != nil || userID <= 0 {
		return identity, nil
	}
	identity.OnboardingEligible, err = lookup(ctx, userID)
	return identity, err
}

// adminEmailAllowsScope reports the scopes the SYSTEM_ADMIN_EMAIL allowlist
// may short-circuit. Written as an explicit allow-list switch rather than a
// negated check so a scope kind added later defaults to DENY and has to be
// considered, instead of silently inheriting env-var superpowers.
func adminEmailAllowsScope(kind contract.ScopeKind) bool {
	switch kind {
	case contract.ScopePlatform, contract.ScopeNone:
		return true
	default:
		return false
	}
}

// isAdminEmail reports whether the email is on the SYSTEM_ADMIN_EMAIL
// allowlist (case-insensitive, whitespace-trimmed). Shared by the
// identity surface (is_admin) and the authorize permission gate so the
// two can never disagree about allowlisted operators.
func (a *authorizer) isAdminEmail(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	_, ok := a.adminEmails[email]
	return ok
}

// populateAdminFlags resolves the caller's admin status against the
// SYSTEM_ADMIN_EMAIL env allowlist and (when the store is wired) the
// RBAC platform-admin permission grants. Either signal makes the
// caller an admin. Frontend's checkAdminStatus reads `is_admin`, so
// without this populated the /admin/* route guard always redirects.
func (a *authorizer) populateAdminFlags(ctx context.Context, identity identityResponse) identityResponse {
	isAdmin := a.isAdminEmail(identity.Email)
	if !isAdmin && a.store != nil && identity.ID != "" {
		userID, err := strconv.ParseInt(identity.ID, 10, 64)
		if err == nil && userID > 0 {
			rbacAdmin, lookupErr := a.store.IsPlatformAdmin(ctx, userID)
			if lookupErr != nil {
				// Fail closed (admin stays false) but warn so operators
				// can diagnose admin lockouts during DB/infra incidents.
				log.Warn().Err(lookupErr).Int64("user_id", userID).
					Msg("populateAdminFlags: IsPlatformAdmin store lookup failed; treating user as non-admin")
			} else if rbacAdmin {
				isAdmin = true
			}
		}
	}
	identity.IsAdmin = isAdmin
	// Internal-only dashboards are reachable by any internal-domain user,
	// not just platform admins (see HasInternalAccess doc). Admins always
	// qualify; internal-email users qualify even when they are not admins.
	identity.HasInternalAccess = isAdmin || isInternalEmail(identity.Email)

	// Surface invited-user access so the web access gate (which admits a
	// caller when profile.roles includes "invited_users") lets in external
	// accounts approved through the auth invite flow. Internal/admin users
	// already pass via HasInternalAccess, so only pay the invite lookup for
	// everyone else — keeps the per-identity DB hit off the staff hot path.
	if !identity.HasInternalAccess && a.store != nil {
		if email := strings.TrimSpace(identity.Email); email != "" {
			approved, err := a.store.HasApprovedInvite(ctx, email)
			if err != nil {
				log.Warn().Err(err).Msg("populateAdminFlags: HasApprovedInvite lookup failed; treating caller as non-invited")
			} else if approved {
				identity.Roles = append(identity.Roles, "invited_users")
			}
		}
	}
	return identity
}

type organizationResponse struct {
	ID       int64  `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
	Slug     string `json:"slug,omitempty"`
	Role     string `json:"role,omitempty"`
	Active   bool   `json:"active"`
	// IsPersonal flags the D2 auto-provisioned personal org (mirrored from core), so the web app never has to
	// pattern-match the slug (PP-8). Always present, never omitempty.
	IsPersonal bool `json:"is_personal"`
}

type setActiveOrganizationRequest struct {
	OrganizationID int64 `json:"organization_id"`
}

// callerUserID resolves the authenticated caller and returns their numeric
// user id. The bool is false (and a response already written) when the caller
// can't be resolved.
func (a *authorizer) callerUserID(c *gin.Context) (int64, bool) {
	if !hasCallerCredential(c.Request) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return 0, false
	}
	ident, err := a.identity(c.Request.Context(), c.Request.Header)
	if writeProvisioningRefusal(c, err) {
		// Uniform with the identity/authorize paths. These are management
		// surfaces, so refusing either way is defensible — but answering 401
		// "identity validation failed" for a credential that is merely not
		// ready would send the user off to regenerate a working key, and the
		// answer to one question about a credential should not depend on which
		// endpoint asked it.
		return 0, false
	}
	if err != nil {
		status := http.StatusBadGateway
		if credentialRejected(err) || fatalStoreError(err) {
			status = http.StatusUnauthorized
		}
		c.JSON(status, gin.H{"error": "identity validation failed"})
		return 0, false
	}
	userID, err := strconv.ParseInt(ident.ID, 10, 64)
	if err != nil || userID <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credential"})
		return 0, false
	}
	return userID, true
}

// handleListOrganizations returns the organizations the caller belongs to,
// flagging the active one. GET /v1/me/organizations.
func (a *authorizer) handleListOrganizations(c *gin.Context) {
	if a.orgs == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "organization store unavailable"})
		return
	}
	userID, ok := a.callerUserID(c)
	if !ok {
		return
	}
	memberships, err := a.orgs.ListUserOrganizations(c.Request.Context(), userID)
	if err != nil {
		log.Warn().Err(err).Int64("user_id", userID).Msg("list organizations failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to list organizations"})
		return
	}
	// Report the org the caller is actually acting in, using the same rule the
	// identity endpoint applies, rather than the raw column.
	activeID := resolveActiveOrgID(memberships)
	out := make([]organizationResponse, 0, len(memberships))
	for _, m := range memberships {
		out = append(out, organizationResponse{
			ID:         m.ID,
			PublicID:   m.PublicID,
			Name:       m.Name,
			Slug:       m.Slug,
			Role:       m.Role,
			Active:     m.ID == activeID,
			IsPersonal: m.IsPersonal,
		})
	}
	response := gin.H{"data": out}
	if a.store.WorkspaceOrganizationID() != 0 {
		response["workspace_only"] = true
	}
	c.JSON(http.StatusOK, response)
}

// handleSetActiveOrganization points the caller's active organization at the
// requested org, after confirming membership. PUT /v1/me/active-organization.
func (a *authorizer) handleSetActiveOrganization(c *gin.Context) {
	if a.orgs == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "organization store unavailable"})
		return
	}
	var req setActiveOrganizationRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.OrganizationID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization_id is required"})
		return
	}
	userID, ok := a.callerUserID(c)
	if !ok {
		return
	}
	if err := a.orgs.SetActiveOrganization(c.Request.Context(), userID, req.OrganizationID); err != nil {
		if errors.Is(err, authpostgres.ErrNotOrgMember) {
			c.JSON(http.StatusForbidden, gin.H{"error": "not a member of organization"})
			return
		}
		log.Warn().Err(err).Int64("user_id", userID).Int64("organization_id", req.OrganizationID).
			Msg("set active organization failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to set active organization"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"active_organization_id": req.OrganizationID})
}

func (a *authorizer) handleValidateAPIKey(c *gin.Context) bool {
	if a.store == nil {
		return false
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return true
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		APIKey string `json:"api_key"`
		Key    string `json:"key"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return true
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(req.Key)
	}
	if apiKey == "" {
		return false
	}
	identity, ok, err := a.store.ValidateAPIKey(c.Request.Context(), apiKey)
	if writeProvisioningRefusal(c, err) {
		return true
	}
	if err != nil && fatalStoreError(err) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid api key"})
		return true
	}
	if !ok {
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		return false
	}
	c.JSON(http.StatusOK, identity)
	return true
}

func identityFromStore(identity authpostgres.Identity) identityResponse {
	return identityResponse{
		ID:            identity.ID,
		Subject:       identity.Subject,
		Username:      identity.Username,
		Email:         identity.Email,
		EmailVerified: identity.EmailVerified,
		Name:          identity.Name,
		Picture:       identity.Picture,
		AuthMethod:    identity.AuthMethod,
		// Canonical key id + class: the store resolves both when the
		// credential is an API key, and the gateway needs them to mint the
		// api_key_id claim and to enforce class routing. Dropping them here
		// (the pre-A2a behavior) made /api/auth/identity report an API-key
		// caller as indistinguishable from a session caller.
		APIKeyID: identity.APIKeyID,
		TeamID:   identity.TeamID,
		KeyClass: identity.KeyClass,
		// The agent classification rides with the credential for the same
		// reason: this projection is all the gateway sees.
		AgentType:     identity.AgentType,
		AgentID:       identity.AgentID,
		AgentRevision: identity.AgentRevision,
		// The agent, for an agent key: the gateway mints it so core can admit
		// the agent's emailless backing principal.
		ServiceAccountID: identity.ServiceAccountID,
		CaptureCap:       identity.CaptureCap,
		// The payer. Threaded here for the same reason APIKeyID/KeyClass had
		// to be: this projection is the ONLY thing the gateway sees, so a
		// field dropped here is a claim the gateway cannot mint, and PB-9
		// makes an absent subject a fail-closed 503 for enforced orgs.
		BillingSubjectID: identity.BillingSubjectID,
		OrganizationID:   identity.OrganizationID,
		// The store resolves OrganizationID from the user's (live)
		// active_organization_id, so surface it as active_organization_id too
		// — otherwise /v1/me/identity reports active_organization_id:0 even
		// though the gateway is enforcing that org.
		ActiveOrganizationID: identity.OrganizationID,
		RBACVersion:          identity.RBACVersion,
	}
}

func bearerToken(header string) string {
	header = strings.TrimSpace(header)
	if len(header) >= len("Bearer ") && strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		return strings.TrimSpace(header[len("Bearer "):])
	}
	return ""
}

func fatalStoreError(err error) bool {
	if err == nil {
		return false
	}
	return !errors.Is(err, authpostgres.ErrNoCredential) &&
		!errors.Is(err, authpostgres.ErrUnsupportedCredential) &&
		!errors.Is(err, authpostgres.ErrInvalidCredential) &&
		!errors.Is(err, authpostgres.ErrIdentityNotFound) &&
		!errors.Is(err, authpostgres.ErrPermissionSnapshotEmpty)
}

// credentialRejected reports whether err means "this caller is not
// authenticated" as opposed to "the identity service is broken".
//
// The store's credential sentinels are deliberate rejections, but
// fatalStoreError deliberately excludes them (it answers a different
// question: whether to stop before the core-compat fallback). Handlers that
// reused it to pick an HTTP status therefore fell through to their
// StatusBadGateway default on an expired or malformed token — GET
// /v1/me/organizations answered 502 for a token that GET /v1/me/identity
// correctly rejected with 401, telling the client the server had failed when
// the only thing wrong was its own credential. A 502 is also the wrong signal
// to act on: SPAs refresh-and-retry on 401 and surface an outage on 5xx.
func credentialRejected(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, corecompat.ErrUnauthorized) ||
		errors.Is(err, authpostgres.ErrNoCredential) ||
		errors.Is(err, authpostgres.ErrUnsupportedCredential) ||
		errors.Is(err, authpostgres.ErrInvalidCredential) ||
		errors.Is(err, authpostgres.ErrIdentityNotFound)
}
