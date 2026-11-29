package middlewares

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/authz/headers"
	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/domain/clientidentity"
)

const otlpPrincipalIDKey = "otlp_principal_id"

// otlpAPIKeyIDKey carries the canonical api_keys.id (UUID) of the validated
// key so ingest can attribute usage rows to the credential.
const otlpAPIKeyIDKey = "otlp_api_key_id" //nolint:gosec // G101: header or context key name, not a credential

// OTLPAPIKey authenticates the export and carries its credential's organization
// and team into the trusted principal. Rejections are explicit 401 responses;
// an unavailable validator returns 503. Raw credentials are removed on success.
func OTLPAPIKey(svc *apikey.Service, logger zerolog.Logger) gin.HandlerFunc {
	scoped := logger.With().Str("component", "otlp-apikey-mw").Logger()
	return func(c *gin.Context) {
		key := extractOTLPAPIKey(c)
		if key == "" {
			scoped.Warn().Str("path", c.FullPath()).Str("client", OTLPClientLabel(c)).Msg("missing API key")
			c.JSON(401, gin.H{"message": "Invalid or missing API key"})
			c.Abort()
			return
		}
		if svc == nil {
			scoped.Warn().Msg("apikey service unavailable")
			c.JSON(503, gin.H{"message": "Authentication unavailable"})
			c.Abort()
			return
		}

		info, err := svc.ValidateAPIKey(c.Request.Context(), key)
		if err != nil || info == nil {
			scoped.Warn().Err(err).Str("path", c.FullPath()).Str("client", OTLPClientLabel(c)).Msg("API key rejected")
			c.JSON(401, gin.H{"message": "Invalid or missing API key"})
			c.Abort()
			return
		}
		uid, err := strconv.ParseUint(info.UserID, 10, 64)
		if err != nil || uid == 0 {
			scoped.Warn().Err(err).Str("path", c.FullPath()).Str("client", OTLPClientLabel(c)).Msg("invalid user id from API key")
			c.JSON(401, gin.H{"message": "Invalid or missing API key"})
			c.Abort()
			return
		}

		// Strip credentials before the handler runs.
		c.Request.Header.Del(headers.APIKey)
		c.Request.Header.Del(headers.Authorization)

		// Populate typed identity for the handler.
		c.Set(otlpPrincipalIDKey, uint(uid))
		if info.KeyID != "" {
			c.Set(otlpAPIKeyIDKey, info.KeyID)
		}
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{
				ID:       int64(uid), //nolint:gosec // G115: API key id issued by the database; positive
				Type:     contract.PrincipalAPIKey,
				Email:    info.Email,
				APIKeyID: info.KeyID,
				OrgID:    info.OrganizationID,
				TeamID:   info.TeamID,
			},
			RequestID: RequestIDFromContext(c),
		})
		c.Next()
	}
}

// OTLPClientLabel is the bounded client label of an export, for rejection logs
// only: the declared X-Client-Name, else the exporter's User-Agent product.
// Every OTel SDK's own User-Agent (OTel-OTLP-Exporter-JavaScript/…) is
// "unknown", so the declared label is what tells Cowork from Claude Code.
// Never authorization.
func OTLPClientLabel(c *gin.Context) string {
	if label := clientidentity.Normalize(c.GetHeader("X-Client-Name")); label != "unknown" {
		return label
	}
	return clientidentity.FromUserAgent(c.GetHeader("User-Agent"))
}

// OTLPAPIKeyIDFromContext returns the canonical id of the API key the OTLP
// caller authenticated with, or nil when unset. The middleware resolved the
// key anyway — dropping its id was why source='otlp' rows never carried
// api_key_id.
func OTLPAPIKeyIDFromContext(c *gin.Context) *string {
	v, ok := c.Get(otlpAPIKeyIDKey)
	if !ok {
		return nil
	}
	id, ok := v.(string)
	if !ok || id == "" {
		return nil
	}
	return &id
}

// OTLPPrincipalIDFromContext returns the resolved principal id set by
// OTLPAPIKey middleware. Returns (0, false) when not set.
func OTLPPrincipalIDFromContext(c *gin.Context) (uint, bool) {
	v, ok := c.Get(otlpPrincipalIDKey)
	if !ok {
		return 0, false
	}
	id, ok := v.(uint)
	return id, ok
}

// extractOTLPAPIKey reads X-API-Key first (the OTEL_EXPORTER_OTLP_HEADERS
// canonical channel) then falls back to a Bearer Authorization.
func extractOTLPAPIKey(c *gin.Context) string {
	if k := strings.TrimSpace(c.GetHeader(headers.APIKey)); k != "" {
		return k
	}
	if auth := c.GetHeader(headers.Authorization); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}
