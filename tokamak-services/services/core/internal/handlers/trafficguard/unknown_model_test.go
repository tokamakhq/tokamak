package trafficguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/core/internal/domain/trafficlimit"
	middlewares "tokamak/core/internal/middleware"
)

// A request the model gate exempted as an unknown model pays no capacity
// transaction, even when a limit would refuse it or the store is down.
func TestExemptedUnknownModelSkipsTheCapacityTransaction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, repoErr := range []error{nil, &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 5}, errors.New("database down")} {
		repo := &repository{err: repoErr}
		policy, _ := trafficlimit.ParsePolicy("")
		policy.Organization = trafficlimit.Limit{TPM: 1000}
		service := trafficlimit.New(repo, policy, uuid.NewString)
		router := gin.New()
		router.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k"}})
			ExemptUnknownModel(c)
		}, Middleware(service))
		router.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(http.StatusNotFound) })
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"ghost"}`)))
		if rec.Code != http.StatusNotFound || repo.acquired != 0 || repo.released != 0 {
			t.Fatalf("repoErr=%v: status %d acquired=%d released=%d", repoErr, rec.Code, repo.acquired, repo.released)
		}
	}
}

// The exemption does not lift authentication.
func TestExemptionDoesNotSkipTheAuthorizationCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &repository{}
	policy, _ := trafficlimit.ParsePolicy("")
	router := gin.New()
	router.Use(func(c *gin.Context) { ExemptUnknownModel(c) }, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
	router.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(http.StatusOK) })
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

// With the body already captured (the gate runs first), the guard bounds the
// reservation from that capture and the handler still reads the same bytes.
func TestGuardReadsTheCapturedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var reserved int64
	repo := &repository{onAcquire: func(tokens int64) { reserved = tokens }}
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 1_000_000}
	router := gin.New()
	var seen string
	router.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "k"}})
		middlewares.CaptureRawBody(c)
	}, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		middlewares.CaptureRawBody(c)
		raw, _ := middlewares.RawBody(c)
		seen = string(raw)
		c.Status(http.StatusOK)
	})
	body := `{"model":"acme/m","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || repo.acquired != 1 || reserved <= 50 || seen != body {
		t.Fatalf("status %d acquired=%d reserved=%d body=%q", rec.Code, repo.acquired, reserved, seen)
	}
}
