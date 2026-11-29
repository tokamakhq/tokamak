package trafficguard

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/core/internal/domain/trafficlimit"
	middlewares "tokamak/core/internal/middleware"
)

// The token-reservation parse traffic-guard makes is the one the passthrough
// forward uses: for the same captured buffer and the
// same estimator the plan is reused; any other buffer or estimator is
// estimated from scratch, as before.
func TestGuardPlanIsReusedByTheForward(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ route, upstream, body string }{
		{"/v1/chat/completions", "/chat/completions", `{"model":"m","max_tokens":100,"n":2,"messages":[]}`},
		{"/v1/systemone", "/systemone", `{"model":"m","questions":{"q":{"a":1}},"state":{}}`},
	} {
		var guardTokens int64
		repo := &repository{onAcquire: func(tokens int64) { guardTokens = tokens }}
		policy, _ := trafficlimit.ParsePolicy("")
		policy.Organization = trafficlimit.Limit{TPM: 1 << 30}
		router := gin.New()
		router.Use(func(c *gin.Context) {
			middlewares.CaptureRawBody(c)
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9}})
		}, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
		router.POST(tc.route, func(c *gin.Context) {
			raw, _ := middlewares.RawBody(c)
			memo, ok := c.Get(reservationKey)
			if !ok || !sameBytes(memo.(*reservationMemo).raw, raw) {
				t.Errorf("%s: traffic-guard left no plan for the captured body", tc.route)
			}
			if got := ReservationFor(c, tc.upstream, raw, raw); got != guardTokens {
				t.Errorf("%s: forward reserved %d, guard %d", tc.route, got, guardTokens)
			}
			grown := append(append([]byte(nil), raw[:len(raw)-1]...), []byte(`,"stream_options":{"include_usage":true}}`)...)
			if got, want := ReservationFor(c, tc.upstream, raw, grown), trafficlimit.TokenReservationForDialect(tc.upstream, grown); got != want {
				t.Errorf("%s: rewrite priced %d by the plan, %d fresh", tc.route, got, want)
			}
			// Another buffer, or the other estimator, is estimated afresh.
			other := append([]byte(nil), raw...)
			if got, want := ReservationFor(c, tc.upstream, other, other), trafficlimit.TokenReservationForDialect(tc.upstream, other); got != want {
				t.Errorf("%s: another buffer: %d, want %d", tc.route, got, want)
			}
			wrong := "/responses"
			if tc.upstream == "/responses" || tc.upstream == "/chat/completions" {
				wrong = "/systemone"
			}
			if got, want := ReservationFor(c, wrong, raw, raw), trafficlimit.TokenReservationForDialect(wrong, raw); got != want {
				t.Errorf("%s: other estimator %s: %d, want %d", tc.route, wrong, got, want)
			}
			c.Status(200)
		})
		req := httptest.NewRequest("POST", tc.route, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != 200 || guardTokens <= 0 {
			t.Fatalf("%s: status %d, guard tokens %d", tc.route, rec.Code, guardTokens)
		}
	}
}
