package passthrough

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/trafficguard"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

// Parse the body once.

func parseCorpus(t testing.TB) []string {
	bodies := []string{
		``, `{}`, `[]`, `null`, `x`, `{"a":1`, `{"a":1]`, `{"a":1} x`,
		`{"model":"m","prompt_cache_key":"pck","metadata":{"session_id":"meta"}}`,
		`{"prompt_cache_key":"first","prompt_cache_key":"second"}`,
		`{"prompt_cache_key":"ok","prompt_cache_key":"has space"}`,
		`{"metadata":{"session_id":"one"},"metadata":{"nothing":1}}`,
		`{"metadata":{"session_id":"one"},"prompt_cache_key":"k","metadata":{"session_id":"two"}}`,
		`{"Prompt_Cache_Key":"folded","METADATA":{"thread_id":"t-1"}}`,
		`{"prompt_cache_key":5,"metadata":"x"}`,
		`{"metadata":{"user_id":"{\"session_id\":\"inner-session\"}"}}`,
		`{"metadata":{"user_id":"user_abc_account_def_session_0b0c7a4e-2c1e-4f6e"}}`,
		`{"prompt_cache_key":"k","metadata":{"session_id":"s"},"max_tokens":` + "1e400" + `}`,
		`{"prompt_cache_key":"before-break", "x": }`,
		`{"model":"m","max_tokens":10,"stream":true,"n":2,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","max_tokens":10,"stream":true,"stream_options":{"include_usage":false}}`,
		`{"questions":{"q":{"a":1}},"model":"m"}`,
	}
	if dir := os.Getenv("TOKAMAK_SCOPE_CORPUS_DIR"); dir != "" {
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".json") {
				if raw, err := os.ReadFile(path); err == nil {
					bodies = append(bodies, string(raw))
				}
			}
			return nil
		})
	}
	return bodies
}

// The session read in the shape walk is exactly ClientSessionFromBody's.
func TestShapeWalkReadsTheSameSessionAsClientSessionFromBody(t *testing.T) {
	for _, body := range parseCorpus(t) {
		if got, want := parseBodyShape([]byte(body)).ClientSession, usagemeta.ClientSessionFromBody([]byte(body)); got != want {
			t.Errorf("%.80q: shape session %q, ClientSessionFromBody %q", body, got, want)
		}
	}
}

func FuzzShapeWalkSession(f *testing.F) {
	for _, body := range parseCorpus(f) {
		if len(body) < 64<<10 {
			f.Add([]byte(body))
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if got, want := parseBodyShape(raw).ClientSession, usagemeta.ClientSessionFromBody(raw); got != want {
			t.Fatalf("shape session %q, ClientSessionFromBody %q", got, want)
		}
	})
}

// A plan traffic-guard made on the captured body prices the rewrite Forward
// sends exactly as a fresh estimate of that rewrite would.
func TestReservationPlanPricesTheRealRewrite(t *testing.T) {
	for _, path := range []string{"/chat/completions", "/messages", "/responses", "/systemone"} {
		for _, body := range parseCorpus(t) {
			raw := []byte(body)
			for _, edit := range []struct {
				model  string
				stream bool
			}{{"upstream-model", false}, {"", true}, {"document", true}, {strings.Repeat("m", 300), true}} {
				rewritten, err := RewriteBody(raw, edit.model, edit.stream)
				if err != nil {
					continue // Forward refuses such a body before reserving
				}
				plan := trafficlimit.PlanReservation(path, raw)
				if got, want := plan.For(rewritten), trafficlimit.TokenReservationForDialect(path, rewritten); got != want {
					t.Errorf("%s %+v %.60q: plan %d, fresh %d", path, edit, body, got, want)
				}
			}
		}
	}
}

func newParseContext(body string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	middlewares.CaptureRawBody(c)
	return c
}

// The gate's ModelOf, the handler's ModelOf and Forward's shape are one parse,
// and its session is handed to usagemeta.
func TestShapeIsParsedOncePerRequest(t *testing.T) {
	body := `{"model":"acme/known","max_tokens":8,"prompt_cache_key":"conv-1"}`
	c := newParseContext(body)
	raw, _ := middlewares.RawBody(c)
	if ModelOfRequest(c, raw) != "acme/known" {
		t.Fatal("model")
	}
	first, _ := c.Get(bodyShapeKey)
	if ModelOfRequest(c, raw) != "acme/known" {
		t.Fatal("model again")
	}
	if first, second := IsJSONObjectRequest(c, raw), IsJSONObjectRequest(c, raw); !first || !second {
		t.Fatal("valid object")
	}
	if IsJSONObjectRequest(c, []byte(`[1]`)) {
		t.Fatal("another buffer must be validated on its own, not answered from the memo")
	}
	shape := shapeOf(c, raw)
	again, _ := c.Get(bodyShapeKey)
	if first != again {
		t.Fatal("the memo was rebuilt: the body was parsed twice")
	}
	if shape.MaxOutputTokens == nil || *shape.MaxOutputTokens != 8 {
		t.Fatalf("shape %+v", shape)
	}
	if s, ok := usagemeta.RememberedBodySession(c); !ok || s != "conv-1" {
		t.Fatalf("the shape's session was not handed to usagemeta: %q %v", s, ok)
	}
	if _, set := c.Get(usagemeta.ClientSessionKey); set {
		t.Fatal("the shape walk must not set ClientSessionKey: only Forward does, so attribution order is unchanged")
	}
	// A different buffer (even with equal bytes) is parsed on its own.
	other := append([]byte(nil), raw...)
	other[len(other)-3] = '2'
	if got := shapeOf(c, other).ClientSession; got != "conv-2" {
		t.Fatalf("a different buffer reused the memo: %q", got)
	}
}

// Without a traffic-guard plan the forward estimates the body it sends, as
// before (the reuse itself is pinned in trafficguard's tests).
func TestReservationForWithoutAGuardPlan(t *testing.T) {
	c := newParseContext(`{"model":"m","max_tokens":100,"messages":[]}`)
	raw, _ := middlewares.RawBody(c)
	rewritten, _ := RewriteBody(raw, "upstream", true)
	if got, want := trafficguard.ReservationFor(c, "/chat/completions", raw, rewritten), trafficlimit.TokenReservationForDialect("/chat/completions", rewritten); got != want {
		t.Fatalf("ReservationFor = %d, want %d", got, want)
	}
}
