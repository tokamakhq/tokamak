package middlewares

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain"
)

// ctxWithPrincipal builds a gin context carrying the given principal, mirroring
// what the auth middleware stores under principalContextKey.
func ctxWithPrincipal(p *domain.Principal) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if p != nil {
		c.Set(principalContextKey, *p)
	}
	return c
}

const sampleUUID = "11111111-2222-4333-8444-555555555555"

func TestPrincipalUUIDRef(t *testing.T) {
	t.Run("uuid id is used directly (JWT login)", func(t *testing.T) {
		ref := PrincipalUUIDRef(domain.Principal{ID: sampleUUID})
		require.NotNil(t, ref)
		require.Equal(t, sampleUUID, *ref)
	})

	t.Run("numeric id falls back to uuid subject (API-key caller)", func(t *testing.T) {
		// Regression: an API-key principal carries the numeric tokamak user id
		// in ID. It must NOT be returned (writing it into a uuid column 500s);
		// the Keycloak subject UUID is used instead.
		ref := PrincipalUUIDRef(domain.Principal{ID: "9001", Subject: sampleUUID})
		require.NotNil(t, ref)
		require.Equal(t, sampleUUID, *ref, "must use the UUID subject, never the numeric id")
	})

	t.Run("numeric id with no uuid subject yields nil (store NULL)", func(t *testing.T) {
		ref := PrincipalUUIDRef(domain.Principal{ID: "23", Subject: ""})
		require.Nil(t, ref)
	})

	t.Run("non-uuid id and non-uuid subject yield nil", func(t *testing.T) {
		ref := PrincipalUUIDRef(domain.Principal{ID: "23", Subject: "not-a-uuid"})
		require.Nil(t, ref)
	})

	t.Run("empty principal yields nil", func(t *testing.T) {
		require.Nil(t, PrincipalUUIDRef(domain.Principal{}))
	})
}

func TestAuditUserRef(t *testing.T) {
	t.Run("no principal in context yields nil", func(t *testing.T) {
		require.Nil(t, AuditUserRef(ctxWithPrincipal(nil)))
	})

	t.Run("api-key principal (numeric id, uuid subject) yields the subject", func(t *testing.T) {
		ref := AuditUserRef(ctxWithPrincipal(&domain.Principal{
			ID:         "9001",
			AuthMethod: domain.AuthMethodAPIKey,
			Subject:    sampleUUID,
		}))
		require.NotNil(t, ref)
		require.Equal(t, sampleUUID, *ref)
	})

	t.Run("api-key principal with no uuid identity yields nil (NULL created_by)", func(t *testing.T) {
		ref := AuditUserRef(ctxWithPrincipal(&domain.Principal{
			ID:         "9001",
			AuthMethod: domain.AuthMethodAPIKey,
			Subject:    "u2-non-uuid-subject",
		}))
		require.Nil(t, ref, "the numeric id must never be written into a uuid column")
	})

	t.Run("jwt principal (uuid id) yields the id", func(t *testing.T) {
		ref := AuditUserRef(ctxWithPrincipal(&domain.Principal{
			ID:         sampleUUID,
			AuthMethod: domain.AuthMethodJWT,
		}))
		require.NotNil(t, ref)
		require.Equal(t, sampleUUID, *ref)
	})
}
