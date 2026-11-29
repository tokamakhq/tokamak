package middlewares

import (
	"context"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/authz"
	"tokamak/core/internal/domain/rbac"
	"tokamak/core/internal/responses"
)

// Context keys written by the RBAC middleware family. Handlers should
// prefer the typed accessors below over c.Get(...) so the keys stay in
// one place.
const (
	rbacSnapshotKey = "rbac_snapshot"
	rbacAppUserKey  = "app_user" // mirrors authhandler.appUserContextKey
)

type rbacSnapshotContextKey struct{}

// RBACMiddlewares is a small struct that closes over the auth-backed
// access reader (the single RBAC engine lives in the auth service).
// Wire DI constructs one instance per process.
type RBACMiddlewares struct {
	access authz.AccessReader
}

// NewRBACMiddlewares wires the RBAC middlewares against the auth-backed
// access reader. It may be nil during cold construction (e.g. tests) —
// the middlewares short-circuit with sensible behavior in that case.
func NewRBACMiddlewares(access authz.AccessReader) *RBACMiddlewares {
	return &RBACMiddlewares{access: access}
}

// LoadAccessIntoContext attaches the caller's RBAC snapshot to the gin
// context so downstream RequireXxx middlewares and handlers can answer
// permission checks without re-fetching. Anonymous callers (no app_user
// in context) get an empty snapshot, API-key principals collapse to the
// fixed Member-equivalent snapshot, and everyone else resolves through
// the auth service's permission snapshot (version-pinned by the
// delegation JWT's rbac_version when present). Errors during load are
// short-circuited to an empty snapshot — availability beats consistency
// for permission reads, since the actual gating still goes through the
// per-route Require checks afterwards.
//
// Should run AFTER auth middleware + authhandler.ensureAppUser so the
// uint user id is available in the context.
func (m *RBACMiddlewares) LoadAccessIntoContext() gin.HandlerFunc {
	return func(c *gin.Context) {
		m.AttachSnapshot(c)
		c.Next()
	}
}

// AttachSnapshot loads the caller's permission snapshot into the context
// without advancing the chain. ensureAppUser calls this for every
// authenticated request so platform/org standing helpers
// (HasCentralPlatformAdmin etc.) work uniformly, independent of which
// route-family middlewares are mounted. Idempotent: a snapshot already in
// context is kept.
func (m *RBACMiddlewares) AttachSnapshot(c *gin.Context) {
	if m == nil || m.access == nil {
		return
	}
	if _, ok := SnapshotFromContext(c); ok {
		return
	}
	userID, isAPIKey := principalUserID(c)
	snap := m.loadSnapshot(c, userID, isAPIKey)
	c.Set(rbacSnapshotKey, snap)
	c.Request = c.Request.WithContext(ContextWithSnapshot(c.Request.Context(), snap))
}

// loadSnapshot resolves the request principal's snapshot from the auth
// service, preserving the dispatch the retired core engine used to do
// internally (anonymous -> empty, API key -> fixed Member set).
func (m *RBACMiddlewares) loadSnapshot(c *gin.Context, userID uint, isAPIKey bool) *rbac.Snapshot {
	if userID == 0 {
		return rbac.NewEmptySnapshot(0, isAPIKey)
	}
	// The gateway stamps the rbac_version current at mint time into the
	// delegation JWT; AcceptGatewayJWT surfaces it on the verified
	// AuthorizedRequest. Passing it as minVersion lets the access client
	// serve an exact cached answer. No AuthorizedRequest -> 0 (any
	// reasonably fresh answer).
	minVersion := int64(0)
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		minVersion = ar.SnapshotVersion
	}
	if isAPIKey {
		return m.apiKeySnapshot(c, userID, minVersion)
	}
	snap, err := m.access.PermissionSnapshot(c.Request.Context(), userID, minVersion)
	if err != nil {
		// Don't fail the request — fall back to an empty snapshot.
		// RequireXxx middlewares will still gate correctly (every
		// check returns false, callers get 403) but reads against
		// public routes keep working.
		return rbac.NewEmptySnapshot(userID, isAPIKey)
	}
	return rbac.NewSnapshotFromPermissions(userID, snap.Permissions, int(snap.Version))
}

// apiKeySnapshot answers for an API-key principal. A key with no organization
// to act as keeps the legacy platform Member set. A bound key additionally
// carries its owner's standing in that one organization, which is what auth
// enforces for it — see rbac.NewAPIKeySnapshotForOrg for why the two used to
// disagree. Any failure to reach auth falls back to the legacy set rather than
// to an empty one: the key still works exactly as it did before this existed.
func (m *RBACMiddlewares) apiKeySnapshot(c *gin.Context, userID uint, minVersion int64) *rbac.Snapshot {
	orgID := apiKeyOrganizationID(c)
	if orgID == 0 {
		return rbac.NewAPIKeySnapshot(userID)
	}
	snap, err := m.access.PermissionSnapshot(c.Request.Context(), userID, minVersion)
	if err != nil {
		return rbac.NewAPIKeySnapshot(userID)
	}
	return rbac.NewAPIKeySnapshotForOrg(userID, orgID, snap.Permissions, int(snap.Version))
}

// apiKeyOrganizationID is the organization the key acts as: the gateway's
// verified principal first, then the auth middleware's resolved value.
func apiKeyOrganizationID(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	if v, ok := c.Get("organization_id"); ok {
		switch id := v.(type) {
		case uint:
			return id
		case int64:
			if id > 0 {
				return uint(id)
			}
		case int:
			if id > 0 {
				return uint(id)
			}
		}
	}
	return 0
}

// delegationGrants reports whether the gateway-minted delegation token on
// this request carries the permission in its VERIFIED permission list. The
// gateway only embeds a permission after the auth service allowed this
// exact request for it (including auth's platform-admin fallbacks for
// org-scoped admin surfaces), so honoring it here keeps core's gate a
// defense-in-depth check on the same decision instead of a second engine
// that can disagree. Requests without a delegation envelope (loopback
// tests, jobs) fall through to the snapshot checks.
func delegationGrants(c *gin.Context, permission string) bool {
	if permission == "" {
		return false
	}
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		return false
	}
	// AcceptGatewayJWT surfaces the verified route permission (the first
	// entry of the token's permission list — the gateway embeds exactly
	// what auth allowed). "auth.authenticated" marks auth-only routes and
	// never satisfies a permission gate.
	return ar.Permission == permission
}

// RequirePermission gates a route on a permission. It infers the scope
// from the permission prefix: admin.* and platform.* require the platform
// bucket; org.* uses the organization helper. A tenant grant never satisfies
// a platform permission, including on the Claude Pool administration routes.
// Unrecognized prefixes are denied rather than inferred from caller standing.
func (m *RBACMiddlewares) RequirePermission(permission string) gin.HandlerFunc {
	if strings.HasPrefix(permission, "org.") {
		return m.RequireOrgPermission(permission, nil)
	}
	if strings.HasPrefix(permission, "admin.") || strings.HasPrefix(permission, "platform.") {
		return func(c *gin.Context) {
			snap, ok := SnapshotFromContext(c)
			if !ok || snap == nil || !snap.Can(rbac.Scope{Kind: rbac.ScopePlatform}, permission) {
				denyForbidden(c, "rbac: platform access denied",
					"9208143d-85fa-49f0-82a6-b9756fc8d451")
				return
			}
			c.Next()
		}
	}
	return func(c *gin.Context) {
		denyForbidden(c, "rbac: unsupported permission scope",
			"31e684f4-7bf4-45a1-a54b-dbfdb87b8a4f")
	}
}

// RequireOrgPermission gates the route on the caller having permission
// at the org indicated by orgIDFn (typically derived from URL or session).
// When orgIDFn returns 0 the gate falls back to the platform-default
// org (single-org installs) by accepting the permission at any org scope.
func (m *RBACMiddlewares) RequireOrgPermission(permission string, orgIDFn func(*gin.Context) uint) gin.HandlerFunc {
	return func(c *gin.Context) {
		if delegationGrants(c, permission) {
			c.Next()
			return
		}
		snap, ok := SnapshotFromContext(c)
		if !ok || snap == nil {
			denyForbidden(c, "rbac: org-permission check requires authenticated principal",
				"e808b927-398b-4050-9c01-37d77b2827ec")
			return
		}
		var orgID uint
		if orgIDFn != nil {
			orgID = orgIDFn(c)
		}
		if orgID == 0 {
			if SnapshotCanAnyOrgPermission(snap, permission) {
				c.Next()
				return
			}
			denyForbidden(c, "rbac: org access denied",
				"da507e08-44a6-4d54-a9fb-c8fb31cab680")
			return
		}
		scope := rbac.Scope{Kind: rbac.ScopeOrg, ID: rbac.PtrUint(orgID)}
		if !snap.Can(scope, permission) {
			denyForbidden(c, "rbac: org access denied",
				"bebd3db1-551c-42ed-82f3-61098e81550d")
			return
		}
		c.Next()
	}
}

// RequireScopePermission gates the route on a permission at the entity
// scope resolved from URL paramName. Fallback chain:
//
//  1. Entity-scope assignment (the URL paramName id at scopeKind).
//  2. Team-scope baseline when ResolveTeamRef has populated one.
//
// The first hit wins.
func (m *RBACMiddlewares) RequireScopePermission(scopeKind rbac.ScopeKind, paramName string, permission string) gin.HandlerFunc {
	return func(c *gin.Context) {
		snap, ok := SnapshotFromContext(c)
		if !ok || snap == nil {
			denyForbidden(c, "rbac: scope-permission check requires authenticated principal",
				"3b815656-d61d-4f7e-92c0-9f1f68cdf9d6")
			return
		}
		raw := c.Param(paramName)
		if id, err := strconv.ParseUint(raw, 10, 64); err == nil && id > 0 {
			scope := rbac.Scope{Kind: scopeKind, ID: rbac.PtrUint(uint(id))}
			if snap.Can(scope, permission) {
				c.Next()
				return
			}
		}
		denyForbidden(c, "rbac: scope access denied",
			"2e7ca261-4d0b-4e4a-a7f2-60192fc482dc")
	}
}

// RequireOrgRole gates the route on the caller having at least `min` at
// the org indicated by orgIDFn (typically derived from URL or session).
// When orgIDFn returns 0 the gate falls back to the platform-default
// org (single-org installs) by accepting any org assignment with the
// minimum role.
//
// On miss: 403. On no snapshot in context (i.e. LoadAccessIntoContext
// wasn't mounted): 403, since "no snapshot" can't satisfy any gate.
//
// Deprecated: use RequireOrgPermission. Role-name gates bypass custom
// role inheritance and are retained only for one release of compatibility.
func (m *RBACMiddlewares) RequireOrgRole(min rbac.RoleName, orgIDFn func(*gin.Context) uint) gin.HandlerFunc {
	return m.RequireOrgPermission(orgPermissionForMinimumRole(min), orgIDFn)
}

// RequireScopeRole gates the route on the caller having at least `min`
// at the entity-scope resolved from the URL parameter named paramName
// (numeric id; for slug-based scopes a domain-specific resolver should
// run before this middleware and write the uint id back into the
// context). Falls back to team-scope inheritance when no entity-level
// override grants the role — the route still needs ResolveTeamRef to
// have run for that fallback to work.
//
// Deprecated: use RequireScopePermission. Role-name gates bypass custom
// role inheritance and are retained only for one release of compatibility.
func (m *RBACMiddlewares) RequireScopeRole(scopeKind rbac.ScopeKind, paramName string, min rbac.RoleName) gin.HandlerFunc {
	return m.RequireScopePermission(scopeKind, paramName, scopePermissionForMinimumRole(scopeKind, min))
}

// denyForbidden is the single 403 emitter shared by the Require* trio
// so error UUIDs and message shape stay consistent.
func denyForbidden(c *gin.Context, msg, uuid string) {
	responses.HandleNewError(c,
		platformerrors.ErrorTypeForbidden,
		msg,
		uuid)
	c.Abort()
}

// ContextWithSnapshot stores a snapshot on the request context for
// handlers that only receive context.Context rather than gin.Context.
func ContextWithSnapshot(ctx context.Context, snap *rbac.Snapshot) context.Context {
	return context.WithValue(ctx, rbacSnapshotContextKey{}, snap)
}

// SnapshotFromRequestContext returns the RBAC snapshot placed on the
// request context by LoadAccessIntoContext.
func SnapshotFromRequestContext(ctx context.Context) (*rbac.Snapshot, bool) {
	if ctx == nil {
		return nil, false
	}
	snap, ok := ctx.Value(rbacSnapshotContextKey{}).(*rbac.Snapshot)
	return snap, ok && snap != nil
}

// SetSnapshotInContext stores a snapshot under the same key the auth
// middleware uses. Intended for tests and for code paths that build a
// snapshot outside the auth chain (e.g. internal services calling into
// permission-gated handlers).
func SetSnapshotInContext(c *gin.Context, snap *rbac.Snapshot) {
	if c == nil {
		return
	}
	c.Set(rbacSnapshotKey, snap)
}

// SnapshotFromContext returns the cached RBAC snapshot for the current
// request. Returns nil + false when LoadAccessIntoContext didn't run.
func SnapshotFromContext(c *gin.Context) (*rbac.Snapshot, bool) {
	val, ok := c.Get(rbacSnapshotKey)
	if !ok || val == nil {
		return nil, false
	}
	snap, ok := val.(*rbac.Snapshot)
	return snap, ok
}

// SnapshotForUserFromContext returns the request snapshot when it
// belongs to userID. It also falls back to the request.Context mirror
// for code paths that only carry context.Context further down.
func SnapshotForUserFromContext(c *gin.Context, userID uint) (*rbac.Snapshot, bool) {
	if c == nil || userID == 0 {
		return nil, false
	}
	if snap, ok := SnapshotFromContext(c); ok && snap != nil && snap.UserID == userID {
		return snap, true
	}
	if c.Request == nil {
		return nil, false
	}
	return SnapshotForUserFromRequestContext(c.Request.Context(), userID)
}

// SnapshotForUserFromRequestContext returns the request snapshot when
// it belongs to userID.
func SnapshotForUserFromRequestContext(ctx context.Context, userID uint) (*rbac.Snapshot, bool) {
	if userID == 0 {
		return nil, false
	}
	snap, ok := SnapshotFromRequestContext(ctx)
	if !ok || snap == nil || snap.UserID != userID {
		return nil, false
	}
	return snap, true
}

// SnapshotCanAnyOrgPermission reports whether a snapshot grants the
// permission at any org scope. This preserves the existing single-org
// fallback behavior for routes that do not carry an org id yet.
func SnapshotCanAnyOrgPermission(snap *rbac.Snapshot, permission string) bool {
	if snap == nil || permission == "" {
		return false
	}
	for scopeKey, bucket := range snap.Permissions {
		if strings.HasPrefix(scopeKey, string(rbac.ScopeOrg)+":") && bucket[permission] {
			return true
		}
	}
	return false
}

// SnapshotCanOrgPermission reports whether a snapshot grants the
// permission at the given org scope. orgID==0 falls back to "any org".
func SnapshotCanOrgPermission(snap *rbac.Snapshot, orgID uint, permission string) bool {
	if snap == nil || permission == "" {
		return false
	}
	if orgID == 0 {
		return SnapshotCanAnyOrgPermission(snap, permission)
	}
	return snap.Can(rbac.Scope{Kind: rbac.ScopeOrg, ID: rbac.PtrUint(orgID)}, permission)
}

// IsCentralPlatformAdmin reports whether the snapshot holds an
// admin-tier permission at the platform scope. Replaces the legacy
// users.is_admin DB-column check throughout the handler layer.
//
// The check is permission-based (not role-name based) so a custom
// platform role that grants admin.users.manage also passes — the same
// invariant the rest of the engine relies on.
func IsCentralPlatformAdmin(snap *rbac.Snapshot) bool {
	if snap == nil {
		return false
	}
	bucket := snap.Permissions["platform:"]
	if bucket == nil {
		return false
	}
	return bucket[rbac.PermAdminUsersManage] || bucket[rbac.PermAdminWorkspaceManage]
}

// HasPlatformAdminSignal reports platform-admin standing from EITHER
// signal core can see: the RBAC snapshot (durable grants), or the
// auth-issued principal (`roles:["admin"]` / `is_admin` claim). The
// principal leg matters for SYSTEM_ADMIN_EMAIL operators who have never
// logged in: seedPlatformOwners grants their durable assignment only on
// first login, so their snapshot is empty while their token already
// carries the admin role — the same dual acceptance RequireAdmin uses.
func HasPlatformAdminSignal(c *gin.Context) bool {
	if c == nil {
		return false
	}
	if snap, ok := SnapshotFromContext(c); ok && IsCentralPlatformAdmin(snap) {
		return true
	}
	if principal, ok := PrincipalFromContext(c); ok {
		return IsAdminPrincipal(principal)
	}
	return false
}

// HasCentralPlatformAdmin loads the actor's snapshot from the gin
// context and reports IsCentralPlatformAdmin. Mirrors HasCentralTeamAdmin
// shape so call sites can swap user.IsAdmin for this helper without
// other plumbing changes.
func HasCentralPlatformAdmin(c *gin.Context, actor *contract.AppUser) bool {
	if actor == nil {
		return false
	}
	snap, ok := SnapshotForUserFromContext(c, actor.ID)
	if !ok {
		return false
	}
	return IsCentralPlatformAdmin(snap)
}

// HasCentralPlatformAdminCtx is the context.Context variant for code
// paths that don't carry gin.Context (services, queue workers, token
// issuance).
func HasCentralPlatformAdminCtx(ctx context.Context, actor *contract.AppUser) bool {
	if actor == nil {
		return false
	}
	snap, ok := SnapshotForUserFromRequestContext(ctx, actor.ID)
	if !ok {
		return false
	}
	return IsCentralPlatformAdmin(snap)
}

// HasCentralPlatformAdminUserID is a convenience for code paths that
// only have a user id (e.g. pre-app-user enrichment).
func HasCentralPlatformAdminUserID(ctx context.Context, userID uint) bool {
	if userID == 0 {
		return false
	}
	snap, ok := SnapshotForUserFromRequestContext(ctx, userID)
	if !ok {
		return false
	}
	return IsCentralPlatformAdmin(snap)
}

// HasCentralOrgAdmin reports whether the actor holds org.admin at any
// org scope.
func HasCentralOrgAdmin(c *gin.Context, actor *contract.AppUser) bool {
	if actor == nil {
		return false
	}
	snap, ok := SnapshotForUserFromContext(c, actor.ID)
	if !ok {
		return false
	}
	return SnapshotCanAnyOrgPermission(snap, rbac.PermOrgAdmin)
}

// HasCentralOrgManagerOrAboveCtx reports whether the actor holds the
// "manager+" tier (Manager / Admin / Owner) at any org scope. The engine
// is the source of truth — a custom role inheriting from the seeded
// Manager role passes this check, even though it never matches the
// `member.Role.AtLeastManager()` legacy comparison. Use this in handler
// helpers instead of going
// straight to organization.Member.Role.
//
// Specifically checks org.members.invite, which the seed
// grants to Manager / Admin / Owner but not to Member.
func HasCentralOrgManagerOrAboveCtx(ctx context.Context, actor *contract.AppUser) bool {
	if actor == nil {
		return false
	}
	snap, ok := SnapshotForUserFromRequestContext(ctx, actor.ID)
	if !ok {
		return false
	}
	return SnapshotCanAnyOrgPermission(snap, rbac.PermOrgMembersInvite) ||
		SnapshotCanAnyOrgPermission(snap, rbac.PermOrgAdmin)
}

// principalUserID pulls the internal uint user id out of the gin
// context. Mirrors authhandler.GetUserFromContext but doesn't require
// the import (avoids a cycle since authhandler imports middlewares).
//
// Returns (0, isAPIKey) when no app user has been ensured. The caller
// (LoadAccessIntoContext) treats user_id=0 as "anonymous / pre-auth"
// and the engine returns an empty snapshot for that case.
func principalUserID(c *gin.Context) (uint, bool) {
	isAPIKey := IsAPIKeyPrincipal(c)
	val, ok := c.Get(rbacAppUserKey)
	if !ok || val == nil {
		// Fall back to the auth middleware's user_id key, which holds
		// the principal.ID string. Only useful when the int user id
		// hasn't been ensured yet — which means RBAC will have nothing
		// to load anyway.
		if rawID, ok := c.Get("user_id"); ok {
			if s, ok := rawID.(string); ok {
				if id, err := strconv.ParseUint(s, 10, 64); err == nil {
					return uint(id), isAPIKey
				}
			}
		}
		return 0, isAPIKey
	}
	if usr, ok := val.(*contract.AppUser); ok && usr != nil {
		return usr.ID, isAPIKey
	}
	return 0, isAPIKey
}

func orgPermissionForMinimumRole(min rbac.RoleName) string {
	switch min {
	case rbac.RoleOwner:
		return rbac.PermOrgTransferOwnership
	case rbac.RoleAdmin:
		return rbac.PermOrgAdmin
	default:
		return rbac.PermOrgMembersView
	}
}

func scopePermissionForMinimumRole(scopeKind rbac.ScopeKind, min rbac.RoleName) string {
	base := string(scopeKind)
	switch min {
	case rbac.RoleOwner, rbac.RoleAdmin:
		return base + ".admin"
	default:
		return base + ".read"
	}
}

// InjectTestAdminSnapshot writes a Snapshot into the gin context that
// reports the user as a platform admin. Used only by handler tests that
// previously relied on user.IsAdmin = true; production code paths read
// the snapshot loaded from the auth service's permission snapshot by
// LoadAccessIntoContext and never call this.
//
// The shape mirrors what IsCentralPlatformAdmin and HasCentralPlatformAdmin
// inspect, so a test can swap "actor.IsAdmin = true" for
// "InjectTestAdminSnapshot(c, actor.ID)" with no other changes.
func InjectTestAdminSnapshot(c *gin.Context, userID uint) {
	c.Set(rbacSnapshotKey, &rbac.Snapshot{
		UserID: userID,
		Permissions: map[string]map[string]bool{
			"platform:": {
				rbac.PermAdminUsersManage:     true,
				rbac.PermAdminWorkspaceManage: true,
			},
		},
	})
}
