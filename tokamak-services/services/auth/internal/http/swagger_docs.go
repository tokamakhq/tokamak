package httpapi

// Annotation-only stubs for swag init.
//
// IMPORTANT: every function in this file is intentionally uncallable —
// they exist solely so `swag init` can parse the godoc-style
// `@Summary / @Tags / @Router` lines above them. The real handlers
// live in token_handlers.go, authorize.go, api_key_handlers.go, etc.
// If you're tempted to delete the "dead code", don't: the function
// bodies must stay (empty), and they must reference the
// `Swagger*` request/response types below so swag emits them into
// the OpenAPI components.

// SwaggerError is the canonical error envelope this service returns
// on 4xx/5xx.
type SwaggerError struct {
	Error string `json:"error" example:"invalid credentials"`
}

// SwaggerLoginRequest documents the preview-login payload.
type SwaggerLoginRequest struct {
	Email string `json:"email" example:"alice@corp.test"`
}

// SwaggerLoginResponse documents the login response.
type SwaggerLoginResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in" example:"3600"`
}

// SwaggerRefreshRequest documents the refresh payload.
type SwaggerRefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// SwaggerIdentity documents the principal identity returned by
// /v1/me/identity and /api/auth/identity.
type SwaggerIdentity struct {
	ID         string   `json:"id"`
	Email      string   `json:"email"`
	Subject    string   `json:"subject"`
	AuthMethod string   `json:"auth_method" enums:"jwt,api_key,service"`
	Roles      []string `json:"roles"`
	// APIKeyID is the canonical api_keys id (UUID) when the caller
	// authenticated with an API key; absent otherwise. The gateway mints it
	// into the delegation JWT as tokamak.principal.api_key_id.
	APIKeyID string `json:"api_key_id,omitempty"`
	// KeyClass mirrors the key's kind for API-key callers; absent for every
	// other credential shape. The gateway enforces class routing on it.
	KeyClass string `json:"key_class,omitempty" enums:"inference,management"`
	// BillingSubjectID is the canonical billing subject (`org_…`, the core
	// organizations.public_id) that PAYS for requests made with this
	// credential. Absent means the principal is unbound and is therefore
	// free-models-only. It is NOT interchangeable with organization_id: that
	// one is a numeric RBAC/analytics scope and, for an API key, can resolve
	// to an org the key does not bill.
	BillingSubjectID     string `json:"billing_subject_id,omitempty" example:"org_0123456789abcdef"`
	OrganizationID       int64  `json:"organization_id"`
	ActiveOrganizationID int64  `json:"active_organization_id,omitempty"`
	RBACVersion          int64  `json:"rbac_version"`
}

// SwaggerAuthorizeRequest documents the request body for POST /api/auth/authorize.
type SwaggerAuthorizeRequest struct {
	Service        string `json:"service" enums:"core,ads,auth"`
	Method         string `json:"method" example:"POST"`
	Path           string `json:"path" example:"/v1/admin/active-org/usage"`
	Permission     string `json:"permission" example:"org.admin"`
	ScopeKind      string `json:"scope_kind,omitempty" enums:"platform,org,team"`
	ScopeID        int64  `json:"scope_id,omitempty"`
	OrganizationID int64  `json:"organization_id,omitempty"`
}

// SwaggerAuthorizeResponse documents the response from POST /api/auth/authorize.
type SwaggerAuthorizeResponse struct {
	Allowed         bool  `json:"allowed"`
	OrganizationID  int64 `json:"organization_id,omitempty"`
	SnapshotVersion int64 `json:"snapshot_version"`
}

// SwaggerAPIKey documents the API key resource.
type SwaggerAPIKey struct {
	ID     string `json:"id"`
	Name   string `json:"name" example:"ci-key"`
	Prefix string `json:"prefix" example:"sk_live_abcd"`
	// Kind is the key CLASS. inference keys may call the LLM dialects;
	// management keys are control-plane only and are refused with 403 on
	// /v1/chat/completions, /v1/messages, /v1/responses and /v1/images/*.
	Kind      string `json:"kind" enums:"inference,management"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at,omitempty"`
	// DisabledAt is the reversible-disable instant; absent means enabled.
	// Distinct from revoked_at, which is terminal.
	DisabledAt string `json:"disabled_at,omitempty"`
	RevokedAt  string `json:"revoked_at,omitempty"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	Status     string `json:"status" enums:"active,disabled,expired,revoked"`

	// BillingSubjectID is the payer this key spends against (`org_…`).
	// Immutable once set; absent means unbound.
	BillingSubjectID string `json:"billing_subject_id,omitempty" example:"org_0123456789abcdef"`
	// OrganizationID is the numeric RBAC/analytics scope the key is bound to
	// (0/absent when unbound). Not the payer — see billing_subject_id.
	OrganizationID int64 `json:"organization_id,omitempty"`
	// BindingState distinguishes "not yet" from "never, by grandfather".
	// pending_org keys cannot serve inference AT ALL (not even free models);
	// legacy_unbound keys are free-models-only.
	BindingState string `json:"binding_state" enums:"bound,pending_org,legacy_unbound"`
	// Unbound is true when the key has no payer.
	Unbound bool `json:"unbound"`
	// BindingRequiredAfter is the configured API_KEY_BINDING_DEADLINE,
	// reported on unbound keys only and only when a deadline is configured.
	BindingRequiredAfter string `json:"binding_required_after,omitempty"`
	// ProvisioningState is the personal-org provisioning state this key waits
	// on; absent when it is not waiting on one.
	ProvisioningState string `json:"provisioning_state,omitempty" enums:"REQUESTED,PROVISIONED_CORE,PROVISIONED_BOTH,ACTIVE,BLOCKED,FAILED,ABANDONED"`
	// ProvisioningIntentID identifies the intent, for support lookups.
	ProvisioningIntentID string `json:"provisioning_intent_id,omitempty"`

	// DefaultTeamID is the team chosen at creation, immutable (000025); absent
	// when none was chosen.
	DefaultTeamID int64 `json:"default_team_id,omitempty" example:"7"`
	// AttributedTeamID is the team this key's requests attribute to right now,
	// computed on every read: default_team_id when set, else the team derived
	// from the owner's live membership for a key minted before the team
	// question (before the attribution cutoff), else absent. Equal to default_team_id
	// means fixed; present while default_team_id is absent means derived and
	// following membership changes.
	AttributedTeamID int64 `json:"attributed_team_id,omitempty" example:"7"`
}

// SwaggerSetAPIKeyAgentRequest documents PUT /api/auth/api-keys/{id}/agent —
// the classification-only edit. It changes nothing but the agent columns.
type SwaggerSetAPIKeyAgentRequest struct {
	// AgentType is the manual classification: claude_code | codex | opencode |
	// custom. Empty clears the assignment (Unassigned).
	AgentType string `json:"agent_type" enums:"claude_code,codex,opencode,custom" example:"custom"`
	// AgentLabel names a custom agent (1-60 printable characters). Only with
	// agent_type custom; refused on a built-in type.
	AgentLabel string `json:"agent_label,omitempty" example:"Support assistant"`
	// ExpectedRevision is the agent_revision the client read. Required; a
	// value behind the current one is refused with 409 agent_revision_stale.
	ExpectedRevision int64 `json:"expected_revision" example:"0"`
}

// SwaggerAgentAssignments documents GET /api/auth/api-keys/agents — the
// sanitized projection of key→agent assignments the Agents page joins to
// usage. It carries no secret, hash, prefix or suffix.
type SwaggerAgentAssignments struct {
	Scope          string `json:"scope" enums:"me,org"`
	OrganizationID int64  `json:"organization_id"`
	// CanViewIdentities is true when keys carries every key with its owner
	// (org.admin); otherwise only the caller's own keys are named and the
	// per-agent counts stand alone.
	CanViewIdentities bool                     `json:"can_view_identities"`
	Agents            []SwaggerAgentGroup      `json:"agents"`
	Unassigned        SwaggerAgentGroup        `json:"unassigned"`
	Historical        []SwaggerAgentHistorical `json:"historical"`
	Catalog           []string                 `json:"catalog" example:"claude_code,codex,opencode,custom"`
}

// SwaggerAgentGroup documents one agent identity's current assignment. Counts
// cover every key; the listing is capped and redaction-aware.
type SwaggerAgentGroup struct {
	// AgentID is the stable grouping identity; empty for the Unassigned group.
	AgentID   string `json:"agent_id" example:"claude_code"`
	AgentType string `json:"agent_type" example:"claude_code"`
	Label     string `json:"label" example:"Claude Code"`
	// LinkedKeys counts ACTIVE keys (able to call); the next three count the
	// rest, so the four sum to the whole assignment.
	LinkedKeys   int `json:"linked_keys"`
	ExpiredKeys  int `json:"expired_keys"`
	DisabledKeys int `json:"disabled_keys"`
	RevokedKeys  int `json:"revoked_keys"`
	// LinkedOwners counts distinct owners of the active keys.
	LinkedOwners int `json:"linked_owners"`
	// Keys lists the identities the caller may see: active keys first (by
	// name, at most 100), then — only with include_inactive=true — inactive
	// keys, most recently inactivated first (at most 100).
	Keys []SwaggerAgentKey `json:"keys"`
	// KeysOmitted is how many active visible keys the cap left out;
	// InactiveKeysOmitted how many inactive visible keys are not listed (all
	// of them unless include_inactive was requested).
	KeysOmitted         int `json:"keys_omitted"`
	InactiveKeysOmitted int `json:"inactive_keys_omitted"`
}

// SwaggerAgentKey documents one listed key. Never a secret, hash, prefix or
// suffix; owner fields appear only for org.admin (or the caller's own keys).
type SwaggerAgentKey struct {
	ID            string `json:"id"`
	Name          string `json:"name" example:"ci-key"`
	Kind          string `json:"kind" enums:"inference,management"`
	IsSystem      bool   `json:"is_system"`
	Status        string `json:"status" enums:"active,expired,disabled,revoked"`
	Own           bool   `json:"own"`
	OwnerUserID   int64  `json:"owner_user_id,omitempty"`
	OwnerEmail    string `json:"owner_email,omitempty"`
	OwnerName     string `json:"owner_name,omitempty"`
	DefaultTeamID int64  `json:"default_team_id,omitempty"`
	AgentRevision int64  `json:"agent_revision"`
}

// SwaggerAgentHistorical documents an identity that was assigned in the
// organization at some point but has no current key.
type SwaggerAgentHistorical struct {
	AgentID        string `json:"agent_id"`
	AgentType      string `json:"agent_type"`
	Label          string `json:"label"`
	LastAssignedAt string `json:"last_assigned_at" example:"2026-09-01T00:00:00Z"`
}

// SwaggerBindAPIKeyRequest documents POST /api/auth/api-keys/{id}/bind — the
// single seam through which a grandfathered UNBOUND key acquires a payer.
type SwaggerBindAPIKeyRequest struct {
	// OrganizationID is the org to bind to. The caller must be an active
	// member of it. Binding an already-bound key is refused with 409.
	OrganizationID int64 `json:"organization_id" example:"42"`
}

// SwaggerCreateAPIKey documents the create-API-key response.
type SwaggerCreateAPIKey struct {
	Key SwaggerAPIKey `json:"key"`
	// Token is returned exactly once; the caller must persist it.
	Token string `json:"token" example:"sk_live_..."`
}

// SwaggerCreateAPIKeyRequest documents the create-API-key request.
type SwaggerCreateAPIKeyRequest struct {
	Name      string `json:"name" example:"ci-key"`
	ExpiresIn string `json:"expires_in,omitempty" example:"720h"`
	// Kind is the key class. Omitted defaults to "inference".
	Kind string `json:"kind,omitempty" enums:"inference,management"`
	// OrganizationID names the org to bind the key to. Omit it and the binding
	// is resolved server-side (active org, else sole org, else a personal-org
	// provisioning intent). A caller in several orgs with none active gets 400
	// organization_required rather than a guessed payer.
	OrganizationID int64 `json:"organization_id,omitempty" example:"42"`
	// DefaultTeamID attributes the key's requests to one of the caller's teams
	// in the bound organization. Requires an explicit organization_id and an
	// inference key; a team the caller is not on is refused 403
	// default_team_unavailable. Immutable once minted. Omit for no attribution.
	DefaultTeamID int64 `json:"default_team_id,omitempty" example:"7"`
	// AgentType is the optional manual agent classification (agent_label
	// accompanies only "custom"). It grants nothing and can be changed later.
	AgentType  string `json:"agent_type,omitempty" enums:"claude_code,codex,opencode,custom"`
	AgentLabel string `json:"agent_label,omitempty" example:"Support assistant"`
}

// SwaggerServiceToken documents the service token resource.
type SwaggerServiceToken struct {
	ID        string   `json:"id"`
	Audience  string   `json:"audience" example:"tokamak-core"`
	Scopes    []string `json:"scopes"`
	IssuedAt  string   `json:"issued_at"`
	ExpiresAt string   `json:"expires_at"`
}

// SwaggerRBACAssignment documents an RBAC assignment.
type SwaggerRBACAssignment struct {
	ID          string `json:"id"`
	PrincipalID int64  `json:"principal_id"`
	Role        string `json:"role" example:"team.admin"`
	ScopeKind   string `json:"scope_kind"`
	ScopeID     int64  `json:"scope_id"`
}

// Login godoc
//
//	@Summary		Preview-mode login
//	@Description	Issues an access + refresh token for development. Production logins use the Keycloak OIDC flow handled by the upstream IdP; this route exists only when PREVIEW_AUTH_MODE=oauth.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerLoginRequest	true	"login payload"
//	@Success		200		{object}	SwaggerLoginResponse
//	@Failure		400		{object}	SwaggerError
//	@Failure		401		{object}	SwaggerError
//	@Router			/api/auth/preview-login [post]
func docsLogin() {}

// RefreshToken godoc
//
//	@Summary		Refresh access token
//	@Description	Exchange a refresh token for a fresh access + refresh pair. Rotates the refresh token (one-time-use).
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerRefreshRequest	true	"refresh payload"
//	@Success		200		{object}	SwaggerLoginResponse
//	@Failure		401		{object}	SwaggerError
//	@Router			/api/auth/refresh-token [post]
func docsRefreshToken() {}

// Logout godoc
//
//	@Summary		Revoke a session
//	@Description	Marks the current refresh token as revoked. Access tokens age out naturally (1h TTL).
//	@Tags			auth
//	@Produce		json
//	@Success		200
//	@Router			/api/auth/logout [post]
//	@Security		BearerAuth
func docsLogout() {}

// Identity godoc
//
//	@Summary		Resolve the calling principal
//	@Description	Returns the caller's identity. Used by the gateway to terminate auth before minting delegation JWTs. Accepts JWT (Keycloak RS256 or self-signed HS256) or API key (sk_*).
//	@Tags			auth
//	@Produce		json
//	@Success		200	{object}	SwaggerIdentity
//	@Failure		401	{object}	SwaggerError
//	@Router			/v1/me/identity [get]
//	@Security		BearerAuth
func docsIdentity() {}

// Authorize godoc
//
//	@Summary		Authorize a route + scope + permission
//	@Description	The gateway calls this BEFORE minting a delegation JWT to a downstream service. Returns allowed=true on success along with the RBAC snapshot version so the downstream can include it in tokens.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerAuthorizeRequest	true	"authorization request"
//	@Success		200		{object}	SwaggerAuthorizeResponse
//	@Failure		401		{object}	SwaggerError
//	@Failure		403		{object}	SwaggerError	"permission denied"
//	@Router			/api/auth/authorize [post]
//	@Security		BearerAuth
func docsAuthorize() {}

// ValidateAPIKey godoc
//
//	@Summary		Validate an API key
//	@Description	Lookup an `sk_*` key against the database and return the bound principal. Used by internal callers; client code should rely on the Bearer-Auth flow instead.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Success		200	{object}	SwaggerIdentity
//	@Failure		401	{object}	SwaggerError
//	@Router			/api/auth/validate-api-key [post]
func docsValidateAPIKey() {}

// CreateAPIKey godoc
//
//	@Summary		Create an API key
//	@Description	Issues a new sk_* token bound to the calling principal. The token is returned exactly once.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerCreateAPIKeyRequest	true	"create payload"
//	@Success		201		{object}	SwaggerCreateAPIKey
//	@Failure		401		{object}	SwaggerError
//	@Router			/api/auth/api-keys [post]
//	@Security		BearerAuth
func docsCreateAPIKey() {}

// ListAPIKeys godoc
//
//	@Summary		List API keys for the calling principal
//	@Description	Without ids: the caller's inventory (system keys only with include_system=true). With ids: just the named keys, system keys included, ids the caller does not own omitted — at most 200 per request.
//	@Tags			auth
//	@Produce		json
//	@Param			include_system	query		bool	false	"include system keys in the inventory listing"
//	@Param			ids	query		string	false	"comma-separated key ids to return by name (max 200; system keys included)"
//	@Success		200	{array}		SwaggerAPIKey
//	@Failure		400	{object}	SwaggerError	"ids malformed or more than 200"
//	@Failure		401	{object}	SwaggerError
//	@Router			/api/auth/api-keys [get]
//	@Security		BearerAuth
func docsListAPIKeys() {}

// GetAPIKey godoc
//
//	@Summary		Get one of the caller's API keys
//	@Description	Returns the key's class (kind) and lifecycle state, including the reversible disabled_at.
//	@Tags			auth
//	@Produce		json
//	@Param			id	path		string	true	"api key id"
//	@Success		200	{object}	SwaggerAPIKey
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Router			/api/auth/api-keys/{id} [get]
//	@Security		BearerAuth
func docsGetAPIKey() {}

// DeleteAPIKey godoc
//
//	@Summary		Revoke an API key
//	@Description	Revocation is TERMINAL. To deactivate a key reversibly, use the disable endpoint instead. Pass ?permanent=true to hard-delete an already-revoked key.
//	@Tags			auth
//	@Param			id	path	string	true	"api key id"
//	@Success		204
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Router			/api/auth/api-keys/{id} [delete]
//	@Security		BearerAuth
func docsDeleteAPIKey() {}

// DisableAPIKey godoc
//
//	@Summary		Disable an API key (reversible)
//	@Description	Deactivates the key without revoking it: every credential-resolution path refuses it exactly like a revoked or expired key, and a refused attempt does not update last_used_at. Idempotent — disabling an already-disabled key succeeds and preserves the original disabled_at. A revoked key cannot be disabled (409).
//	@Tags			auth
//	@Produce		json
//	@Param			id	path		string	true	"api key id"
//	@Success		200	{object}	SwaggerAPIKey
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Failure		409	{object}	SwaggerError	"key is revoked (terminal), or was modified concurrently"
//	@Failure		503	{object}	SwaggerError	"api key service unavailable"
//	@Router			/api/auth/api-keys/{id}/disable [post]
//	@Security		BearerAuth
func docsDisableAPIKey() {}

// EnableAPIKey godoc
//
//	@Summary		Re-enable a disabled API key
//	@Description	Clears disabled_at so the key resolves again. Idempotent on an already-enabled key. A REVOKED key can never be re-enabled (409) — revocation is terminal.
//	@Tags			auth
//	@Produce		json
//	@Param			id	path		string	true	"api key id"
//	@Success		200	{object}	SwaggerAPIKey
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Failure		409	{object}	SwaggerError	"key is revoked (terminal), or was modified concurrently"
//	@Failure		503	{object}	SwaggerError	"api key service unavailable"
//	@Router			/api/auth/api-keys/{id}/enable [post]
//	@Security		BearerAuth
func docsEnableAPIKey() {}

// BindAPIKey godoc
//
//	@Summary		Bind an unbound API key to an organization
//	@Description	The single seam through which a GRANDFATHERED key (one that predates the mandatory org binding) acquires a payer. Not a move operation: an already-bound key is refused with 409 binding_immutable, because moving a key between orgs is revoke-and-recreate. The caller must be an active member of the target org. Until an unbound key is bound, changing any of its other properties is refused with 409 api_key_binding_required.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string						true	"api key id"
//	@Param			request	body		SwaggerBindAPIKeyRequest	true	"target organization"
//	@Success		200		{object}	SwaggerAPIKey
//	@Failure		400		{object}	SwaggerError	"organization_id is required"
//	@Failure		401		{object}	SwaggerError
//	@Failure		403		{object}	SwaggerError	"caller is not an active member of the organization"
//	@Failure		404		{object}	SwaggerError
//	@Failure		409		{object}	SwaggerError	"binding_immutable, key is revoked, or modified concurrently"
//	@Failure		503		{object}	SwaggerError	"org_provisioning_pending, or the organization is not yet mirrored"
//	@Router			/api/auth/api-keys/{id}/bind [post]
//	@Security		BearerAuth
func docsBindAPIKey() {}

// SetAPIKeyAgent godoc
//
//	@Summary		Set or clear an API key's manual agent classification
//	@Description	Owner-only, classification-only edit. Changes agent_type/agent_label and bumps agent_revision; payer, class, team binding, disabled/revoked state and permissions are untouched, and a revoked key is refused (409). Requires the agent_revision the client read as expected_revision; a stale value is refused with 409 agent_revision_stale. Management-class keys are refused (400 agent_not_applicable); a grandfathered unbound key must be bound first (409 api_key_binding_required). The new assignment applies to requests admitted after the write — history keeps the revision it observed.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string							true	"api key id"
//	@Param			request	body		SwaggerSetAPIKeyAgentRequest	true	"classification"
//	@Success		200		{object}	SwaggerAPIKey
//	@Failure		400		{object}	SwaggerError	"invalid agent_type/agent_label, missing expected_revision, or agent_not_applicable"
//	@Failure		401		{object}	SwaggerError
//	@Failure		404		{object}	SwaggerError
//	@Failure		409		{object}	SwaggerError	"agent_revision_stale, key is revoked, api_key_binding_required, or modified concurrently"
//	@Router			/api/auth/api-keys/{id}/agent [put]
//	@Security		BearerAuth
func docsSetAPIKeyAgent() {}

// ListAgentAssignments godoc
//
//	@Summary		Key-to-agent assignments in the active organization
//	@Description	Sanitized projection for the Agents page. scope=me lists the caller's own keys grouped by agent. scope=org requires org.usage_limits.manage in the active organization and returns per-agent key counts by status (linked_keys = active; expired_keys, disabled_keys, revoked_keys), active-key owner counts, historical (retired) agent identities, and the caller's own keys; every key with its owner identity is included only for org.admin. Each group lists at most 100 active keys (keys_omitted reports the rest); expired, disabled and revoked keys are listed only with include_inactive=true, again capped at 100 (inactive_keys_omitted). Never returns a secret, hash, prefix or suffix.
//	@Tags			auth
//	@Produce		json
//	@Param			scope	query		string	false	"me (default) or org"
//	@Param			include_inactive	query		bool	false	"also list the caller-visible expired, disabled and revoked keys of each group (capped at 100)"
//	@Success		200		{object}	SwaggerAgentAssignments
//	@Failure		400		{object}	SwaggerError	"no active organization, or an unknown scope"
//	@Failure		401		{object}	SwaggerError
//	@Failure		403		{object}	SwaggerError	"organization usage access is required"
//	@Router			/api/auth/api-keys/agents [get]
//	@Security		BearerAuth
func docsListAgentAssignments() {}

// IssueServiceToken godoc
//
//	@Summary		Issue a service token
//	@Description	Mints an svc_* token for a specific downstream audience. Platform-admin only. Used by RCS providers and other server-to-server callers.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Success		201	{object}	SwaggerServiceToken
//	@Failure		403	{object}	SwaggerError
//	@Router			/api/auth/service-tokens [post]
//	@Security		BearerAuth
func docsIssueServiceToken() {}

// ValidateServiceToken godoc
//
//	@Summary		Validate a service token
//	@Description	Inbound service-token verification used by RCS-monitoring and other peer services to check svc_* credentials they receive at the network edge.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Success		200	{object}	SwaggerIdentity
//	@Failure		401	{object}	SwaggerError
//	@Router			/api/auth/service-tokens/validate [post]
func docsValidateServiceToken() {}

// ListRBACAssignments godoc
//
//	@Summary		List RBAC assignments
//	@Tags			rbac
//	@Produce		json
//	@Success		200	{array}		SwaggerRBACAssignment
//	@Failure		403	{object}	SwaggerError
//	@Router			/api/auth/rbac/assignments [get]
//	@Security		BearerAuth
func docsListRBACAssignments() {}

// AssignRBAC godoc
//
//	@Summary		Assign a role at a scope
//	@Description	Owner-floor protected — if the assignment would orphan a scope, returns 409.
//	@Tags			rbac
//	@Accept			json
//	@Produce		json
//	@Success		201	{object}	SwaggerRBACAssignment
//	@Failure		403	{object}	SwaggerError
//	@Failure		409	{object}	SwaggerError	"owner floor violation"
//	@Router			/api/auth/rbac/assignments [post]
//	@Security		BearerAuth
func docsAssignRBAC() {}

// RevokeRBAC godoc
//
//	@Summary		Revoke an RBAC assignment
//	@Description	Refuses to drop the last Owner at any scope (409).
//	@Tags			rbac
//	@Param			id	path	string	true	"assignment id"
//	@Success		204
//	@Failure		409	{object}	SwaggerError	"owner floor violation"
//	@Router			/api/auth/rbac/assignments/{id} [delete]
//	@Security		BearerAuth
func docsRevokeRBAC() {}

// Healthz godoc
//
//	@Summary		Liveness probe
//	@Tags			ops
//	@Produce		json
//	@Success		200
//	@Router			/healthz [get]
func docsHealthz() {}

// Readyz godoc
//
//	@Summary		Readiness probe
//	@Tags			ops
//	@Produce		json
//	@Success		200
//	@Failure		503	{object}	SwaggerError
//	@Router			/readyz [get]
func docsReadyz() {}

// SwaggerCLISessionCreateRequest documents the CLI login session payload.
type SwaggerCLISessionCreateRequest struct {
	CodeChallenge string `json:"code_challenge" example:"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"`
	ClientName    string `json:"client_name" example:"laptop (tokamak 2.5.0)"`
}

// SwaggerCLISessionCreateResponse documents the created CLI login session.
type SwaggerCLISessionCreateResponse struct {
	SessionID string `json:"session_id" example:"7b1c8f8e-1111-2222-3333-444455556666"`
	UserCode  string `json:"user_code" example:"ABCD-2345"`
	ExpiresIn int    `json:"expires_in" example:"600"`
	Interval  int    `json:"interval" example:"5"`
}

// SwaggerCLISessionApproveRequest documents the approve payload.
type SwaggerCLISessionApproveRequest struct {
	UserCode string `json:"user_code" example:"ABCD-2345"`
	Approve  bool   `json:"approve" example:"true"`
}

// SwaggerCLISessionClaimRequest documents the CLI poll payload.
type SwaggerCLISessionClaimRequest struct {
	SessionID    string `json:"session_id" example:"7b1c8f8e-1111-2222-3333-444455556666"`
	CodeVerifier string `json:"code_verifier" example:"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"`
}

// SwaggerCLISessionClaimResponse documents one poll outcome. api_key and
// user are present only when status is "approved" — the single time the
// minted key is revealed.
type SwaggerCLISessionClaimResponse struct {
	Status   string `json:"status" example:"pending"`
	Interval int    `json:"interval,omitempty" example:"5"`
}

// CreateCLILoginSession godoc
//
//	@Summary		Open a CLI browser-approval login session
//	@Description	`tokamak auth` opens a pending session carrying a PKCE S256 challenge and shows the returned user_code. Public and rate-limited per IP: the CLI holds no credential yet.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerCLISessionCreateRequest	true	"session payload"
//	@Success		201		{object}	SwaggerCLISessionCreateResponse
//	@Failure		400		{object}	SwaggerError
//	@Failure		429		{object}	SwaggerError
//	@Router			/api/auth/cli/sessions [post]
func docsCreateCLILoginSession() {}

// LookupCLILoginSession godoc
//
//	@Summary		Resolve a CLI login code for the approve page
//	@Description	Returns the pending session behind a user_code so the browser can show what is being approved. Settled or expired codes read as 404.
//	@Tags			auth
//	@Produce		json
//	@Param			user_code	query	string	true	"human approval code (ABCD-2345)"
//	@Success		200
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Router			/api/auth/cli/sessions/lookup [get]
//	@Security		BearerAuth
func docsLookupCLILoginSession() {}

// ApproveCLILoginSession godoc
//
//	@Summary		Approve or deny a CLI login request
//	@Description	Settles a pending session on behalf of the authenticated browser user. Approval lets the CLI's next poll mint a floating sk_live_* API key for that user.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body	SwaggerCLISessionApproveRequest	true	"decision payload"
//	@Success		200
//	@Failure		401	{object}	SwaggerError
//	@Failure		404	{object}	SwaggerError
//	@Failure		409	{object}	SwaggerError
//	@Router			/api/auth/cli/sessions/approve [post]
//	@Security		BearerAuth
func docsApproveCLILoginSession() {}

// ClaimCLILoginSession godoc
//
//	@Summary		Poll a CLI login session for its outcome
//	@Description	The CLI reveals its PKCE verifier; on an approved session the service atomically burns the session and returns the minted API key exactly once. Unknown, expired, and already-claimed sessions all read as status "expired".
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		SwaggerCLISessionClaimRequest	true	"claim payload"
//	@Success		200		{object}	SwaggerCLISessionClaimResponse
//	@Failure		400		{object}	SwaggerError
//	@Failure		401		{object}	SwaggerError
//	@Router			/api/auth/cli/sessions/token [post]
func docsClaimCLILoginSession() {}
