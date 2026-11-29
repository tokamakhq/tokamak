package httpapi

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	authrbac "tokamak/auth/internal/domain/rbac"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract"
	"tokamak/contract/agentattr"
)

// Agent classification over HTTP (workspace redesign, Release A).
//
//	PUT /auth/api-keys/{id}/agent   owner-only classification edit (CAS on expected_revision)
//	GET /auth/api-keys/agents       sanitized projection of an organization's key→agent assignments
//
// The projection exists so the Agents page can join usage (core, grouped by
// agent_id) to the CURRENT linked keys without the browser enumerating every
// member's private key inventory. What it returns depends on standing IN THE
// ACTIVE ORGANIZATION, checked here against auth's own RBAC store:
//
//	scope=me   the caller's own keys — always, with names;
//	scope=org  needs org.usage_limits.manage (the same authority the org
//	           usage analytics surface requires): per-agent key and owner
//	           COUNTS, plus the caller's own keys by name. Foreign key names
//	           and owner identities are included only for org.admin, the
//	           organization's configuration authority. Platform standing
//	           never satisfies either — the wall applies.
//
// Nothing here returns a secret, a hash, a prefix or a suffix.

const (
	// permOrgUsageView is the org-scope permission the org usage analytics
	// surface is gated on (gateway route table, /v1/admin/active-org/usage).
	permOrgUsageView = "org.usage_limits.manage"
	// permOrgAdmin is the organization's configuration authority.
	permOrgAdmin = "org.admin"
)

type setAPIKeyAgentRequest struct {
	AgentType  string `json:"agent_type"`
	AgentLabel string `json:"agent_label,omitempty"`
	// ExpectedRevision is the agent_revision the client read. Required, so a
	// client that never looked cannot overwrite what another tab just set.
	ExpectedRevision *int64 `json:"expected_revision"`
}

// handleSetAPIKeyAgent implements PUT /auth/api-keys/{id}/agent.
func handleSetAPIKeyAgent(c *gin.Context, authz *authorizer, svc *application.APIKeyService, keyID string) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if !validAPIKeyID(c, keyID) {
		return
	}
	var req setAPIKeyAgentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.ExpectedRevision == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected_revision is required", "code": "expected_revision_required"})
		return
	}
	key, err := svc.SetAgent(c.Request.Context(), user, keyID, application.SetAgentInput{
		AgentType:        req.AgentType,
		AgentLabel:       req.AgentLabel,
		ExpectedRevision: *req.ExpectedRevision,
	})
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.JSON(http.StatusOK, apiKeyResponseFromKey(key, "", svc.BindingDeadline()))
}

// --- Projection -------------------------------------------------------------

type agentKeyProjection struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	IsSystem      bool   `json:"is_system"`
	Status        string `json:"status"`
	Own           bool   `json:"own"`
	OwnerUserID   int64  `json:"owner_user_id,omitempty"`
	OwnerEmail    string `json:"owner_email,omitempty"`
	OwnerName     string `json:"owner_name,omitempty"`
	DefaultTeamID int64  `json:"default_team_id,omitempty"`
	AgentRevision int64  `json:"agent_revision"`
}

// maxProjectedKeysPerClass bounds how many key identities one group carries
// per class (active / inactive). Acme's production organization holds 4,597
// keys, 4,504 of them expired CLI and task keys, and the first projection
// listed every one of them (1.2 MB, a 4,600-row table). The page this feeds is
// about the CURRENT assignment, so a group gets its active keys first, its
// inactive keys only on request, and never more than a page of either. The
// counts are always complete.
const maxProjectedKeysPerClass = 100

type agentGroupProjection struct {
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
	Label     string `json:"label"`
	// LinkedKeys counts keys currently assigned to this agent that are ACTIVE
	// — not revoked, expired or disabled — i.e. the keys that can still admit
	// a request under it. ExpiredKeys, DisabledKeys and RevokedKeys count the
	// rest, so the whole assignment is the sum of the four. All are CURRENT
	// facts and distinct from historical usage attribution.
	LinkedKeys   int `json:"linked_keys"`
	ExpiredKeys  int `json:"expired_keys"`
	DisabledKeys int `json:"disabled_keys"`
	RevokedKeys  int `json:"revoked_keys"`
	// LinkedOwners is the number of distinct owners of the ACTIVE keys.
	LinkedOwners int `json:"linked_owners"`
	// Keys carries the identities the caller may see (their own keys always;
	// every key when they hold org.admin in the organization): active keys
	// first, by name, at most maxProjectedKeysPerClass of them; inactive keys
	// follow only when the request asked for them (include_inactive=true),
	// most recently inactivated first — the EARLIEST of revoked_at,
	// disabled_at and an already-passed expiry, i.e. when the key actually
	// stopped working — under the same cap.
	Keys []agentKeyProjection `json:"keys"`
	// KeysOmitted is how many ACTIVE visible keys the cap left out.
	// InactiveKeysOmitted is how many inactive visible keys are not in Keys —
	// every one of them unless include_inactive was requested.
	KeysOmitted         int `json:"keys_omitted"`
	InactiveKeysOmitted int `json:"inactive_keys_omitted"`
}

// projectedKey pairs a key's projection with the ordering fact the wire shape
// does not carry: when an inactive key stopped being usable. A revoked or
// disabled key may carry an expiry far in the future, so its own timestamp is
// the honest one; only an expired key is ordered by its expiry.
type projectedKey struct {
	proj       agentKeyProjection
	inactiveAt time.Time
}

// inactiveSince is the moment a key left the active class: the EARLIEST of
// the events that ended it. A key that expired and was revoked afterwards
// stopped working at its expiry, so that is the time it is ordered by even
// though its status class is "revoked". Zero for an active key.
func inactiveSince(k authpostgres.AgentKeyView, status string, now time.Time) time.Time {
	var since time.Time
	switch status {
	case apikey.StatusRevoked:
		if k.RevokedAt != nil {
			since = *k.RevokedAt
		}
	case apikey.StatusDisabled:
		if k.DisabledAt != nil {
			since = *k.DisabledAt
		}
	case apikey.StatusExpired:
		since = k.ExpiresAt
	default:
		return time.Time{}
	}
	if !k.ExpiresAt.After(now) && (since.IsZero() || k.ExpiresAt.Before(since)) {
		since = k.ExpiresAt
	}
	return since
}

// groupAccumulator collects one agent group's keys before the cap is applied.
type groupAccumulator struct {
	group    *agentGroupProjection
	owners   map[int64]bool
	active   []projectedKey
	inactive []projectedKey
}

func newGroupAccumulator(group *agentGroupProjection) *groupAccumulator {
	return &groupAccumulator{group: group, owners: map[int64]bool{}}
}

// finish orders and caps the collected keys into the wire shape.
func (a *groupAccumulator) finish(includeInactive bool) agentGroupProjection {
	sort.SliceStable(a.active, func(i, j int) bool {
		if a.active[i].proj.Name != a.active[j].proj.Name {
			return a.active[i].proj.Name < a.active[j].proj.Name
		}
		return a.active[i].proj.ID < a.active[j].proj.ID
	})
	sort.SliceStable(a.inactive, func(i, j int) bool {
		if !a.inactive[i].inactiveAt.Equal(a.inactive[j].inactiveAt) {
			return a.inactive[i].inactiveAt.After(a.inactive[j].inactiveAt)
		}
		if a.inactive[i].proj.Name != a.inactive[j].proj.Name {
			return a.inactive[i].proj.Name < a.inactive[j].proj.Name
		}
		return a.inactive[i].proj.ID < a.inactive[j].proj.ID
	})
	g := *a.group
	g.LinkedOwners = len(a.owners)
	g.Keys = make([]agentKeyProjection, 0, minInt(len(a.active), maxProjectedKeysPerClass))
	for _, k := range a.active[:minInt(len(a.active), maxProjectedKeysPerClass)] {
		g.Keys = append(g.Keys, k.proj)
	}
	g.KeysOmitted = len(a.active) - len(g.Keys)
	g.InactiveKeysOmitted = len(a.inactive)
	if includeInactive {
		shown := minInt(len(a.inactive), maxProjectedKeysPerClass)
		for _, k := range a.inactive[:shown] {
			g.Keys = append(g.Keys, k.proj)
		}
		g.InactiveKeysOmitted = len(a.inactive) - shown
	}
	return g
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type agentIdentityProjection struct {
	AgentID        string    `json:"agent_id"`
	AgentType      string    `json:"agent_type"`
	Label          string    `json:"label"`
	LastAssignedAt time.Time `json:"last_assigned_at"`
}

type agentAssignmentsResponse struct {
	Scope          string `json:"scope"`
	OrganizationID int64  `json:"organization_id"`
	// CanViewIdentities says whether Keys carries EVERY key (org.admin) or only
	// the caller's own. Counts are complete either way.
	CanViewIdentities bool                      `json:"can_view_identities"`
	Agents            []agentGroupProjection    `json:"agents"`
	Unassigned        agentGroupProjection      `json:"unassigned"`
	Historical        []agentIdentityProjection `json:"historical"`
	Catalog           []string                  `json:"catalog"`
}

// handleListAgentAssignments implements GET /auth/api-keys/agents.
func handleListAgentAssignments(c *gin.Context, authz *authorizer) {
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
		// Same default the identity endpoint applies: a caller who never
		// switched acts in their first membership.
		identity, _, err := authz.storeIdentity(c.Request.Context(), c.Request.Header)
		if err == nil {
			orgID = authz.withDefaultActiveOrg(c.Request.Context(), identity).organizationID()
		}
	}
	if orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no active organization", "code": "organization_required"})
		return
	}
	scope := strings.ToLower(strings.TrimSpace(c.DefaultQuery("scope", "me")))
	// include_inactive=true adds the expired, disabled and revoked keys the
	// caller may see to each group's key list (still capped). The default
	// answer carries active keys only; the counts are complete either way.
	includeInactive := strings.EqualFold(strings.TrimSpace(c.Query("include_inactive")), "true")
	var (
		keys              []authpostgres.AgentKeyView
		historical        []authpostgres.AgentIdentityView
		canViewIdentities bool
		err               error
	)
	switch scope {
	case "me":
		canViewIdentities = true
		keys, err = authz.store.ListUserAgentKeys(c.Request.Context(), user.ID, orgID)
	case "org":
		snapshot, serr := authz.permissionSnapshot(c.Request.Context(), c.Request.Header)
		if serr != nil {
			status := http.StatusBadGateway
			if credentialRejected(serr) {
				status = http.StatusUnauthorized
			}
			c.JSON(status, gin.H{"error": "permission snapshot unavailable"})
			return
		}
		orgScope := contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}
		if !authrbac.Can(snapshot, orgScope, permOrgUsageView) {
			c.JSON(http.StatusForbidden, gin.H{"error": "organization usage access is required", "code": "permission_denied"})
			return
		}
		canViewIdentities = authrbac.Can(snapshot, orgScope, permOrgAdmin)
		keys, err = authz.store.ListOrganizationAgentKeys(c.Request.Context(), orgID)
		if err == nil {
			historical, err = authz.store.ListOrganizationAgentIdentities(c.Request.Context(), orgID)
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "scope must be me or org"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list agent assignments"})
		return
	}
	c.JSON(http.StatusOK, projectAgentAssignments(scope, orgID, user.ID, canViewIdentities, includeInactive, keys, historical, time.Now()))
}

// projectAgentAssignments groups an organization's (or a caller's) keys by
// agent identity and redacts what the caller may not see. Pure, so it is
// unit-tested without a store.
//
// Every key is COUNTED in its status class (active / expired / disabled /
// revoked); only the keys the caller may see are LISTED, active ones first (by
// name) and inactive ones only when includeInactive is set (most recently
// inactivated first), each class capped at maxProjectedKeysPerClass.
func projectAgentAssignments(scope string, orgID, callerID int64, canViewIdentities, includeInactive bool, keys []authpostgres.AgentKeyView, historical []authpostgres.AgentIdentityView, now time.Time) agentAssignmentsResponse {
	groups := map[string]*groupAccumulator{}
	order := []string{}
	unassigned := newGroupAccumulator(&agentGroupProjection{AgentID: "", AgentType: "", Label: "Unassigned"})
	for _, k := range keys {
		acc := unassigned
		if k.AgentKey != "" {
			existing, ok := groups[k.AgentKey]
			if !ok {
				existing = newGroupAccumulator(&agentGroupProjection{
					AgentID:   k.AgentKey,
					AgentType: k.AgentType,
					Label:     agentattr.DisplayName(agentattr.Type(k.AgentType), k.AgentLabel),
				})
				groups[k.AgentKey] = existing
				order = append(order, k.AgentKey)
			}
			acc = existing
		}
		status := apikey.Status(apikey.Key{
			RevokedAt: k.RevokedAt, DisabledAt: k.DisabledAt, ExpiresAt: k.ExpiresAt,
		}, now)
		switch status {
		case apikey.StatusRevoked:
			acc.group.RevokedKeys++
		case apikey.StatusExpired:
			acc.group.ExpiredKeys++
		case apikey.StatusDisabled:
			acc.group.DisabledKeys++
		default:
			acc.group.LinkedKeys++
			if k.OwnerUserID != 0 {
				acc.owners[k.OwnerUserID] = true
			}
		}
		own := k.OwnerUserID != 0 && k.OwnerUserID == callerID
		if !canViewIdentities && !own {
			continue
		}
		pk := projectedKey{
			inactiveAt: inactiveSince(k, status, now),
			proj: agentKeyProjection{
				ID:            k.ID,
				Name:          k.Name,
				Kind:          k.Kind,
				IsSystem:      k.IsSystem,
				Status:        status,
				Own:           own,
				OwnerUserID:   k.OwnerUserID,
				OwnerEmail:    k.OwnerEmail,
				OwnerName:     k.OwnerName,
				DefaultTeamID: k.DefaultTeamID,
				AgentRevision: k.AgentRevision,
			},
		}
		if status == apikey.StatusActive {
			acc.active = append(acc.active, pk)
		} else {
			acc.inactive = append(acc.inactive, pk)
		}
	}
	sort.Strings(order)
	agents := make([]agentGroupProjection, 0, len(order))
	for _, id := range order {
		agents = append(agents, groups[id].finish(includeInactive))
	}
	// Historical identities: ever assigned in the organization but with no
	// current key — a retired agent whose usage rows still exist.
	hist := make([]agentIdentityProjection, 0)
	for _, h := range historical {
		if _, live := groups[h.AgentKey]; live || h.AgentKey == "" {
			continue
		}
		hist = append(hist, agentIdentityProjection{
			AgentID:        h.AgentKey,
			AgentType:      h.AgentType,
			Label:          agentattr.DisplayName(agentattr.Type(h.AgentType), h.AgentLabel),
			LastAssignedAt: h.LastAssignedAt,
		})
	}
	catalog := make([]string, 0, 4)
	for _, t := range agentattr.BuiltinTypes() {
		catalog = append(catalog, string(t))
	}
	catalog = append(catalog, string(agentattr.TypeCustom))
	return agentAssignmentsResponse{
		Scope:             scope,
		OrganizationID:    orgID,
		CanViewIdentities: canViewIdentities,
		Agents:            agents,
		Unassigned:        unassigned.finish(includeInactive),
		Historical:        hist,
		Catalog:           catalog,
	}
}
