package modelgate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/trafficguard"
	middlewares "tokamak/core/internal/middleware"
)

type fakeResolver struct {
	known map[string]bool
	err   error
	calls []string
}

func (r *fakeResolver) ModelResolvable(ctx context.Context, model string, includeInactive bool) (bool, error) {
	r.calls = append(r.calls, model)
	if r.err != nil {
		return false, r.err
	}
	return r.known[model], nil
}

type fakeKeys struct{ hasKeys map[uint]bool }

func (k fakeKeys) OrgHasNoKeys(_ context.Context, orgID uint) bool { return !k.hasKeys[orgID] }

type outcome struct {
	exempt  bool
	memo    bool
	rawBody string
}

func run(t *testing.T, g *Gate, path, body string, withOrg bool, principal contract.PrincipalType) outcome {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var got outcome
	r := gin.New()
	r.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 9, Type: principal}})
		if withOrg {
			c.Set("organization_id", uint(9))
		}
	}, g.Middleware())
	r.POST(path, func(c *gin.Context) {
		got.exempt = trafficguard.ExemptedAsUnknownModel(c)
		// A memo exists when the gate resolved: a write to it reads back.
		domainmodel.MemoizeResolution(c.Request.Context(), "__probe__", false, domainmodel.Resolution{})
		_, got.memo = domainmodel.MemoizedResolution(c.Request.Context(), "__probe__", false)
		raw, _ := middlewares.RawBody(c)
		got.rawBody = string(raw)
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("gate wrote a response: %d %s", rec.Code, rec.Body.String())
	}
	return got
}

func TestUnknownModelIsExemptedAndKnownIsNot(t *testing.T) {
	res := &fakeResolver{known: map[string]bool{"acme/known": true}}
	g := New(res, fakeKeys{}, DefaultDialects()...)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/systemone"} {
		if got := run(t, g, path, `{"model":"ghost/unknown","messages":[]}`, true, contract.PrincipalAPIKey); !got.exempt || !got.memo {
			t.Fatalf("%s: unknown model not exempted: %+v", path, got)
		}
		got := run(t, g, path, `{"model":" acme/known ","max_tokens":5}`, true, contract.PrincipalUser)
		if got.exempt || !got.memo {
			t.Fatalf("%s: known model exempted, or no memo for the handler: %+v", path, got)
		}
		// The body is captured once and replayed unchanged.
		if got.rawBody != `{"model":" acme/known ","max_tokens":5}` {
			t.Fatalf("%s: body changed: %q", path, got.rawBody)
		}
	}
}

func TestDialectLookupsMatchTheHandlers(t *testing.T) {
	res := &fakeResolver{known: map[string]bool{"anthropic/x-model": true, "jev/jev-latest": true}}
	g := New(res, fakeKeys{}, DefaultDialects()...)

	// Messages retries a bare Claude id as anthropic/…, but a Claude id is
	// also one the handler may discover: never exempted.
	for _, id := range []string{"claude-nope", "anthropic/claude-nope"} {
		res.calls = nil
		got := run(t, g, "/v1/messages", `{"model":"`+id+`"}`, true, contract.PrincipalUser)
		if got.exempt {
			t.Fatalf("%s: a Claude id the messages handler may still discover was exempted", id)
		}
		// No memo either: the handler's post-refresh lookup must see the
		// rows the refresh wrote, not a miss remembered from the gate.
		if got.memo || len(res.calls) != 0 {
			t.Fatalf("%s: the gate resolved (%v) or memoized (%v) a discoverable id", id, res.calls, got.memo)
		}
	}
	res.calls = nil
	run(t, g, "/v1/messages", `{"model":"x-model"}`, true, contract.PrincipalUser)
	if strings.Join(res.calls, ",") != "x-model" {
		t.Fatalf("messages lookups = %v", res.calls)
	}
	res.calls = nil
	if got := run(t, g, "/v1/systemone", `{"model":"jev-latest"}`, true, contract.PrincipalUser); got.exempt {
		t.Fatal("jev-latest resolves as jev/jev-latest")
	}
	if strings.Join(res.calls, ",") != "jev-latest,jev/jev-latest" {
		t.Fatalf("systemone lookups = %v", res.calls)
	}
	res.calls = nil
	run(t, g, "/v1/chat/completions", `{"model":"claude-nope"}`, true, contract.PrincipalUser)
	if strings.Join(res.calls, ",") != "claude-nope" {
		t.Fatalf("chat must look the id up as sent only, got %v", res.calls)
	}
}

func TestUndecidableRequestsAreLeftToTrafficGuard(t *testing.T) {
	res := &fakeResolver{known: map[string]bool{}}
	keys := fakeKeys{hasKeys: map[uint]bool{9: true}}
	cases := map[string]struct {
		gate    *Gate
		path    string
		body    string
		withOrg bool
	}{
		"not json":                   {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `model=ghost`, true},
		"json array":                 {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `[{"model":"ghost"}]`, true},
		"no model":                   {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `{"messages":[]}`, true},
		"model not a string":         {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `{"model":42}`, true},
		"tokamak/auto":               {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `{"model":"tokamak/auto"}`, true},
		"org holds its own keys":     {New(res, keys, DefaultDialects()...), "/v1/responses", `{"model":"ghost"}`, true},
		"no organization on request": {New(res, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `{"model":"ghost"}`, false},
		"lookup failed":              {New(&fakeResolver{err: errors.New("db down")}, fakeKeys{}, DefaultDialects()...), "/v1/chat/completions", `{"model":"ghost"}`, true},
		"route not gated":            {New(res, fakeKeys{}, DefaultDialects()...), "/v1/media", `{"model":"ghost"}`, true},
		"images edits are multipart": {New(res, fakeKeys{}, DefaultDialects()...), "/v1/images/edits", "--x\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nghost\r\n--x--\r\n", true},
		"nil gate":                   {nil, "/v1/chat/completions", `{"model":"ghost"}`, true},
	}
	for name, tc := range cases {
		if got := run(t, tc.gate, tc.path, tc.body, tc.withOrg, contract.PrincipalUser); got.exempt {
			t.Fatalf("%s: exempted", name)
		}
	}
	// System One has no org keys, so an org with keys does not matter there.
	if got := run(t, New(res, keys, DefaultDialects()...), "/v1/systemone", `{"model":"ghost"}`, true, contract.PrincipalUser); !got.exempt {
		t.Fatal("systemone never uses org keys; the unknown model should be exempted")
	}
	// Nor do images: an unknown image model is answered 404 without a capacity transaction.
	if got := run(t, New(res, keys, DefaultDialects()...), "/v1/images/generations", `{"model":"ghost","prompt":"x"}`, true, contract.PrincipalUser); !got.exempt {
		t.Fatal("images never use org keys; the unknown model should be exempted")
	}
	// Nor does a platform without BYOK wired.
	if got := run(t, New(res, nil, DefaultDialects()...), "/v1/chat/completions", `{"model":"ghost"}`, false, contract.PrincipalUser); !got.exempt {
		t.Fatal("without org keys wired, a platform miss is final")
	}
}

func TestNoAuthorizedPrincipalIsLeftToTrafficGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	g := New(&fakeResolver{}, fakeKeys{}, DefaultDialects()...)
	r := gin.New()
	exempt := false
	r.Use(g.Middleware())
	r.POST("/v1/chat/completions", func(c *gin.Context) { exempt = trafficguard.ExemptedAsUnknownModel(c) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"ghost"}`)))
	if exempt {
		t.Fatal("a request without a principal was exempted")
	}
}

func TestNewGateWithoutAResolverIsDisabled(t *testing.T) {
	if New(nil, fakeKeys{}) != nil || NewGate(nil, nil) != nil {
		t.Fatal("a gate without a resolver must be nil (pass-through)")
	}
}
