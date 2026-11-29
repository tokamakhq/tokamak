package trafficguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"tokamak/contract"
	"tokamak/core/internal/domain/trafficlimit"
)

type repository struct {
	buckets            []trafficlimit.Bucket
	acquired, released int
	err                error
	// onAcquire observes the token reservation the middleware computed, which
	// is otherwise invisible from the HTTP outcome.
	onAcquire func(tokens int64)
}

func (r *repository) Acquire(_ context.Context, _ string, b []trafficlimit.Bucket, tokens int64, _ time.Duration) error {
	r.acquired++
	r.buckets = b
	if r.onAcquire != nil {
		r.onAcquire(tokens)
	}
	return r.err
}
func (r *repository) Renew(context.Context, string, time.Duration) error      { return nil }
func (r *repository) Release(context.Context, string) error                   { r.released++; return nil }
func (r *repository) Cooldown(context.Context, []string, time.Duration) error { return nil }

func TestEveryGenerationUsesVerifiedSharedScopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/images/edits", "/v1/systemone"} {
		repo := &repository{}
		policy, _ := trafficlimit.ParsePolicy("")
		service := trafficlimit.New(repo, policy, uuid.NewString)
		router := gin.New()
		router.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, TeamID: 3, APIKeyID: "verified-key", Type: contract.PrincipalAPIKey}})
		}, Middleware(service))
		router.POST(path, func(c *gin.Context) { c.Status(200) })
		router.GET("/v1/models", func(c *gin.Context) { c.Status(200) })
		request := httptest.NewRequest("POST", path, strings.NewReader(`{}`))
		request.Header.Set("X-Tokamak-Team-ID", "999")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, request)
		if rec.Code != 200 || repo.acquired != 1 || repo.released != 1 {
			t.Fatalf("%s: %d acquired=%d released=%d", path, rec.Code, repo.acquired, repo.released)
		}
		keys := map[string]bool{}
		for _, b := range repo.buckets {
			keys[b.Key] = true
		}
		for _, want := range []string{"organization:9", "user:9:7", "team:9:3", "key:verified-key"} {
			if !keys[want] {
				t.Fatalf("missing verified scope %s: %v", want, keys)
			}
		}
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/models", nil))
		if repo.acquired != 1 {
			t.Fatal("model list consumed generation capacity")
		}
	}
}
func TestRefusalsNeverReachBillingOrProvider(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{{&trafficlimit.Refusal{Code: "concurrency_limit", RetryAfter: 2}, 429}, {errors.New("database down"), 503}} {
		repo := &repository{err: tc.err}
		policy, _ := trafficlimit.ParsePolicy("")
		router := gin.New()
		router.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9}})
		}, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
		reached := false
		router.POST("/v1/responses", func(c *gin.Context) { reached = true; c.Status(200) })
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`)))
		if reached || rec.Code != tc.status || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("refusal reached=%v status=%d", reached, rec.Code)
		}
	}
}

// newGuard wires the middleware over a policy, returning the router and the
// repository so a test can assert both the HTTP outcome and what reached
// admission.
func newGuard(t *testing.T, policy trafficlimit.Policy) (*gin.Engine, *repository) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := &repository{}
	service := trafficlimit.New(repo, policy, uuid.NewString)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey}})
	}, Middleware(service))
	router.POST("/v1/images/edits", func(c *gin.Context) { c.Status(200) })
	return router, repo
}

func multipart(t *testing.T) *http.Request {
	t.Helper()
	request := httptest.NewRequest("POST", "/v1/images/edits", strings.NewReader("--x--\r\n"))
	request.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	return request
}

// TestTheRateSwitchReachesTheMiddlewareRefusal is the regression for the leak
// where the middleware decided needsTokens from the limit alone
// and refused a non-JSON body BEFORE Acquire was ever reached, so a multipart
// image edit still got traffic_token_bound_required while disable_rate was on.
func TestTheRateSwitchReachesTheMiddlewareRefusal(t *testing.T) {
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 1000}

	t.Run("enforced", func(t *testing.T) {
		router, repo := newGuard(t, policy)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, multipart(t))
		if recorder.Code == 200 {
			t.Fatal("an unbounded multipart request was admitted while the rate limit was enforced")
		}
		if repo.acquired != 0 {
			t.Fatal("the middleware refused after reaching admission, not before")
		}
	})

	t.Run("switched off", func(t *testing.T) {
		relaxed := policy
		relaxed.Enforce.DisableRate = true
		router, repo := newGuard(t, relaxed)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, multipart(t))
		if recorder.Code != 200 {
			t.Fatalf("rate enforcement is off but the middleware still refused: %d %s", recorder.Code, recorder.Body.String())
		}
		if repo.acquired != 1 {
			t.Fatalf("admission was reached %d times, want 1", repo.acquired)
		}
	})
}

// TestTheRateSwitchDoesNotStopTokenCounting pins the invariant the switches
// claim: suppress the refusal, never the accounting. A JSON body still has its
// reservation computed and handed to Acquire while the switch is off, so the
// minute window keeps telling the truth and re-enabling resumes against real
// numbers rather than a blind spot.
func TestTheRateSwitchDoesNotStopTokenCounting(t *testing.T) {
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 1_000_000}
	policy.Enforce.DisableRate = true

	repo := &repository{}
	service := trafficlimit.New(repo, policy, uuid.NewString)
	var reserved int64 = -1
	repo.onAcquire = func(tokens int64) { reserved = tokens }

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey}})
	}, Middleware(service))
	router.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(200) })

	// max_tokens is what makes the request BOUNDABLE. Without it
	// TokenReservation returns -1 and the request is unbounded by nature, not
	// by the switch — which is the documented exception, not this case.
	body := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"a reasonably long prompt to reserve against"}]}`
	request := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != 200 {
		t.Fatalf("admitted request was refused: %d %s", recorder.Code, recorder.Body.String())
	}
	if reserved <= 0 {
		t.Fatalf("reserved %d tokens with the rate switch off; the window would record nothing", reserved)
	}
}

// TestAnUnboundableRequestIsTheDocumentedGap pins the one place the switches'
// invariant does not hold, so it stays a known exception rather than becoming
// a surprise. A body TokenReservation cannot bound is admitted with a zero
// reservation while the rate switch is off; with the switch on it is refused.
func TestAnUnboundableRequestIsTheDocumentedGap(t *testing.T) {
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 1_000_000}
	policy.Enforce.DisableRate = true

	repo := &repository{}
	var reserved int64 = -99
	repo.onAcquire = func(tokens int64) { reserved = tokens }
	service := trafficlimit.New(repo, policy, uuid.NewString)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey}})
	}, Middleware(service))
	router.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(200) })

	// No max_tokens: nothing to reserve against.
	request := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != 200 {
		t.Fatalf("rate enforcement is off but an unboundable request was refused: %d", recorder.Code)
	}
	if reserved != 0 {
		t.Fatalf("reserved %d, want 0 — the gap is zero tokens, not a guess", reserved)
	}
	// The request itself is still counted exactly; only the token figure is short.
	if repo.acquired != 1 {
		t.Fatalf("acquired %d, want 1 — the request count must stay exact", repo.acquired)
	}
}

// TestSystemOneIsBoundedUnderATokenPolicy pins the new dialect where the
// zero-TPM default cannot: a System One body declares no max_tokens, so with
// the generic estimator every request would be refused 422 once an operator
// sets a TPM. The dialect's own estimator bounds it from the questions the
// caller sent, and a body without questions is still refused.
func TestSystemOneIsBoundedUnderATokenPolicy(t *testing.T) {
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 10_000}

	newSystemOneGuard := func() (*gin.Engine, *repository, *int64) {
		gin.SetMode(gin.TestMode)
		repo := &repository{}
		reserved := int64(-99)
		repo.onAcquire = func(tokens int64) { reserved = tokens }
		router := gin.New()
		router.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey}})
		}, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
		router.POST("/v1/systemone", func(c *gin.Context) { c.Status(200) })
		return router, repo, &reserved
	}
	post := func(body string) *http.Request {
		request := httptest.NewRequest("POST", "/v1/systemone", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		return request
	}

	t.Run("a real evaluation is admitted with a positive reservation", func(t *testing.T) {
		router, repo, reserved := newSystemOneGuard()
		body := `{"model":"jev/jev-latest","state":"Help! My payouts have been failing for 3 days.","questions":{"is_urgent":{"type":"noul","instructions":"Does this convey urgency?"},"frustration":{"type":"score","instructions":"How frustrated?","criteria":["Calm","Frustrated","Very angry"]}}}`
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, post(body))
		if recorder.Code != 200 {
			t.Fatalf("a bounded System One request was refused under a TPM policy: %d %s", recorder.Code, recorder.Body.String())
		}
		if repo.acquired != 1 || *reserved <= int64(len(body)) {
			t.Fatalf("acquired=%d reserved=%d; want one admission reserving more than the %d body bytes", repo.acquired, *reserved, len(body))
		}
	})

	t.Run("a body with no questions is still refused", func(t *testing.T) {
		router, repo, _ := newSystemOneGuard()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, post(`{"model":"jev/jev-latest","state":"x"}`))
		if recorder.Code != 422 || repo.acquired != 0 {
			t.Fatalf("want 422 before admission, got %d acquired=%d", recorder.Code, repo.acquired)
		}
	})
}

// An Images API edit is OpenAI's multipart form: under a TPM policy it is
// bounded from its own fields with the Content-Type boundary (text bytes plus
// n × the per-image allowance), never refused as unbounded and never read
// from the body's first line.
func TestImageEditsAreBoundedUnderATokenPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	policy, _ := trafficlimit.ParsePolicy("")
	policy.Organization = trafficlimit.Limit{TPM: 100_000}
	repo := &repository{}
	reserved := int64(-99)
	repo.onAcquire = func(tokens int64) { reserved = tokens }
	router := gin.New()
	router.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey}})
	}, Middleware(trafficlimit.New(repo, policy, uuid.NewString)))
	router.POST("/v1/images/edits", func(c *gin.Context) { c.Status(200) })

	body := "--decoy\r\n" + // a preamble line that is not the boundary
		"--frame\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nopenai/gpt-image-2\r\n" +
		"--frame\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nreplace the sky\r\n" +
		"--frame\r\nContent-Disposition: form-data; name=\"n\"\r\n\r\n2\r\n" +
		"--frame\r\nContent-Disposition: form-data; name=\"quality\"\r\n\r\nlow\r\n" +
		"--frame\r\nContent-Disposition: form-data; name=\"image[]\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\n" + strings.Repeat("\xff", 5000) + "\r\n" +
		"--frame--\r\n"
	request := httptest.NewRequest("POST", "/v1/images/edits", strings.NewReader(body))
	request.Header.Set("Content-Type", "multipart/form-data; boundary=frame")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("a bounded image edit was refused under a TPM policy: %d %s", recorder.Code, recorder.Body.String())
	}
	want := int64(len("openai/gpt-image-2")+len("replace the sky")+len("2")+len("low")) + 2*trafficlimit.ImageOutputTokens("low")
	if repo.acquired != 1 || reserved != want {
		t.Fatalf("acquired=%d reserved=%d want %d (text fields + 2 low-quality images; the image bytes are not tokens)", repo.acquired, reserved, want)
	}
}
