package identity

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/infra/auth"
	"tokamak/core/internal/responses"
	"tokamak/contract/utils/ptr"
)

// Handler manages internal API key endpoints authenticated via Keycloak tokens.
type Handler struct {
	keycloakValidator *auth.KeycloakValidator
	apiKeyService     *apikey.Service
	userService       *user.Service
	logger            zerolog.Logger
}

// NewHandler constructs a new internal key handler.
// Returns nil if keycloakValidator is nil (Keycloak disabled).
func NewHandler(
	keycloakValidator *auth.KeycloakValidator,
	apiKeyService *apikey.Service,
	userService *user.Service,
	logger zerolog.Logger,
) *Handler {
	if keycloakValidator == nil {
		return nil
	}
	return &Handler{
		keycloakValidator: keycloakValidator,
		apiKeyService:     apiKeyService,
		userService:       userService,
		logger:            logger.With().Str("component", "internal-key-handler").Logger(),
	}
}

type createInternalKeyRequest struct {
	Name   string  `json:"name" binding:"required"`
	Expire *string `json:"expire,omitempty"` // Duration string like "720h", "30d"
}

type internalKeyResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Prefix    string    `json:"prefix"`
	Suffix    string    `json:"suffix"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Status    string    `json:"status"`
	Key       string    `json:"key,omitempty"`
}

// Create validates a Keycloak Bearer token, provisions the user, and issues a Tokamak API key.
//
// @Summary Create API key via Keycloak token
// @Description Validates a Keycloak OIDC Bearer token, auto-provisions the user, and returns a Tokamak API key.
// @Tags Internal API Keys
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer <keycloak-token>"
// @Param body body createInternalKeyRequest true "API key creation request"
// @Success 201 {object} internalKeyResponse "Created API key with secret"
// @Failure 400 {object} responses.ErrorResponse "Invalid request payload"
// @Failure 401 {object} responses.ErrorResponse "Invalid or missing Keycloak token"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /internal/api-keys [post]
func (h *Handler) Create(c *gin.Context) {
	// Extract and validate Keycloak Bearer token
	claims, err := h.extractKeycloakClaims(c)
	if err != nil {
		h.logger.Warn().Err(err).Msg("keycloak token validation failed")
		responses.HandleErrorWithStatus(c, http.StatusUnauthorized, err, "invalid keycloak token")
		return
	}

	// Parse request body
	var req createInternalKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleErrorWithStatus(c, http.StatusBadRequest, err, "invalid request payload")
		return
	}

	// Ensure user exists (find-or-create with auth_provider = "keycloak")
	identity := user.Identity{
		Provider: "keycloak",
		Issuer:   claims.Issuer,
		Subject:  claims.Subject,
	}
	if claims.PreferredUsername != "" {
		identity.Username = ptr.ToString(claims.PreferredUsername)
	}
	if claims.Email != "" {
		identity.Email = ptr.ToString(claims.Email)
	}
	if claims.Name != "" {
		identity.Name = ptr.ToString(claims.Name)
	}
	if claims.Picture != "" {
		identity.Picture = ptr.ToString(claims.Picture)
	}

	usr, err := h.userService.EnsureUser(c.Request.Context(), identity)
	if err != nil {
		h.logger.Error().Err(err).Str("subject", claims.Subject).Msg("failed to ensure keycloak user")
		responses.HandleErrorWithStatus(c, http.StatusInternalServerError, err, "failed to provision user")
		return
	}

	h.logger.Info().
		Uint("user_id", usr.ID).
		Str("subject", claims.Subject).
		Str("email", claims.Email).
		Msg("keycloak user resolved")

	// Parse expiry duration
	var ttl time.Duration
	if req.Expire != nil && *req.Expire != "" {
		ttl, err = parseDuration(*req.Expire)
		if err != nil {
			responses.HandleErrorWithStatus(c, http.StatusBadRequest, err, "invalid expire duration")
			return
		}
	}

	// Create the API key
	key, secret, err := h.apiKeyService.CreateKey(c.Request.Context(), usr, req.Name, ttl, apikey.SourceKeycloak)
	if err != nil {
		h.logger.Error().Err(err).Msg("failed to create api key for keycloak user")
		if errors.Is(err, apikey.ErrLimitExceeded) {
			responses.HandleErrorWithStatus(c, http.StatusBadRequest, err, "api key limit reached")
			return
		}
		responses.HandleErrorWithStatus(c, http.StatusInternalServerError, err, "failed to create api key")
		return
	}

	c.JSON(http.StatusCreated, internalKeyResponse{
		ID:        key.ID,
		Name:      key.Name,
		Prefix:    key.Prefix,
		Suffix:    key.Suffix,
		Source:    key.Source,
		CreatedAt: key.CreatedAt,
		ExpiresAt: key.ExpiresAt,
		Status:    keyStatus(key),
		Key:       secret,
	})
}

// extractKeycloakClaims extracts and validates the Keycloak Bearer token from the request.
func (h *Handler) extractKeycloakClaims(c *gin.Context) (*auth.PrincipalClaims, error) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return nil, errors.New("authorization header required")
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return nil, errors.New("Bearer token required") //nolint:staticcheck // ST1005: client-visible message, "Bearer" is the scheme name
	}

	token := strings.TrimSpace(parts[1])
	if token == "" {
		return nil, errors.New("empty bearer token")
	}

	// Reject Tokamak API keys — those start with sk_
	if strings.HasPrefix(token, "sk_") {
		return nil, errors.New("API keys not accepted on this endpoint, use a Keycloak token")
	}

	return h.keycloakValidator.Validate(c.Request.Context(), token)
}

// parseDuration parses a duration string, supporting "d" suffix for days.
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}

	// Support "30d" as shorthand for days
	if strings.HasSuffix(s, "d") {
		dayStr := strings.TrimSuffix(s, "d")
		var days int
		// Manual parse
		for _, ch := range dayStr {
			if ch < '0' || ch > '9' {
				return 0, errors.New("invalid day duration format")
			}
			days = days*10 + int(ch-'0')
		}
		if days <= 0 {
			return 0, errors.New("duration must be positive")
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}

	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration: %w", err)
	}
	if d <= 0 {
		return 0, errors.New("duration must be positive")
	}
	return d, nil
}

func keyStatus(key *apikey.APIKey) string {
	now := time.Now()
	switch {
	case key.RevokedAt != nil:
		return "revoked"
	case now.After(key.ExpiresAt):
		return "expired"
	default:
		return "active"
	}
}
