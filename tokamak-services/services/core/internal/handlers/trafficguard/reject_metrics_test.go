package trafficguard

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/trafficlimit"
)

// Every traffic-guard refusal is counted at stage=guard under the code the
// caller received in the body, and an admitted request is not counted.
func TestGuardRefusalsAreCountedAtTheGuardStage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"rate", &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 30}, "rate_limit"},
		{"concurrency", &trafficlimit.Refusal{Code: "concurrency_limit", RetryAfter: 2}, "concurrency_limit"},
		{"store down", errors.New("database down"), "traffic_capacity_unavailable"},
		{"admitted", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, _ := trafficlimit.ParsePolicy("")
			router := gin.New()
			router.Use(func(c *gin.Context) {
				contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 1, OrgID: 2}})
			}, Middleware(trafficlimit.New(&repository{err: tc.err}, policy, uuid.NewString)))
			router.POST("/v1/messages", func(c *gin.Context) { c.Status(200) })

			code := tc.code
			if code == "" {
				code = "rate_limit"
			}
			before := inferencemetrics.RejectCount(inferencemetrics.StageGuard, code)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`)))
			after := inferencemetrics.RejectCount(inferencemetrics.StageGuard, code)

			if tc.code == "" {
				if rec.Code != 200 || after != before {
					t.Fatalf("an admitted request was counted as a refusal: %d delta %v", rec.Code, after-before)
				}
				return
			}
			var body struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body.Error != tc.code || after != before+1 {
				t.Fatalf("body code %q, guard/%s delta %v", body.Error, tc.code, after-before)
			}
		})
	}
}

func TestAMissingPrincipalIsCountedAtTheGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	policy, _ := trafficlimit.ParsePolicy("")
	router := gin.New()
	router.Use(Middleware(trafficlimit.New(&repository{}, policy, uuid.NewString)))
	router.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(200) })
	before := inferencemetrics.RejectCount(inferencemetrics.StageGuard, inferencemetrics.CodeAuthenticationRequired)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)))
	if rec.Code != 401 || inferencemetrics.RejectCount(inferencemetrics.StageGuard, inferencemetrics.CodeAuthenticationRequired) != before+1 {
		t.Fatalf("status %d; a 401 at the guard was not counted", rec.Code)
	}
}

// WriteError on its own renders and does not count: the provider capacity
// step shares it and records its own stage.
func TestWriteErrorDoesNotCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	before := inferencemetrics.RejectCount(inferencemetrics.StageGuard, "upstream_cooldown")
	WriteError(c, &trafficlimit.Refusal{Code: "upstream_cooldown", RetryAfter: 60})
	if inferencemetrics.RejectCount(inferencemetrics.StageGuard, "upstream_cooldown") != before {
		t.Fatal("WriteError counted a refusal it only rendered")
	}
}
