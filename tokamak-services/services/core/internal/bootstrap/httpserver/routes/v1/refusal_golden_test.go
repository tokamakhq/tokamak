package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/refusaldialect"
	"tokamak/core/internal/handlers/trafficguard"
	"tokamak/core/internal/testhelpers/refusalgolden"
)

// TestFrozenRefusalBodies_Golden pins every admission-refusal body the three
// frozen dialect routes can answer with — the response-shape half the path pin
// above leaves out ("response-shape pinning belongs in a separate
// captured-baseline test").
//
// Each case goes through the REAL writers and the REAL middleware on the real
// frozen path: creditgate.WriteAdmissionRefusal, which every dialect route calls
// for billing and usage-limit refusals, and trafficguard.Middleware, which runs
// on the /v1 group ahead of every route. Refusals are built from the ADR-0001
// §9 table (billingcontract.AdmissionRefusals), not typed here, so the status
// and retryability are the contract's.
//
// The golden files live in internal/testhelpers/refusalgolden/testdata; a
// change to any refusal body is a diff there. Every case runs twice (B3):
// with the route on the flat AZ-30 envelope (`<case>.golden`, the shape that
// shipped before the dialects and still ships by default) and with the route
// switched to its own dialect (`<case>.dialect.golden`). Diffing the two
// files of a case is the review of the AZ-30 revision.
func TestFrozenRefusalBodies_Golden(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, route := range refusalgolden.Routes() {
		path := refusalgolden.Paths[route]
		for _, tc := range refusalCases() {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				rec := serveRefusal(t, path, tc, refusaldialect.Routes{})
				refusalgolden.Compare(t, route, tc.name, rec)
			})
			t.Run(route+"/"+tc.name+"/dialect", func(t *testing.T) {
				rec := serveRefusal(t, path, tc, refusaldialect.RoutesFrom([]string{route}))
				refusalgolden.Compare(t, route, tc.name+".dialect", rec)
			})
		}
	}
}

// TestDialectRefusals_ASwitchedRouteLeavesTheOthersFlat pins that the switch is
// per route: turning on messages changes nothing on chat or responses. The
// Images API is not behind the switch at all: it always answers in OpenAI's
// shape, because its clients are the OpenAI SDKs.
func TestDialectRefusals_ASwitchedRouteLeavesTheOthersFlat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tc := refusalCases()[0] // billing_insufficient_credit
	on := refusaldialect.RoutesFrom([]string{"messages"})
	for _, route := range []string{refusalgolden.RouteChat, refusalgolden.RouteResponses} {
		rec := serveRefusal(t, refusalgolden.Paths[route], tc, on)
		refusalgolden.Compare(t, route, tc.name, rec)
	}
	for _, routes := range []refusaldialect.Routes{refusaldialect.RoutesFrom(nil), refusaldialect.RoutesFrom([]string{"all"})} {
		rec := serveRefusal(t, "/v1/images/generations", tc, routes)
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("images refusal is not JSON: %v", err)
		}
		obj, ok := env["error"].(map[string]any)
		if !ok || obj["code"] != tc.name[len("billing_"):] || obj["message"] == nil {
			t.Fatalf("images must answer in OpenAI's error shape whatever is switched on, got %s", rec.Body.String())
		}
	}
}

type refusalCase struct {
	name string
	// Exactly one of the three is set.
	admission error                      // rendered by creditgate.WriteAdmissionRefusal
	traffic   error                      // returned by the traffic-limit repository
	policy    func() trafficlimit.Policy // a policy that refuses before Acquire
	body      string
	ctype     string
}

func refusalCases() []refusalCase {
	resetAt := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	limit := int64(100)
	scope := uint(9)
	return []refusalCase{
		{name: "billing_insufficient_credit", admission: billingRefusal("insufficient_credit", "")},
		{name: "billing_frozen", admission: billingRefusal("billing_frozen", "")},
		{name: "billing_unavailable", admission: billingRefusal("billing_unavailable", "billing peer unreachable: dial tcp 10.0.0.1:8093")},
		{name: "billing_not_safely_billable", admission: billingRefusal(billingcontract.CodeNotSafelyBillable,
			`model "acme/unpriced" has no usable price in the catalog, so the cost of this request cannot be bounded`)},
		{name: "billing_principal_provisioning", admission: billingRefusal("principal_provisioning", "")},
		{name: "usage_limit_exceeded", admission: &usagelimits.LimitExceededError{Result: &usagelimits.CheckResult{
			Allowed:           false,
			RetryAfterSeconds: 60,
			ResetAt:           &resetAt,
			Violations: []usagelimits.PolicyDecision{{
				Policy: usagelimits.Policy{
					ID: 12, ScopeKind: usagelimits.ScopeKind("organization"), ScopeID: &scope,
					WindowSeconds: 3600, LimitRequests: &limit, Enabled: true,
				},
				SubjectKey:  "organization:9",
				WouldExceed: true,
				Remaining:   usagelimits.Amount{CostUSD: decimal.Zero},
				Used:        usagelimits.Amount{Requests: 100, CostUSD: decimal.Zero},
				Reserved:    usagelimits.Amount{CostUSD: decimal.Zero},
				Limit:       usagelimits.AmountLimitView{Requests: &limit},
			}},
		}}},
		{name: "traffic_rate_limit", traffic: &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 17}},
		{name: "traffic_concurrency_limit", traffic: &trafficlimit.Refusal{Code: "concurrency_limit", RetryAfter: 2}},
		{name: "traffic_upstream_cooldown", traffic: &trafficlimit.Refusal{Code: "upstream_cooldown", RetryAfter: 60}},
		{name: "traffic_capacity_unavailable", traffic: errors.New("database down")},
		{name: "traffic_token_bound_required", policy: func() trafficlimit.Policy {
			p, _ := trafficlimit.ParsePolicy("")
			p.Organization = trafficlimit.Limit{TPM: 1000}
			return p
		}, body: "not json", ctype: "text/plain"},
	}
}

// billingRefusal builds the refusal the domain would, from the §9 table.
func billingRefusal(code, detail string) error {
	for _, r := range billingcontract.AdmissionRefusals() {
		if r.Code == code {
			return &creditgate.RefusalError{Refusal: &billingadmission.Refusal{
				HTTPStatus: r.HTTPStatus, Code: r.Code, RetryAfter: r.RetryAfter, Detail: detail,
			}}
		}
	}
	panic("no §9 row for " + code)
}

// goldenTrafficRepo is an in-memory trafficlimit.Repository whose Acquire
// answers with a scripted error.
type goldenTrafficRepo struct{ err error }

func (r goldenTrafficRepo) Acquire(context.Context, string, []trafficlimit.Bucket, int64, time.Duration) error {
	return r.err
}
func (goldenTrafficRepo) Renew(context.Context, string, time.Duration) error      { return nil }
func (goldenTrafficRepo) Release(context.Context, string) error                   { return nil }
func (goldenTrafficRepo) Cooldown(context.Context, []string, time.Duration) error { return nil }

// refusalEngine is the /v1 middleware stack the golden cases run behind, in
// the order v1_route.go mounts it.
func refusalEngine(service *trafficlimit.Service, dialects refusaldialect.Routes) (*gin.Engine, *gin.RouterGroup) {
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "key_golden",
		}})
		c.Next()
	})
	group := engine.Group("/v1")
	group.Use(refusaldialect.Middleware(dialects))
	group.Use(trafficguard.Middleware(service))
	return engine, group
}

func serveRefusal(t *testing.T, path string, tc refusalCase, dialects refusaldialect.Routes) *httptest.ResponseRecorder {
	t.Helper()
	policy, _ := trafficlimit.ParsePolicy("")
	if tc.policy != nil {
		policy = tc.policy()
	}
	service := trafficlimit.New(goldenTrafficRepo{err: tc.traffic}, policy, uuid.NewString)
	engine, group := refusalEngine(service, dialects)
	reached := false
	group.POST(strings.TrimPrefix(path, "/v1"), func(c *gin.Context) {
		reached = true
		if tc.admission == nil {
			c.Status(http.StatusOK)
			return
		}
		if !creditgate.WriteAdmissionRefusal(c, tc.admission) {
			t.Fatalf("WriteAdmissionRefusal did not render %v", tc.admission)
		}
	})
	body := tc.body
	if body == "" {
		body = `{"model":"acme/model","max_tokens":16}`
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	ctype := tc.ctype
	if ctype == "" {
		ctype = "application/json"
	}
	req.Header.Set("Content-Type", ctype)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if tc.admission == nil && reached {
		t.Fatalf("a traffic refusal reached the route handler (status %d)", rec.Code)
	}
	if rec.Code < 400 {
		t.Fatalf("case %s answered %d, want a refusal", tc.name, rec.Code)
	}
	return rec
}
