package middlewares

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/apikey"
	authvalidator "tokamak/core/internal/infra/auth"
	"tokamak/core/internal/responses"
)

const principalContextKey = "principal"

// AuthMiddleware validates JWT bearer tokens and API keys (X-API-Key or Bearer sk_*).
func AuthMiddleware(validator *authvalidator.CompositeValidator, apiKeyService *apikey.Service, logger zerolog.Logger, fallbackIssuer string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if ar, ok := contract.AuthorizedRequestFromContext(c); ok && isDelegatedBearer(c.GetHeader("Authorization")) {
			setPrincipal(c, principalFromAuthorizedRequest(ar, fallbackIssuer))
			c.Next()
			return
		}

		// Check X-API-Key header (used by internal services)
		xAPIKeyResult := principalFromXAPIKey(c, apiKeyService, fallbackIssuer, logger)

		// Check if Bearer token contains an API key (sk_*)
		bearerResult := principalFromBearerAPIKey(c, apiKeyService, fallbackIssuer, logger)

		// Check JWT bearer token
		jwtPrincipal, hasJWT, jwtErr := principalFromJWT(c, validator)

		if jwtErr != nil && !errors.Is(jwtErr, http.ErrNoCookie) {
			logger.Error().Err(jwtErr).Msg("jwt validation failed")
			responses.HandleErrorWithStatus(c, http.StatusUnauthorized, jwtErr, "unauthorized")
			return
		}

		switch {
		case xAPIKeyResult.ok:
			setPrincipal(c, xAPIKeyResult.principal)
		case bearerResult.ok:
			setPrincipal(c, bearerResult.principal)
		case hasJWT:
			setPrincipal(c, jwtPrincipal)
		case xAPIKeyResult.attempted:
			// X-API-Key was provided but validation failed — return the specific error
			logger.Warn().
				Err(xAPIKeyResult.err).
				Str("path", c.FullPath()).
				Str("method", c.Request.Method).
				Msg("[auth] X-API-Key rejected")
			responses.HandleErrorWithStatus(c, http.StatusUnauthorized, xAPIKeyResult.err, "invalid_api_key")
			return
		case bearerResult.attempted:
			// API key was provided but validation failed — return the specific error
			// so the client knows exactly why (expired, revoked, not found, etc.)
			logger.Warn().
				Err(bearerResult.err).
				Str("path", c.FullPath()).
				Str("method", c.Request.Method).
				Msg("[auth] API key rejected")
			responses.HandleErrorWithStatus(c, http.StatusUnauthorized, bearerResult.err, "invalid_api_key")
			return
		default:
			logger.Warn().
				Str("path", c.FullPath()).
				Str("method", c.Request.Method).
				Msg("unauthenticated request")
			responses.HandleErrorWithStatus(c, http.StatusUnauthorized, errors.New("authentication required"), "unauthorized")
			return
		}

		c.Next()
	}
}

func isDelegatedBearer(authHeader string) bool {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	token := strings.TrimSpace(parts[1])
	return strings.Count(token, ".") == 2
}

func principalFromAuthorizedRequest(ar contract.AuthorizedRequest, fallbackIssuer string) domain.Principal {
	id := ar.Principal.Subject
	if ar.Principal.ID > 0 {
		id = strconv.FormatInt(ar.Principal.ID, 10)
	}
	method := domain.AuthMethodJWT
	if ar.Principal.Type == contract.PrincipalAPIKey {
		method = domain.AuthMethodAPIKey
	}
	attrs := map[string]any{}
	if ar.Principal.OrgID != 0 {
		attrs["organization_id"] = ar.Principal.OrgID
		attrs["tokamak.principal.organization_id"] = ar.Principal.OrgID
	}
	if ar.Scope.Kind != "" {
		attrs["tokamak.scope.kind"] = string(ar.Scope.Kind)
	}
	if ar.Scope.ID != 0 {
		attrs["tokamak.scope.id"] = ar.Scope.ID
	}
	credentials := map[string]string{
		"auth_method":    "gateway_delegation",
		"principal_type": string(ar.Principal.Type),
		"request_id":     ar.RequestID,
	}
	// The canonical key id from the delegation JWT's
	// tokamak.principal.api_key_id claim (billing A2a). Bridging it into
	// Credentials is what makes APIKeyIDFromContext — and therefore
	// usage-row key attribution — work on the gateway-fronted path, where
	// core never sees the raw key.
	if ar.Principal.APIKeyID != "" {
		credentials["api_key_id"] = ar.Principal.APIKeyID
	}
	// The key's manual agent classification (tokamak.principal.agent_*),
	// bridged the same way so usage capture stamps what the credential
	// carried at admission. buildAR already refused it on non-key principals.
	if ar.Principal.AgentID != "" {
		credentials["agent_id"] = ar.Principal.AgentID
		credentials["agent_type"] = ar.Principal.AgentType
		credentials["agent_revision"] = strconv.FormatInt(ar.Principal.AgentRevision, 10)
	}
	return domain.Principal{
		ID:          id,
		AuthMethod:  method,
		Subject:     ar.Principal.Subject,
		Issuer:      fallbackIssuer,
		Email:       ar.Principal.Email,
		Attributes:  attrs,
		Scopes:      []string{ar.Permission},
		Credentials: credentials,
	}
}

// PrincipalFromContext returns the authenticated principal, if any.
func PrincipalFromContext(c *gin.Context) (domain.Principal, bool) {
	val, ok := c.Get(principalContextKey)
	if !ok {
		return domain.Principal{}, false
	}
	principal, ok := val.(domain.Principal)
	return principal, ok
}

// IsAPIKeyPrincipal reports whether the current request authenticated via API key.
func IsAPIKeyPrincipal(c *gin.Context) bool {
	p, ok := PrincipalFromContext(c)
	return ok && p.AuthMethod == domain.AuthMethodAPIKey
}

// APIKeyIDFromContext returns the authenticated API key's id (the auth-side
// api_keys.id UUID) when the request authenticated with an API key: validated
// directly against core/auth, or gateway-fronted, where the delegation JWT's
// tokamak.principal.api_key_id claim is bridged into Credentials by
// principalFromAuthorizedRequest. Nil for any other principal, and for a
// delegation token minted without the claim.
func APIKeyIDFromContext(c *gin.Context) *string {
	p, ok := PrincipalFromContext(c)
	if !ok || p.AuthMethod != domain.AuthMethodAPIKey {
		return nil
	}
	id := strings.TrimSpace(p.Credentials["api_key_id"])
	if id == "" {
		return nil
	}
	return &id
}

// AgentAttribution is the API key's manual agent classification as the
// delegation token carried it: the grouping identity, its type and the
// assignment revision observed at admission. Zero value = unassigned.
type AgentAttribution struct {
	ID       string
	Type     string
	Revision int64
}

// AgentAttributionFromContext returns the agent classification bridged from
// the tokamak.principal.agent_* claims, or nil when the request did not
// authenticate with an assigned API key. It is attribution metadata for the
// usage fact and never an authorization input.
func AgentAttributionFromContext(c *gin.Context) *AgentAttribution {
	p, ok := PrincipalFromContext(c)
	if !ok || p.AuthMethod != domain.AuthMethodAPIKey {
		return nil
	}
	id := strings.TrimSpace(p.Credentials["agent_id"])
	if id == "" {
		return nil
	}
	out := &AgentAttribution{ID: id, Type: strings.TrimSpace(p.Credentials["agent_type"])}
	if rev, err := strconv.ParseInt(p.Credentials["agent_revision"], 10, 64); err == nil && rev > 0 {
		out.Revision = rev
	}
	return out
}

func setPrincipal(c *gin.Context, principal domain.Principal) {
	c.Set(principalContextKey, principal)
	// expose commonly-used identity values for downstream handlers
	c.Set("user_id", principal.ID)
	c.Set("user_email", principal.Email)
	if len(principal.FeatureFlags) > 0 {
		c.Set("feature_flags", principal.FeatureFlags)
	}
	if len(principal.Roles) > 0 {
		c.Set("realm_roles", principal.Roles)
	}
	if orgID, ok := principalOrganizationID(principal.Attributes); ok {
		c.Set("organization_id", uint(orgID)) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		c.Request.Header.Set("X-Tokamak-Authz-Organization-ID", strconv.FormatInt(orgID, 10))
	}
	c.Request.Header.Set("X-Principal-Id", principal.ID)
	c.Request.Header.Set("X-Auth-Method", string(principal.AuthMethod))
	if principal.ID != "" {
		c.Request.Header.Set("X-User-ID", principal.ID)
	}
	if principal.Subject != "" {
		c.Request.Header.Set("X-User-Subject", principal.Subject)
	}
	if principal.Username != "" {
		c.Request.Header.Set("X-User-Username", principal.Username)
	}
	if principal.Email != "" {
		c.Request.Header.Set("X-User-Email", principal.Email)
	}
	if len(principal.Scopes) > 0 {
		c.Request.Header.Set("X-Scopes", strings.Join(principal.Scopes, " "))
	}
}

func principalOrganizationID(attrs map[string]any) (int64, bool) {
	for _, key := range []string{"tokamak.principal.organization_id", "organization_id"} {
		if id, ok := int64Attribute(attrs[key]); ok && id > 0 {
			return id, true
		}
	}
	return 0, false
}

func int64Attribute(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case uint:
		return int64(v), true //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	case uint64:
		if v <= uint64(^uint(0)>>1) {
			return int64(v), true
		}
	case uint32:
		return int64(v), true
	case float64:
		if v == float64(int64(v)) {
			return int64(v), true
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

// principalFromBearerAPIKey checks if the Bearer token is an API key
// and validates it using the API key service.
// principalFromBearerAPIKeyResult holds the result of Bearer API key validation.
// When an API key was detected but validation failed, err is set so the middleware
// can return a specific error instead of falling through to the generic "authentication required".
type principalFromBearerAPIKeyResult struct {
	principal domain.Principal
	ok        bool
	attempted bool  // true if an API key was detected (even if validation failed)
	err       error // non-nil when key was detected but validation failed
}

func principalFromBearerAPIKey(c *gin.Context, apiKeyService *apikey.Service, fallbackIssuer string, logger zerolog.Logger) principalFromBearerAPIKeyResult {
	if apiKeyService == nil {
		return principalFromBearerAPIKeyResult{}
	}

	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return principalFromBearerAPIKeyResult{}
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return principalFromBearerAPIKeyResult{}
	}

	token := strings.TrimSpace(parts[1])
	if token == "" || !isLikelyAPIKeyToken(token) {
		return principalFromBearerAPIKeyResult{}
	}

	tokenPrefix := token
	if len(tokenPrefix) > 5 {
		tokenPrefix = tokenPrefix[:5]
	}
	tokenSuffix := ""
	if len(token) >= 4 {
		tokenSuffix = token[len(token)-4:]
	}

	logger.Info().
		Str("token_prefix", tokenPrefix+"...").
		Msg("API key detected in Authorization header - validating directly")

	userInfo, err := apiKeyService.ValidateAPIKey(context.Background(), token)
	if err != nil {
		logger.Error().
			Err(err).
			Str("token_prefix", tokenPrefix+"...").
			Str("token_suffix", "..."+tokenSuffix).
			Str("path", c.FullPath()).
			Str("method", c.Request.Method).
			Str("client_ip", c.ClientIP()).
			Msg("[auth] Bearer API key validation failed")
		return principalFromBearerAPIKeyResult{attempted: true, err: err}
	}

	logger.Info().
		Str("user_id", userInfo.UserID).
		Str("email", userInfo.Email).
		Msg("API key validated successfully")

	return principalFromBearerAPIKeyResult{
		principal: domain.Principal{
			ID:         userInfo.UserID,
			AuthMethod: domain.AuthMethodAPIKey,
			Subject:    userInfo.UserID,
			Issuer:     fallbackIssuer,
			Username:   userInfo.Username,
			Email:      userInfo.Email,
			Credentials: map[string]string{
				"api_key_validation": "direct",
				"user_id":            userInfo.UserID,
				"external_subject":   userInfo.Subject,
				"api_key_id":         userInfo.APIKeyID,
				"api_key_source":     userInfo.APIKeySource,
				"api_key_is_system":  boolString(userInfo.IsSystem),
				"auth_method":        userInfo.AuthMethod,
			},
		},
		ok:        true,
		attempted: true,
	}
}

// principalFromXAPIKeyResult holds the result of X-API-Key validation.
type principalFromXAPIKeyResult struct {
	principal domain.Principal
	ok        bool
	attempted bool  // true if an X-API-Key header was present (even if validation failed)
	err       error // non-nil when key was present but validation failed
}

// principalFromXAPIKey checks if the X-API-Key header contains a valid API key
// and validates it using the API key service.
func principalFromXAPIKey(c *gin.Context, apiKeyService *apikey.Service, fallbackIssuer string, logger zerolog.Logger) principalFromXAPIKeyResult {
	if apiKeyService == nil {
		return principalFromXAPIKeyResult{}
	}

	apiKey := strings.TrimSpace(c.GetHeader("X-API-Key"))
	if apiKey == "" {
		return principalFromXAPIKeyResult{}
	}

	userInfo, err := apiKeyService.ValidateAPIKey(context.Background(), apiKey)
	if err != nil {
		logger.Error().
			Err(err).
			Str("path", c.FullPath()).
			Str("method", c.Request.Method).
			Str("client_ip", c.ClientIP()).
			Msg("[auth] X-API-Key validation failed")
		return principalFromXAPIKeyResult{attempted: true, err: err}
	}

	logger.Debug().
		Str("user_id", userInfo.UserID).
		Msg("X-API-Key validated successfully")

	return principalFromXAPIKeyResult{
		principal: domain.Principal{
			ID:         userInfo.UserID,
			AuthMethod: domain.AuthMethodAPIKey,
			Subject:    userInfo.UserID,
			Issuer:     fallbackIssuer,
			Username:   userInfo.Username,
			Email:      userInfo.Email,
			Credentials: map[string]string{
				"api_key_validation": "x-api-key",
				"user_id":            userInfo.UserID,
				"external_subject":   userInfo.Subject,
				"api_key_id":         userInfo.APIKeyID,
				"api_key_source":     userInfo.APIKeySource,
				"api_key_is_system":  boolString(userInfo.IsSystem),
				"auth_method":        userInfo.AuthMethod,
			},
		},
		ok:        true,
		attempted: true,
	}
}

func principalFromJWT(c *gin.Context, validator *authvalidator.CompositeValidator) (domain.Principal, bool, error) {
	if validator == nil {
		return domain.Principal{}, false, http.ErrNoCookie
	}

	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return domain.Principal{}, false, http.ErrNoCookie
	}
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return domain.Principal{}, false, http.ErrNoCookie
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return domain.Principal{}, false, http.ErrNoCookie
	}

	// API keys are handled by principalFromBearerAPIKey, skip here.
	if isLikelyAPIKeyToken(token) {
		return domain.Principal{}, false, http.ErrNoCookie
	}

	claims, err := validator.Validate(c.Request.Context(), token)
	if err != nil {
		return domain.Principal{}, false, err
	}
	credentials := map[string]string{
		"token_id": claims.TokenID,
	}
	if claims.Issuer != "" {
		credentials["issuer"] = claims.Issuer
	}
	if claims.Picture != "" {
		credentials["picture"] = claims.Picture
	}
	if claims.AuthorizedParty != "" {
		credentials["authorized_party"] = claims.AuthorizedParty
	}

	return domain.Principal{
		ID:              claims.Subject,
		AuthMethod:      domain.AuthMethodJWT,
		Subject:         claims.Subject,
		Issuer:          claims.Issuer,
		AuthorizedParty: claims.AuthorizedParty,
		Audience:        claims.Audience,
		Username:        claims.PreferredUsername,
		Email:           claims.Email,
		Name:            claims.Name,
		Roles:           claims.Roles,
		FeatureFlags:    claims.FeatureFlags,
		Attributes:      claims.Attributes,
		Scopes:          claims.Scopes,
		Credentials:     credentials,
	}, true, nil
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

// GetUserIDFromContext returns the authenticated user's ID as a string
func GetUserIDFromContext(c *gin.Context) string {
	principal, ok := PrincipalFromContext(c)
	if !ok {
		return ""
	}
	return principal.ID
}

// AuditUserRef returns the caller's identity for uuid audit columns
// (created_by / updated_by), or nil when no UUID-shaped identity is available.
//
// Principal.ID is the Keycloak subject (a UUID) for JWT logins but the numeric
// tokamak user id for API-key callers. Writing the numeric id into a uuid
// column fails with "invalid input syntax for type uuid", so callers must not
// pass Principal.ID directly. This helper prefers Principal.ID when it is a
// UUID, falls back to Principal.Subject (the Keycloak UUID, which API-key
// principals still carry), and otherwise returns nil so the column is stored
// NULL — matching rows created before attribution existed.
func AuditUserRef(c *gin.Context) *string {
	principal, ok := PrincipalFromContext(c)
	if !ok {
		return nil
	}
	return PrincipalUUIDRef(principal)
}

// PrincipalUUIDRef returns a pointer to the first UUID-valid identifier on the
// principal (ID, then Subject), or nil when neither is a UUID. Exposed for
// handlers that already hold a resolved principal.
func PrincipalUUIDRef(principal domain.Principal) *string {
	for _, candidate := range []string{principal.ID, principal.Subject} {
		s := strings.TrimSpace(candidate)
		if s == "" {
			continue
		}
		if _, err := uuid.Parse(s); err == nil {
			return &s
		}
	}
	return nil
}

func isLikelyAPIKeyToken(token string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(token))
	if trimmed == "" {
		return false
	}
	// Support both legacy "sk_*" and common provider-style "sk-*" prefixes.
	return strings.HasPrefix(trimmed, "sk_") || strings.HasPrefix(trimmed, "sk-")
}
