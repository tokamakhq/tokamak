// user_directory_handlers.go — the service-token-gated surface core's
// platform-admin People page reads to answer "what has this person got, and
// when did they last use it".
//
//	GET  /api/auth/internal/users/{id}/api-keys       keys the person owns
//	GET  /api/auth/internal/users/{id}/sessions       credential leases + CLI device logins
//	POST /api/auth/internal/users/{id}/sessions/revoke  sign the person out everywhere
//	GET  /api/auth/internal/users/{id}/organizations  memberships, personal org flagged
//	GET  /api/auth/internal/users/directory?ids=1,2   one page of People rows, rolled up
//	GET  /api/auth/internal/users/directory/platform-roles?roles=admin,owner
//	                                                  who holds which platform role (complete set)
//	GET  /api/auth/internal/users/directory/platform-role-names
//	                                                  the platform-scope role catalog, by name
//
// Distinct from user_admin_handlers.go, which owns the suspend/activate kill
// switch, and from the self-serve /auth/api-keys surface, which pins the
// caller's own id. This file is the only place auth answers those questions
// about SOMEONE ELSE, and it does so only for a peer service holding the
// tokamak-auth service-token audience — core gates the human behind
// admin.users.manage before it ever calls here.
//
// No hash, no token, no secret leaves this file.
package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// directoryKeyResponse is the key projection the People page renders.
//
// Deliberately NOT apiKeyResponse: that shape carries binding-deadline and
// provisioning fields whose meaning is "what must this key's OWNER do next",
// which is advice for the owner, not a fact about them. The operator view
// needs identity, lifecycle instants and what the key is being used as.
type directoryKeyResponse struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Prefix         string     `json:"prefix"`
	Suffix         string     `json:"suffix"`
	Source         string     `json:"source"`
	Kind           string     `json:"kind"`
	IsSystem       bool       `json:"is_system"`
	Status         string     `json:"status"`
	OrganizationID int64      `json:"organization_id,omitempty"`
	DefaultTeamID  int64      `json:"default_team_id,omitempty"`
	ClientName     string     `json:"client_name,omitempty"`
	AgentType      string     `json:"agent_type,omitempty"`
	AgentLabel     string     `json:"agent_label,omitempty"`
	AgentID        string     `json:"agent_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	DisabledAt     *time.Time `json:"disabled_at,omitempty"`
}

type directorySessionResponse struct {
	ID        string     `json:"id"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Live      bool       `json:"live"`
}

type directoryCLILoginResponse struct {
	ID         string     `json:"id"`
	ClientName string     `json:"client_name,omitempty"`
	Status     string     `json:"status"`
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
	ClaimedAt  *time.Time `json:"claimed_at,omitempty"`
	ExpiresAt  time.Time  `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

type directoryOrgResponse struct {
	ID         int64  `json:"id"`
	PublicID   string `json:"public_id"`
	Name       string `json:"name"`
	Slug       string `json:"slug"`
	Role       string `json:"role"`
	Active     bool   `json:"active"`
	IsPersonal bool   `json:"is_personal"`
}

type directorySummaryResponse struct {
	UserID             string     `json:"user_id"`
	KeysTotal          int64      `json:"keys_total"`
	KeysLive           int64      `json:"keys_live"`
	LastKeyUsedAt      *time.Time `json:"last_key_used_at,omitempty"`
	FirstKeyCreatedAt  *time.Time `json:"first_key_created_at,omitempty"`
	Disabled           bool       `json:"disabled"`
	OrgCount           int64      `json:"org_count"`
	PrimaryOrgName     string     `json:"primary_org_name,omitempty"`
	PrimaryOrgRole     string     `json:"primary_org_role,omitempty"`
	PrimaryOrgPersonal bool       `json:"primary_org_is_personal"`
	LiveSessions       int64      `json:"live_sessions"`
	PlatformAdmin      bool       `json:"platform_admin"`
	PlatformRoles      []string   `json:"platform_roles"`
}

// handleUserDirectoryRoutes dispatches the read surface above. Returns true
// once it has handled (or rejected) the request; false leaves the path to the
// sibling dispatchers that share the /internal/users/ prefix — the suspend
// verbs in user_admin_handlers.go and the system-key mint in
// api_key_handlers.go.
func handleUserDirectoryRoutes(c *gin.Context, store *authpostgres.Store, serviceTokens *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	if c.Request.Method == http.MethodGet &&
		(path == "/api/auth/internal/users/service-principal-names" || path == "/auth/internal/users/service-principal-names") {
		handleServicePrincipalNames(c, store, serviceTokens)
		return true
	}

	if c.Request.Method == http.MethodGet &&
		(path == "/api/auth/internal/users/directory" || path == "/auth/internal/users/directory") {
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleDirectorySummaries(c, store)
		return true
	}

	if c.Request.Method == http.MethodGet &&
		(path == "/api/auth/internal/users/directory/platform-roles" || path == "/auth/internal/users/directory/platform-roles") {
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handlePlatformRoleHolders(c, store)
		return true
	}

	if c.Request.Method == http.MethodGet &&
		(path == "/api/auth/internal/users/directory/platform-role-names" || path == "/auth/internal/users/directory/platform-role-names") {
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		names, err := store.PlatformRoleNames(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list platform roles"})
			return true
		}
		c.JSON(http.StatusOK, gin.H{"data": names, "total": len(names)})
		return true
	}

	userID, segments, ok := internalUserPathSegments(path)
	if !ok || len(segments) == 0 {
		return false
	}

	switch {
	case c.Request.Method == http.MethodGet && len(segments) == 1 && segments[0] == "api-keys":
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleDirectoryAPIKeys(c, store, userID)
		return true

	case c.Request.Method == http.MethodGet && len(segments) == 1 && segments[0] == "sessions":
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleDirectorySessions(c, store, userID)
		return true

	case c.Request.Method == http.MethodPost && len(segments) == 2 &&
		segments[0] == "sessions" && segments[1] == "revoke":
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleDirectoryRevokeSessions(c, store, userID)
		return true

	case c.Request.Method == http.MethodGet && len(segments) == 1 && segments[0] == "organizations":
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleDirectoryOrganizations(c, store, userID)
		return true
	}

	return false
}

func handleDirectoryAPIKeys(c *gin.Context, store *authpostgres.Store, userID int64) {
	// includeSystem=true: an operator investigating a fault wants to see the
	// system key too. The self-serve list hides them because they are not the
	// owner's to manage, which is a different question.
	keys, err := store.ListAPIKeys(c.Request.Context(), userID, true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list api keys"})
		return
	}
	now := time.Now()
	data := make([]directoryKeyResponse, 0, len(keys))
	for _, k := range keys {
		kind := k.Kind
		if kind == "" {
			kind = apikey.KindInference
		}
		data = append(data, directoryKeyResponse{
			ID:             k.ID,
			Name:           k.Name,
			Prefix:         k.Prefix,
			Suffix:         k.Suffix,
			Source:         k.Source,
			Kind:           string(kind),
			IsSystem:       k.IsSystem,
			Status:         apikey.Status(k, now),
			OrganizationID: k.OrganizationID,
			DefaultTeamID:  k.DefaultTeamID,
			ClientName:     k.ClientName,
			AgentType:      k.AgentType,
			AgentLabel:     k.AgentLabel,
			AgentID:        k.AgentID,
			CreatedAt:      k.CreatedAt,
			ExpiresAt:      k.ExpiresAt,
			LastUsedAt:     k.LastUsedAt,
			RevokedAt:      k.RevokedAt,
			DisabledAt:     k.DisabledAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "total": len(data)})
}

func handleDirectorySessions(c *gin.Context, store *authpostgres.Store, userID int64) {
	ctx := c.Request.Context()
	sessions, err := store.AdminListSessions(ctx, userID, parseLimit(c.Query("limit"), 50, 200))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list sessions"})
		return
	}
	now := time.Now()
	data := make([]directorySessionResponse, 0, len(sessions))
	live := 0
	for _, s := range sessions {
		ok := s.Live(now)
		if ok {
			live++
		}
		data = append(data, directorySessionResponse{
			ID:        s.ID,
			CreatedAt: s.CreatedAt,
			ExpiresAt: s.ExpiresAt,
			RevokedAt: s.RevokedAt,
			Live:      ok,
		})
	}

	// CLI device-flow rows are swept shortly after they expire, so this list
	// is "in flight right now", never a history. Reported under its own key so
	// the console can say that rather than implying the person never used the
	// CLI.
	cli, err := store.ListCLILogins(ctx, userID, 20)
	if err != nil {
		cli = nil
	}
	cliData := make([]directoryCLILoginResponse, 0, len(cli))
	for _, r := range cli {
		cliData = append(cliData, directoryCLILoginResponse{
			ID:         r.ID,
			ClientName: r.ClientName,
			Status:     r.Status,
			ApprovedAt: r.ApprovedAt,
			ClaimedAt:  r.ClaimedAt,
			ExpiresAt:  r.ExpiresAt,
			CreatedAt:  r.CreatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"data":          data,
		"live":          live,
		"total":         len(data),
		"cli_logins":    cliData,
		"cli_ephemeral": true,
	})
}

func handleDirectoryRevokeSessions(c *gin.Context, store *authpostgres.Store, userID int64) {
	revoked, err := store.AdminRevokeSessions(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to revoke sessions"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"user_id": strconv.FormatInt(userID, 10),
		"revoked": revoked,
	})
}

func handleDirectoryOrganizations(c *gin.Context, store *authpostgres.Store, userID int64) {
	orgs, err := store.ListUserOrganizations(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list organizations"})
		return
	}
	data := make([]directoryOrgResponse, 0, len(orgs))
	for _, o := range orgs {
		data = append(data, directoryOrgResponse{
			ID:         o.ID,
			PublicID:   o.PublicID,
			Name:       o.Name,
			Slug:       o.Slug,
			Role:       o.Role,
			Active:     o.Active,
			IsPersonal: o.IsPersonal,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "total": len(data)})
}

func handleDirectorySummaries(c *gin.Context, store *authpostgres.Store) {
	ids := parseUserIDCSV(c.Query("ids"))
	if len(ids) == 0 {
		c.JSON(http.StatusOK, gin.H{"data": []directorySummaryResponse{}})
		return
	}
	// One page of People is twenty rows; the cap is generous enough for a
	// wider page and small enough that a mistyped query cannot ask auth to
	// roll up the whole platform in one statement.
	if len(ids) > 200 {
		ids = ids[:200]
	}
	summaries, err := store.DirectorySummaries(c.Request.Context(), ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to summarize users"})
		return
	}
	data := make([]directorySummaryResponse, 0, len(summaries))
	for _, id := range ids {
		s, ok := summaries[id]
		if !ok {
			continue
		}
		data = append(data, directorySummaryResponse{
			UserID:             strconv.FormatInt(s.UserID, 10),
			KeysTotal:          s.KeysTotal,
			KeysLive:           s.KeysLive,
			LastKeyUsedAt:      s.LastKeyUsedAt,
			FirstKeyCreatedAt:  s.FirstKeyCreated,
			Disabled:           s.Disabled,
			OrgCount:           s.OrgCount,
			PrimaryOrgName:     s.PrimaryOrgName,
			PrimaryOrgRole:     s.PrimaryOrgRole,
			PrimaryOrgPersonal: s.PrimaryOrgIsPer,
			LiveSessions:       s.LiveSessions,
			PlatformAdmin:      s.PlatformAdmin,
			PlatformRoles:      nonNilStrings(s.PlatformRoles),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "total": len(data)})
}

type platformRoleHolderResponse struct {
	UserID string   `json:"user_id"`
	Roles  []string `json:"roles"`
}

// handlePlatformRoleHolders answers the People list's Platform role filter
// with the COMPLETE holder set: core applies it in SQL before paginating, so
// a partial answer would be a wrong page, not a short one. `complete: true`
// lets core tell this answer apart from an older auth that does not know the
// route. No roles (or roles=*) means every platform role.
func handlePlatformRoleHolders(c *gin.Context, store *authpostgres.Store) {
	var roles []string
	raw := strings.TrimSpace(c.Query("roles"))
	if raw != "" && raw != "*" {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if !validRoleName(name) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role name"})
				return
			}
			roles = append(roles, name)
		}
	}
	holders, err := store.PlatformRoleHolders(c.Request.Context(), roles)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list platform role holders"})
		return
	}
	data := make([]platformRoleHolderResponse, 0, len(holders))
	for id, r := range holders {
		data = append(data, platformRoleHolderResponse{UserID: strconv.FormatInt(id, 10), Roles: nonNilStrings(r)})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "total": len(data), "complete": true})
}

// validRoleName admits the catalog's role-name shape (lowercase words joined
// by underscores) and nothing else, so a filter value can never carry a
// separator or SQL into the array literal.
func validRoleName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// internalUserPathSegments parses /api/auth/internal/users/{id}/{rest...} and
// returns the id plus the remaining segments. Unlike
// internalUserActionFromPath it does not fix the segment count, because the
// revoke verb is two deep.
func internalUserPathSegments(path string) (int64, []string, bool) {
	for _, prefix := range []string{"/api/auth/internal/users/", "/auth/internal/users/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.Trim(strings.TrimPrefix(path, prefix), "/")
		if remainder == "" {
			return 0, nil, false
		}
		parts := strings.Split(remainder, "/")
		userID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || userID <= 0 {
			return 0, nil, false
		}
		return userID, parts[1:], true
	}
	return 0, nil, false
}

func parseLimit(raw string, fallback, max int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return fallback
	}
	if n > max {
		return max
	}
	return n
}
