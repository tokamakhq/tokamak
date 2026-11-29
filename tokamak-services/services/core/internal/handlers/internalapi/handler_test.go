package internalapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func setAR(c *gin.Context, perm string) {
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal:  contract.Principal{ID: 1, Type: contract.PrincipalUser, Email: "u@example.com"},
		Permission: perm,
		RequestID:  "test-req",
	})
}

func TestRequireCoreAccessPurpose_MissingAR(t *testing.T) {
	gw := gin.New()
	gw.Use(RequireCoreAccessPurpose())
	gw.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", rec.Code)
	}
}

func TestRequireCoreAccessPurpose_WrongPurpose(t *testing.T) {
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, "mcp.connector.outbound"); c.Next() })
	gw.Use(RequireCoreAccessPurpose())
	gw.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d want 403", rec.Code)
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if !strings.Contains(body.Error, "core-access") {
		t.Fatalf("error = %q want core-access mention", body.Error)
	}
}

func TestRequireCoreAccessPurpose_HappyPath(t *testing.T) {
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, contract.PurposeCoreAccess); c.Next() })
	gw.Use(RequireCoreAccessPurpose())
	gw.GET("/x", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d want 200", rec.Code)
	}
}

func TestIsHexSHA256(t *testing.T) {
	good := hex.EncodeToString(sha256Bytes("abc"))
	if !isHexSHA256(good) {
		t.Fatalf("good hash rejected: %s", good)
	}
	cases := []string{
		"",                      // empty
		strings.Repeat("g", 64), // non-hex char
		strings.Repeat("a", 63), // wrong length
		strings.Repeat("a", 65),
		strings.ToUpper(good), // uppercase rejected (we accept only lowercase)
	}
	for _, c := range cases {
		if isHexSHA256(c) {
			t.Fatalf("bad accepted: %q", c)
		}
	}
}

func sha256Bytes(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func TestLookupAPIKey_BadInputs(t *testing.T) {
	h := &Handler{}
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, contract.PurposeCoreAccess); c.Next() })
	gw.POST("/api-key", h.LookupAPIKey)

	t.Run("empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api-key", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("non-hex hash", func(t *testing.T) {
		body, _ := json.Marshal(apiKeyLookupRequest{Hash: "not-hex"})
		req := httptest.NewRequest(http.MethodPost, "/api-key", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rec.Code)
		}
	})
}

func TestSessionsRotate_BadInputs(t *testing.T) {
	h := &Handler{}
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, contract.PurposeCoreAccess); c.Next() })
	gw.POST("/rotate", h.SessionsRotate)

	t.Run("missing token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/rotate", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("store unavailable", func(t *testing.T) {
		body, _ := json.Marshal(rotateRequest{RefreshToken: "raw-token"})
		req := httptest.NewRequest(http.MethodPost, "/rotate", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		// Handler has nil refreshTokenStore so it returns 500.
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d want 500", rec.Code)
		}
	})
}

func TestDomainMapping_MissingDomain(t *testing.T) {
	h := &Handler{}
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, contract.PurposeCoreAccess); c.Next() })
	gw.GET("/domain-mappings/:domain", h.DomainMapping)

	// gin captures the param after the slash; the empty case maps to
	// "/" not matching at all (404), so test a route where domain ends
	// up empty after trim. Simulate via direct context call instead.
	req := httptest.NewRequest(http.MethodGet, "/domain-mappings/%20", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want 400", rec.Code)
	}
}

func TestBySubject_MissingSub(t *testing.T) {
	h := &Handler{}
	gw := gin.New()
	gw.Use(func(c *gin.Context) { setAR(c, contract.PurposeCoreAccess); c.Next() })
	gw.GET("/principals/by-subject/:sub", h.BySubject)

	req := httptest.NewRequest(http.MethodGet, "/principals/by-subject/%20", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	// nil userRepo will panic before validation; we set nil so we
	// expect NotFound after the empty-sub check passes through trim.
	// Skip: the trimmed sub is empty → BadRequest path.
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want 400", rec.Code)
	}
}
