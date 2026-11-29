package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/billingcontract"
)

type createAPIKeyRequest struct {
	DefaultTeamID    int64          `json:"default_team_id,omitempty"`
	Name             string         `json:"name"`
	ExpiresIn        *time.Duration `json:"expires_in,omitempty"`
	ExpiresInSeconds int64          `json:"expires_in_seconds,omitempty"`
	IsSystem         bool           `json:"is_system,omitempty"`
	Source           string         `json:"source,omitempty"`
	// OrganizationID names the org to bind the key to. Membership is
	// verified in the service (application.CreateAPIKeyInput.OrganizationID).
	//
	// When omitted/0 the binding is resolved server-side: the caller's active
	// org, else their sole org, else — for a caller with no orgs at all — a
	// personal-org provisioning intent. It is no longer "leave the org NULL
	// and float": under contract PB-1 every new inference-capable principal
	// binds to exactly one payer, and PB-2 makes that binding immutable, so a
	// key that followed its owner's live active org would be a mutable payer.
	//
	// A caller who belongs to several orgs and has no active one gets a 400
	// rather than a guess (PB-4).
	OrganizationID int64 `json:"organization_id,omitempty"`
	// Kind is the key CLASS: "inference" (default) or "management".
	// Management keys are refused on inference routes by the gateway.
	Kind string `json:"kind,omitempty"`
	// AgentType / AgentLabel are the optional manual agent classification
	// (claude_code | codex | opencode | custom + label). Omitted means
	// unassigned, which is exactly what every older client gets.
	AgentType  string `json:"agent_type,omitempty"`
	AgentLabel string `json:"agent_label,omitempty"`
}

type systemAPIKeyRequest struct {
	ExpiresIn        *time.Duration `json:"expires_in,omitempty"`
	ExpiresInSeconds int64          `json:"expires_in_seconds,omitempty"`
}

type internalSystemAPIKeyRequest struct {
	Name             string         `json:"name"`
	ExpiresIn        *time.Duration `json:"expires_in,omitempty"`
	ExpiresInSeconds int64          `json:"expires_in_seconds,omitempty"`
}

type apiKeyResponse struct {
	InstallationID string `json:"installation_id,omitempty"`
	ClientName     string `json:"client_name,omitempty"`
	DefaultTeamID  int64  `json:"default_team_id,omitempty"`
	// AttributedTeamID is the team this key's requests attribute to right now:
	// default_team_id when set, else the team derived from the owner's live
	// membership (legacy keys minted before the team question), else absent.
	// Equal to default_team_id ⇒ fixed at creation; present while
	// default_team_id is absent ⇒ derived and follows membership changes.
	AttributedTeamID int64  `json:"attributed_team_id,omitempty"`
	ID               string `json:"id"`
	Name             string `json:"name"`
	Prefix           string `json:"prefix"`
	Suffix           string `json:"suffix"`
	Source           string `json:"source"`
	// Kind is the key class ("inference" | "management").
	Kind     string `json:"kind"`
	IsSystem bool   `json:"is_system"`
	// OrganizationID is the numeric org the key is bound to (0 = unbound).
	// It is the RBAC/analytics scope, NOT the payer — see BillingSubjectID.
	OrganizationID int64      `json:"organization_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	// DisabledAt is the reversible-disable instant (null = enabled).
	// Distinct from RevokedAt, which is terminal.
	DisabledAt *time.Time `json:"disabled_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Status     string     `json:"status"`
	Key        string     `json:"key,omitempty"`

	// BillingSubjectID is the canonical billing subject (`org_…`) this key
	// spends against. Immutable once set (contract PB-2). Empty ⇒ unbound.
	BillingSubjectID string `json:"billing_subject_id,omitempty"`

	// BindingState is one of "bound", "pending_org" or "legacy_unbound"
	// (contract PB-12). The last two both have no payer but mean opposite
	// things — "not yet" vs "never, by grandfather" — so they are reported
	// distinctly rather than collapsed into the Unbound flag.
	BindingState string `json:"binding_state"`

	// Unbound is true for a key with no payer. Such a key is free-models-only
	// and excluded from billing enrollment (PB-3), and its other properties
	// cannot be changed until it is bound (POST .../bind).
	//
	// Reported as an explicit boolean, not left for clients to infer from an
	// absent billing_subject_id, because "field missing" is exactly what an
	// older client sees when talking to an older auth — and it would then read
	// every key as unbound.
	Unbound bool `json:"unbound"`

	// BindingRequiredAfter is the configured API_KEY_BINDING_DEADLINE,
	// surfaced only on unbound keys and only when a deadline is configured.
	// Absent means no deadline has been announced.
	BindingRequiredAfter *time.Time `json:"binding_required_after,omitempty"`

	// ProvisioningState is the personal-org provisioning state this key is
	// waiting on (REQUESTED / PROVISIONED_CORE / PROVISIONED_BOTH / ACTIVE /
	// BLOCKED / FAILED / ABANDONED), empty when the key is not waiting on one.
	// A key whose state is not ACTIVE cannot serve inference at all — not even
	// free models (PP-2).
	ProvisioningState string `json:"provisioning_state,omitempty"`

	// ProvisioningIntentID is the intent's id, for support lookups and for
	// core's transition calls.
	ProvisioningIntentID string `json:"provisioning_intent_id,omitempty"`

	// Agent classification. AgentType is empty when
	// unassigned; AgentLabel only accompanies a custom type; AgentID is the
	// stable grouping identity analytics filters on. AgentRevision is
	// reported unconditionally (0 = never classified) because the edit
	// endpoint requires it back as expected_revision — an absent field must
	// never read as "unknown revision".
	AgentType       string     `json:"agent_type,omitempty"`
	AgentLabel      string     `json:"agent_label,omitempty"`
	AgentID         string     `json:"agent_id,omitempty"`
	AgentRevision   int64      `json:"agent_revision"`
	AgentAssignedAt *time.Time `json:"agent_assigned_at,omitempty"`
}

const (
	internalSystemAPIKeyAudience = "tokamak-auth" //nolint:gosec // G101: an API scope name, not a credential
	internalSystemAPIKeyScope    = "api_keys:system:issue"
)

func handleAPIKeyRoutes(c *gin.Context, authz *authorizer, svc *application.APIKeyService, serviceTokens *application.ServiceTokenService) bool {
	if svc == nil {
		return false
	}
	path := c.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/users/") || strings.HasPrefix(path, "/auth/internal/users/"):
		if c.Request.Method == http.MethodPost {
			if userID, ok := internalSystemAPIKeyUserIDFromPath(path); ok {
				handleInternalSystemAPIKey(c, authz, svc, serviceTokens, userID)
				return true
			}
		}
	case path == "/api/auth/api-keys" || path == "/auth/api-keys":
		switch c.Request.Method {
		case http.MethodPost:
			handleCreateAPIKey(c, authz, svc)
			return true
		case http.MethodGet:
			handleListAPIKeys(c, authz, svc)
			return true
		}
	case path == "/api/auth/api-keys/agents" || path == "/auth/api-keys/agents":
		// The agent-assignment projection is a COLLECTION route that would
		// otherwise read as key id "agents"; matched before the id shapes.
		if c.Request.Method == http.MethodGet {
			handleListAgentAssignments(c, authz)
			return true
		}
	case strings.HasPrefix(path, "/api/auth/api-keys/") || strings.HasPrefix(path, "/auth/api-keys/"):
		keyID, action, shaped := splitAPIKeyAction(apiKeyIDFromPath(path))
		switch {
		case !shaped:
			// Unrecognized shape — decline so the dispatcher falls through
			// to its 404 rather than reporting a bad id on a route that
			// does not exist.
		case c.Request.Method == http.MethodPut && action == apiKeyActionAgent:
			handleSetAPIKeyAgent(c, authz, svc, keyID)
			return true
		case c.Request.Method == http.MethodDelete && action == "":
			handleDeleteAPIKey(c, authz, svc, keyID)
			return true
		case c.Request.Method == http.MethodGet && action == "":
			handleGetAPIKey(c, authz, svc, keyID)
			return true
		case c.Request.Method == http.MethodPost && action == apiKeyActionDisable:
			handleSetAPIKeyDisabled(c, authz, svc, keyID, true)
			return true
		case c.Request.Method == http.MethodPost && action == apiKeyActionEnable:
			handleSetAPIKeyDisabled(c, authz, svc, keyID, false)
			return true
		case c.Request.Method == http.MethodPost && action == apiKeyActionBind:
			handleBindAPIKey(c, authz, svc, keyID)
			return true
		}
	case path == "/api/auth/system-key" || path == "/auth/system-key":
		if c.Request.Method == http.MethodPost {
			handleSystemAPIKey(c, authz, svc)
			return true
		}
	}
	return false
}

func handleInternalSystemAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService, serviceTokens *application.ServiceTokenService, userID int64) {
	if _, ok := requireServiceToken(c, serviceTokens, internalSystemAPIKeyAudience, internalSystemAPIKeyScope); !ok {
		return
	}
	if userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user id is required"})
		return
	}
	if authz == nil || authz.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return
	}
	var req internalSystemAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	user, ok, err := authz.store.FindUserByID(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve user"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	// The active org is NOT zeroed any more: an inference-capable system key
	// binds like any other (PB-1), and the owner's active org is the same
	// binding the service would resolve for them anyway. A user with no orgs
	// gets a provisioning intent, which is the designed answer rather than a
	// key with a mutable payer.
	created, err := svc.Create(c.Request.Context(), application.CreateAPIKeyInput{
		User:     user,
		Name:     req.Name,
		TTL:      requestedTTL(req.ExpiresIn, req.ExpiresInSeconds),
		Source:   apikey.SourceSystem,
		IsSystem: true,
		Kind:     apikey.KindInference,
	})
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.JSON(http.StatusCreated, apiKeyResponseFromKey(created.Key, created.Secret, svc.BindingDeadline()))
}

func handleCreateAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService) {
	user, caller, ok := currentUserIdentity(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	var req createAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.OrganizationID < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization_id must be positive"})
		return
	}
	kind, err := apikey.NormalizeKind(req.Kind)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// A management key may not be minted BY an inference key. The gateway
	// refuses an inference key on management routes and tells the caller to
	// "use a management-class key or a session" — but this account route is
	// not class-gated by the gateway, so without this check an inference key
	// could mint a management key here and walk straight through that wall.
	// A human session may mint either class; a management key may mint one
	// (rotation). Only an inference-class (or unclassed, fail-closed) API-key
	// principal is refused.
	if kind == apikey.KindManagement && mintedByAPIKey(caller) && caller.KeyClass != string(apikey.KindManagement) {
		c.JSON(http.StatusForbidden, gin.H{
			"error": "an inference API key cannot mint a management key; use a signed-in session or a management key",
			"code":  "inference_key_cannot_mint_management",
		})
		return
	}
	// The org binding — including the membership check that authorizes an
	// explicitly-requested org — is resolved by the service (PB-1/PB-4). It
	// used to be done here, and the caller's active org had to be zeroed to
	// stop it leaking into the mint; both moved so that every mint path
	// (manual, system, CLI login) obeys one rule instead of three.
	created, err := svc.Create(c.Request.Context(), application.CreateAPIKeyInput{
		User:           user,
		Name:           req.Name,
		TTL:            requestedTTL(req.ExpiresIn, req.ExpiresInSeconds),
		Source:         apikey.SourceManual,
		IsSystem:       false,
		Kind:           kind,
		OrganizationID: req.OrganizationID,
		DefaultTeamID:  req.DefaultTeamID,
		AgentType:      req.AgentType,
		AgentLabel:     req.AgentLabel,
	})
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	// 201 even when the key is parked on a provisioning intent: the key row
	// exists and the secret is real. The response's provisioning_state and
	// binding_state say it cannot serve inference yet, which is the honest
	// answer — a 202 would imply the resource is not there.
	c.JSON(http.StatusCreated, apiKeyResponseFromKey(created.Key, created.Secret, svc.BindingDeadline()))
}

func handleSystemAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	var req systemAPIKeyRequest
	_ = c.ShouldBindJSON(&req)
	// The caller's active org is no longer zeroed — see
	// handleInternalSystemAPIKey and APIKeyService.GetOrCreateSystem.
	created, err := svc.GetOrCreateSystem(c.Request.Context(), user, requestedTTL(req.ExpiresIn, req.ExpiresInSeconds))
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	status := http.StatusOK
	if created.Secret != "" {
		status = http.StatusCreated
	}
	c.JSON(status, apiKeyResponseFromKey(created.Key, created.Secret, svc.BindingDeadline()))
}

// maxKeyIDsPerList bounds ?ids= so the endpoint cannot be turned back into a
// full-inventory read one request at a time.
const maxKeyIDsPerList = 200

var keyIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// parseKeyIDsQuery reads ?ids=a,b,c — comma-separated, trimmed, deduplicated.
// It answers 400 itself and returns ok=false for a malformed or oversized list;
// an absent parameter is ok with no ids.
func parseKeyIDsQuery(c *gin.Context) ([]string, bool) {
	raw := strings.TrimSpace(c.Query("ids"))
	if raw == "" {
		return nil, true
	}
	seen := make(map[string]struct{}, 8)
	ids := make([]string, 0, 8)
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if !keyIDShape.MatchString(id) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ids must be api key ids", "code": "invalid_key_ids"})
			return nil, false
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		if len(ids) > maxKeyIDsPerList {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("at most %d ids per request", maxKeyIDsPerList), "code": "too_many_key_ids"})
			return nil, false
		}
	}
	return ids, true
}

// handleListAPIKeys implements GET /auth/api-keys. Without ?ids= it lists the
// caller's inventory (system keys only with include_system=true); with ?ids= it
// returns just the named keys, system keys included — the shape the analytics
// API-key dimension uses to label the few keys a breakdown shows.
func handleListAPIKeys(c *gin.Context, authz *authorizer, svc *application.APIKeyService) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	listAPIKeysFor(c, svc, user.ID)
}

// listAPIKeysFor is the authenticated body of GET /auth/api-keys: ?ids= wins
// over include_system (the named keys come back whatever their class), an
// id the caller does not own is simply absent, and a malformed list is 400.
// Split from the handler so it can be exercised without an identity store.
func listAPIKeysFor(c *gin.Context, svc *application.APIKeyService, userID int64) {
	ids, ok := parseKeyIDsQuery(c)
	if !ok {
		return
	}
	var (
		items []apikey.Key
		err   error
	)
	if len(ids) > 0 {
		items, err = svc.ListByIDs(c.Request.Context(), userID, ids)
	} else {
		items, err = svc.List(c.Request.Context(), userID, c.Query("include_system") == "true")
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list api keys"})
		return
	}
	deadline := svc.BindingDeadline()
	resp := make([]apiKeyResponse, 0, len(items))
	for _, item := range items {
		resp = append(resp, apiKeyResponseFromKey(item, "", deadline))
	}
	c.JSON(http.StatusOK, gin.H{"items": resp})
}

func handleDeleteAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService, keyID string) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if !validAPIKeyID(c, keyID) {
		return
	}
	var err error
	if c.Query("permanent") == "true" {
		err = svc.Delete(c.Request.Context(), user, keyID)
	} else {
		err = svc.Revoke(c.Request.Context(), user, keyID)
	}
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// handleGetAPIKey returns one of the caller's own keys, so a client can read
// back the class + disabled state after an enable/disable call.
func handleGetAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService, keyID string) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if !validAPIKeyID(c, keyID) {
		return
	}
	key, err := svc.Get(c.Request.Context(), user, keyID)
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.JSON(http.StatusOK, apiKeyResponseFromKey(key, "", svc.BindingDeadline()))
}

// handleSetAPIKeyDisabled implements POST /api/auth/api-keys/{id}/disable and
// .../enable — the reversible half of the key lifecycle. Disabling is
// idempotent; a revoked key can never be re-enabled (409).
func handleSetAPIKeyDisabled(c *gin.Context, authz *authorizer, svc *application.APIKeyService, keyID string, disabled bool) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if !validAPIKeyID(c, keyID) {
		return
	}
	key, err := svc.SetDisabled(c.Request.Context(), user, keyID, disabled)
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.JSON(http.StatusOK, apiKeyResponseFromKey(key, "", svc.BindingDeadline()))
}

// handleBindAPIKey implements POST /api/auth/api-keys/{id}/bind — the single
// seam through which a grandfathered UNBOUND key acquires a payer (contract
// PB-1a's migration window). It is not a "move": an already-bound key is
// refused 409, because PB-2 makes the binding immutable.
func handleBindAPIKey(c *gin.Context, authz *authorizer, svc *application.APIKeyService, keyID string) {
	user, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user context missing"})
		return
	}
	if !validAPIKeyID(c, keyID) {
		return
	}
	var req bindAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.OrganizationID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization_id is required"})
		return
	}
	key, err := svc.Bind(c.Request.Context(), user, keyID, req.OrganizationID)
	if err != nil {
		writeAPIKeyError(c, err)
		return
	}
	c.JSON(http.StatusOK, apiKeyResponseFromKey(key, "", svc.BindingDeadline()))
}

type bindAPIKeyRequest struct {
	// OrganizationID is the org to bind to. Required, and validated against
	// the caller's active membership in the service — a caller may only bind
	// their own key to an org they actually belong to.
	OrganizationID int64 `json:"organization_id"`
}

// validAPIKeyID rejects the empty/"null" id the frontend has historically
// been capable of sending, writing the 400 itself.
func validAPIKeyID(c *gin.Context, keyID string) bool {
	if keyID == "" || keyID == "null" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "api key id required"})
		return false
	}
	return true
}

// writeAPIKeyError maps the api-key domain errors onto status codes once, so
// every api-key endpoint answers the same way for the same condition.
//
// The client only ever sees the CANONICAL sentinel's own message — never
// err.Error(). Matching on errors.Is means the value can be a wrapper
// (fmt.Errorf("...: %w", ErrNotFound)), and forwarding the wrapper's text
// would leak whatever context the repository added: driver, DSN, schema,
// constraint or connection details. Unrecognized errors get a fixed generic
// body and are logged server-side.
func writeAPIKeyError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, apikey.ErrInvalidRequest):
		c.JSON(http.StatusBadRequest, gin.H{"error": apikey.ErrInvalidRequest.Error()})
	case errors.Is(err, apikey.ErrDefaultTeamUnavailable):
		c.JSON(http.StatusForbidden, gin.H{"error": apikey.ErrDefaultTeamUnavailable.Error(), "code": "default_team_unavailable"})
	case errors.Is(err, apikey.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": apikey.ErrNotFound.Error()})
	case errors.Is(err, apikey.ErrNotRevoked):
		c.JSON(http.StatusBadRequest, gin.H{"error": apikey.ErrNotRevoked.Error()})
	case errors.Is(err, apikey.ErrInvalidKind):
		c.JSON(http.StatusBadRequest, gin.H{"error": apikey.ErrInvalidKind.Error()})
	case errors.Is(err, apikey.ErrDisabledByOrganization):
		c.JSON(http.StatusConflict, gin.H{"code": "api_key_disabled_by_organization", "error": err.Error()})
	case errors.Is(err, apikey.ErrRevoked):
		// Terminal-state conflict: revocation forbids the requested transition.
		c.JSON(http.StatusConflict, gin.H{"error": apikey.ErrRevoked.Error()})
	case errors.Is(err, apikey.ErrKeyLimit):
		c.JSON(http.StatusConflict, gin.H{"code": "api_key_limit", "error": err.Error()})
	case errors.Is(err, apikey.ErrInstallationExists):
		c.JSON(http.StatusConflict, gin.H{"code": "cli_installation_exists", "error": err.Error()})
	case errors.Is(err, apikey.ErrIssuanceRate):
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gin.H{"code": "key_creation_rate_limit", "error": err.Error()})
	case errors.Is(err, apikey.ErrConflict):
		// A lost race the caller can simply retry. Also 409.
		c.JSON(http.StatusConflict, gin.H{"error": apikey.ErrConflict.Error()})

	// ── agent classification ────────────────────────────────────
	case errors.Is(err, apikey.ErrAgentRevisionStale):
		// The client's expected_revision is behind. 409 with a stable code so
		// the UI reloads the key and asks again instead of retrying blindly.
		c.JSON(http.StatusConflict, gin.H{
			"error": apikey.ErrAgentRevisionStale.Error(),
			"code":  "agent_revision_stale",
		})
	case errors.Is(err, apikey.ErrAgentNotApplicable):
		c.JSON(http.StatusBadRequest, gin.H{
			"error": apikey.ErrAgentNotApplicable.Error(),
			"code":  "agent_not_applicable",
		})
	case errors.Is(err, application.ErrAgentUnsupported):
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": application.ErrAgentUnsupported.Error(),
			"code":  "agent_classification_unavailable",
		})

	// ── org binding (A2b) ────────────────────────────────────────────────
	case errors.Is(err, apikey.ErrOrganizationRequired):
		// The caller must name a payer; the service refuses to guess (PB-4).
		// A stable code so a UI can react by prompting for an org rather than
		// showing a generic validation error.
		c.JSON(http.StatusBadRequest, gin.H{
			"error": apikey.ErrOrganizationRequired.Error(),
			"code":  "organization_required",
		})
	case errors.Is(err, apikey.ErrNotOrgMember):
		c.JSON(http.StatusForbidden, gin.H{
			"error": apikey.ErrNotOrgMember.Error(),
			"code":  "not_org_member",
		})
	case errors.Is(err, apikey.ErrBindingImmutable):
		// PB-2. 409 rather than 400: the request is well-formed, it is the
		// resource's state that forbids it.
		c.JSON(http.StatusConflict, gin.H{
			"error": apikey.ErrBindingImmutable.Error(),
			"code":  "binding_immutable",
		})
	case errors.Is(err, apikey.ErrBindingRequired):
		c.JSON(http.StatusConflict, gin.H{
			"error": apikey.ErrBindingRequired.Error(),
			"code":  "api_key_binding_required",
		})
	case errors.Is(err, apikey.ErrOrgProvisioningPending):
		// PP-2: 503 + Retry-After, deliberately not 402 and not 403. This is a
		// platform-side provisioning delay that will most likely succeed, and
		// per plan §4.3 the "buy more credits" answer is reserved for
		// confirmed insufficiency.
		c.Header("Retry-After", provisioningRetryAfterSeconds)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": apikey.ErrOrgProvisioningPending.Error(),
			"code":  billingcontract.CodeOrgProvisioningPending,
		})
	case errors.Is(err, apikey.ErrOrgProvisioningFailed):
		c.JSON(http.StatusForbidden, gin.H{
			"error": apikey.ErrOrgProvisioningFailed.Error(),
			"code":  billingcontract.CodeOrgProvisioningFailed,
		})
	case errors.Is(err, authpostgres.ErrOrgSubjectUnresolved):
		// The org exists numerically but its mirrored public_id has not
		// arrived from core yet. Retryable, and NOT a client error: minting
		// against it would produce a key that is bound for RBAC and unbound
		// for billing.
		c.Header("Retry-After", provisioningRetryAfterSeconds)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "organization is not yet available for billing; retry shortly",
			"code":  "org_subject_unresolved",
		})
	case errors.Is(err, authpostgres.ErrOrgSubjectMalformed):
		// Cannot become valid by retrying, so 422 rather than the 503 an
		// unresolved (but well-formed) subject gets.
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error": authpostgres.ErrOrgSubjectMalformed.Error(),
			"code":  "org_subject_malformed",
		})
	case errors.Is(err, orgprovisioning.ErrReadBackIncomplete):
		// The caller's personal org exists but is no longer usable as a payer —
		// archived, membership removed, or owner grant revoked since it was
		// provisioned. Nothing was minted. Retryable, because the common cause
		// is outbox lag rather than a permanent revocation.
		c.Header("Retry-After", provisioningRetryAfterSeconds)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": err.Error(),
			"code":  "org_owner_view_unavailable",
		})
	case errors.Is(err, application.ErrOrgProvisioningNotWired):
		// The deploy gate: personal-org provisioning is off, so a zero-org
		// caller cannot be given an org. 503 with Retry-After omitted — an
		// operator has to enable it, no amount of client retrying will.
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": application.ErrOrgProvisioningNotWired.Error(),
			"code":  "org_provisioning_not_wired",
		})
	case errors.Is(err, application.ErrOrgBindingUnsupported):
		log.Warn().Err(err).Str("path", c.Request.URL.Path).Msg("api key mint refused: org binding unavailable")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": application.ErrOrgBindingUnsupported.Error()})
	case errors.Is(err, application.ErrOnboardingIneligible):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "onboarding_ineligible"})

	case errors.Is(err, application.ErrAuthDisabled):
		// The key store is not wired on this instance. That is an
		// availability condition, not a client mistake, and it is retryable.
		log.Warn().Err(err).Str("path", c.Request.URL.Path).Msg("api key endpoint unavailable: auth store not configured")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "api key service unavailable"})
	case errors.Is(err, apikey.ErrInvalidRequest):
		// Plain field validation from the service (missing user, missing
		// name). Explicitly mapped because handleCreateAPIKey now routes
		// through here instead of answering 400 unconditionally, and without
		// this branch a missing `name` would come back as a 500.
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		log.Error().Err(err).Str("path", c.Request.URL.Path).Msg("api key request failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to process api key request"})
	}
}

// provisioningRetryAfterSeconds is the Retry-After the pending-provisioning
// refusals advertise. It is short relative to the 15-minute provisioning
// deadline on purpose: the handshake usually completes in seconds (one core
// insert plus one outbox hop), so a client that backs off for minutes would
// wait far longer than the work takes.
const provisioningRetryAfterSeconds = "5"

func currentUser(c *gin.Context, authz *authorizer) (identity.User, bool) {
	user, _, ok := currentUserIdentity(c, authz)
	return user, ok
}

// currentUserIdentity is currentUser plus the resolved identity, so a handler
// can see HOW the caller authenticated (AuthMethod, KeyClass) — not just who
// they are. A privileged mint uses this to require a human session rather than
// accept an API key acting as its owner.
func currentUserIdentity(c *gin.Context, authz *authorizer) (identity.User, identityResponse, bool) {
	if authz == nil {
		return identity.User{}, identityResponse{}, false
	}
	resp, ok, err := authz.storeIdentity(c.Request.Context(), c.Request.Header)
	if err != nil || !ok {
		return identity.User{}, identityResponse{}, false
	}
	// An agent's backing principal is never a user of these routes, even if
	// the dispatcher's guard were bypassed.
	if resp.ServiceAccountID != "" {
		return identity.User{}, identityResponse{}, false
	}
	id, err := strconv.ParseInt(resp.ID, 10, 64)
	if err != nil || id == 0 {
		return identity.User{}, identityResponse{}, false
	}
	return identity.User{
		ID:                   id,
		Subject:              resp.Subject,
		ActiveOrganizationID: resp.organizationID(),
	}, resp, true
}

// mintedByAPIKey reports whether the caller authenticated with an API key
// rather than a human session. An API key's AuthMethod is "api_key"; a human
// session is "jwt" or "oidc" (the same split the GitHub-evidence and bootstrap
// handlers key off). Empty is treated as not-a-human-session, fail-closed.
func mintedByAPIKey(resp identityResponse) bool {
	return resp.AuthMethod != "jwt" && resp.AuthMethod != "oidc"
}

func apiKeyIDFromPath(path string) string {
	for _, prefix := range []string{"/api/auth/api-keys/", "/auth/api-keys/"} {
		if strings.HasPrefix(path, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(path, prefix))
		}
	}
	return ""
}

const (
	apiKeyActionEnable  = "enable"
	apiKeyActionDisable = "disable"
	apiKeyActionBind    = "bind"
	// apiKeyActionAgent is the classification-only edit (PUT). It is not a
	// general key mutation route: the service touches nothing but agent_*.
	apiKeyActionAgent = "agent"
)

// splitAPIKeyAction splits the path remainder after /api-keys/ into the key
// id and an optional trailing sub-action ("enable" | "disable").
//
// The bool is the SHAPE verdict, kept separate from the id so the dispatcher
// can tell "this is one of my routes" from "this id is unusable". Without it,
// an unknown deeper path (`/api-keys/<id>/anything`) collapsed into an empty
// id and was answered 400 by the id validator, when the documented behaviour
// — and the pre-existing behaviour for such paths — is to decline and let the
// dispatcher fall through to its 404.
//
// Recognized shapes:
//
//	""                 -> ("",  "",      true)  // /api-keys/ : 400 "id required", as before
//	"<id>"             -> (id,  "",      true)
//	"<id>/enable"      -> (id,  enable,  true)
//	"<id>/disable"     -> (id,  disable, true)
//	"<id>/bind"        -> (id,  bind,    true)
//	anything else      -> ("",  "",      false) // decline; not our route
func splitAPIKeyAction(remainder string) (keyID, action string, ok bool) {
	remainder = strings.Trim(strings.TrimSpace(remainder), "/")
	if remainder == "" {
		// Preserved deliberately: a bare /api-keys/ keeps answering 400
		// "api key id required" rather than becoming a 404.
		return "", "", true
	}
	parts := strings.Split(remainder, "/")
	switch len(parts) {
	case 1:
		return parts[0], "", true
	case 2:
		switch parts[1] {
		case apiKeyActionEnable, apiKeyActionDisable, apiKeyActionBind, apiKeyActionAgent:
			return parts[0], parts[1], true
		}
	}
	return "", "", false
}

func internalSystemAPIKeyUserIDFromPath(path string) (int64, bool) {
	for _, prefix := range []string{"/api/auth/internal/users/", "/auth/internal/users/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.Trim(strings.TrimPrefix(path, prefix), "/")
		parts := strings.Split(remainder, "/")
		if len(parts) != 2 || parts[1] != "system-key" {
			return 0, false
		}
		userID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || userID <= 0 {
			return 0, false
		}
		return userID, true
	}
	return 0, false
}

func requestedTTL(value *time.Duration, seconds int64) time.Duration {
	if value != nil {
		return *value
	}
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 0
}

// apiKeyResponseFromKey projects a key onto the wire shape. deadline is the
// configured API_KEY_BINDING_DEADLINE (nil when unset) and is surfaced only
// for unbound keys — advertising a binding deadline on a key that is already
// bound would read as "this will stop working", which is the opposite of true.
func apiKeyResponseFromKey(key apikey.Key, secret string, deadline *time.Time) apiKeyResponse {
	kind := key.Kind
	if kind == "" {
		// Defensive: a store that predates the schema (or a fake in a
		// test) can hand back an empty class. Report the default rather than
		// an empty string so a client never has to guess.
		kind = apikey.KindInference
	}
	unbound := key.Unbound()
	out := apiKeyResponse{
		ID:                   key.ID,
		Name:                 key.Name,
		Prefix:               key.Prefix,
		Suffix:               key.Suffix,
		Source:               key.Source,
		InstallationID:       key.InstallationID,
		ClientName:           key.ClientName,
		Kind:                 string(kind),
		IsSystem:             key.IsSystem,
		CreatedAt:            key.CreatedAt,
		ExpiresAt:            key.ExpiresAt,
		RevokedAt:            key.RevokedAt,
		DisabledAt:           key.DisabledAt,
		LastUsedAt:           key.LastUsedAt,
		Status:               apikey.Status(key, time.Now()),
		Key:                  secret,
		OrganizationID:       key.OrganizationID,
		DefaultTeamID:        key.DefaultTeamID,
		AttributedTeamID:     key.AttributedTeamID,
		BillingSubjectID:     key.BillingSubjectID,
		BindingState:         string(key.BindingState()),
		Unbound:              unbound,
		ProvisioningState:    key.ProvisioningState,
		ProvisioningIntentID: key.ProvisioningIntentID,
		AgentType:            key.AgentType,
		AgentLabel:           key.AgentLabel,
		AgentID:              key.AgentID,
		AgentRevision:        key.AgentRevision,
		AgentAssignedAt:      key.AgentAssignedAt,
	}
	if unbound && deadline != nil {
		stamp := *deadline
		out.BindingRequiredAfter = &stamp
	}
	return out
}
