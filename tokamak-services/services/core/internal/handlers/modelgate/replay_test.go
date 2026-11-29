package modelgate

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	middlewares "tokamak/core/internal/middleware"
)

// replayStack mounts the gate in front of a stand-in dialect handler that
// answers an unknown model the way the real ones do (404, JSON, the model in
// the message) and counts how often it ran. X-Test-Org picks the request's
// organization; X-Test-Anonymous drops the principal.
type replayStack struct {
	engine   *gin.Engine
	handled  atomic.Int64
	extraHdr bool // the handler sets a header of its own
	plain404 bool // the handler answers 404 without noting an unknown model
}

func newReplayStack(g *Gate) *replayStack {
	gin.SetMode(gin.TestMode)
	s := &replayStack{engine: gin.New()}
	s.engine.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Anonymous") != "" {
			return
		}
		org, _ := strconv.Atoi(c.GetHeader("X-Test-Org"))
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: int64(org), Type: contract.PrincipalAPIKey, APIKeyID: "key-1",
		}})
		if org > 0 {
			c.Set("organization_id", uint(org))
		}
	}, g.Middleware())
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		s.engine.POST(path, func(c *gin.Context) {
			s.handled.Add(1)
			middlewares.CaptureRawBody(c)
			raw, _ := middlewares.RawBody(c)
			if !passthrough.IsJSONObjectRequest(c, raw) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "request body must be a JSON object"})
				return
			}
			model := strings.TrimSpace(passthrough.ModelOfRequest(c, raw))
			if s.extraHdr {
				c.Header("X-Request-Derived", model)
			}
			if !s.plain404 {
				unknownmodel.Note(c, model)
			}
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "model not found: " + model, "code": "model_not_found"}})
		})
	}
	return s
}

func (s *replayStack) post(path, body string, org int, anonymous bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if org > 0 {
		req.Header.Set("X-Test-Org", strconv.Itoa(org))
	}
	if anonymous {
		req.Header.Set("X-Test-Anonymous", "1")
	}
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

const ghostBody = `{"messages":[{"role":"user","content":"hi"}],"model":"ghost/model","max_tokens":16}`

func TestReplayAnswersARepeatByteForByteWithoutTheHandler(t *testing.T) {
	g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
	s := newReplayStack(g)
	replayedBefore := inferencemetrics.UnknownModelCount(inferencemetrics.EndpointChat, inferencemetrics.UnknownModelReplayed)
	rejectsBefore := inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound)

	first := s.post("/v1/chat/completions", ghostBody, 9, false)
	if first.Code != http.StatusNotFound || s.handled.Load() != 1 || g.rejects.len() != 1 {
		t.Fatalf("first request: %d, handler ran %d times, %d records", first.Code, s.handled.Load(), g.rejects.len())
	}
	for i := 0; i < 5; i++ {
		got := s.post("/v1/chat/completions", ghostBody, 9, false)
		if got.Code != first.Code || got.Body.String() != first.Body.String() {
			t.Fatalf("replay %d: %d %s, want %d %s", i, got.Code, got.Body.String(), first.Code, first.Body.String())
		}
		if fmt.Sprint(got.Header()) != fmt.Sprint(first.Header()) {
			t.Fatalf("replay %d headers %v, want %v", i, got.Header(), first.Header())
		}
	}
	if s.handled.Load() != 1 {
		t.Fatalf("the handler ran %d times; repeats must be replayed by the gate", s.handled.Load())
	}
	if d := inferencemetrics.UnknownModelCount(inferencemetrics.EndpointChat, inferencemetrics.UnknownModelReplayed) - replayedBefore; d != 5 {
		t.Fatalf("replayed counter moved by %v, want 5", d)
	}
	// Every unknown-model 404 stays on the existing reject series.
	if d := inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound) - rejectsBefore; d != 6 {
		t.Fatalf("reject_total{model,model_not_found} moved by %v, want 6", d)
	}
	// Same model, padded and in another field order: the same record.
	if got := s.post("/v1/chat/completions", `{"model":"  ghost/model ","stream":true}`, 9, false); got.Body.String() != first.Body.String() || s.handled.Load() != 1 {
		t.Fatalf("padded repeat: %s (handler ran %d)", got.Body.String(), s.handled.Load())
	}
}

func TestReplayIsScopedToTheOrganizationRouteAndPrincipal(t *testing.T) {
	g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
	s := newReplayStack(g)
	s.post("/v1/chat/completions", ghostBody, 9, false)

	s.post("/v1/chat/completions", ghostBody, 10, false) // another organization
	if s.handled.Load() != 2 {
		t.Fatal("organization 10 was answered from organization 9's record")
	}
	s.post("/v1/responses", ghostBody, 9, false) // another route
	if s.handled.Load() != 3 {
		t.Fatal("/v1/responses was answered from /v1/chat/completions' record")
	}
	s.post("/v1/chat/completions", ghostBody, 0, false) // no organization
	if s.handled.Load() != 4 {
		t.Fatal("a request without an organization was replayed")
	}
	s.post("/v1/chat/completions", ghostBody, 9, true) // unauthenticated
	if s.handled.Load() != 5 {
		t.Fatal("an unauthenticated request was replayed")
	}
	s.post("/v1/chat/completions", strings.Replace(ghostBody, "ghost/model", "other/ghost", 1), 9, false)
	if s.handled.Load() != 6 {
		t.Fatal("another model was replayed")
	}
}

func TestReplayNeverOutlivesTheDecision(t *testing.T) {
	t.Run("the model becomes servable", func(t *testing.T) {
		res := &fakeResolver{known: map[string]bool{}}
		g := New(res, fakeKeys{}, DefaultDialects()...)
		s := newReplayStack(g)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		res.known["ghost/model"] = true
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 2 || g.rejects.len() != 0 {
			t.Fatalf("a now-servable model was replayed (handler %d, records %d)", s.handled.Load(), g.rejects.len())
		}
	})
	t.Run("the organization adds its own key", func(t *testing.T) {
		keys := fakeKeys{hasKeys: map[uint]bool{}}
		g := New(&fakeResolver{known: map[string]bool{}}, keys, DefaultDialects()...)
		s := newReplayStack(g)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		keys.hasKeys[9] = true
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 2 || g.rejects.len() != 0 {
			t.Fatalf("an organization with its own keys was replayed (handler %d, records %d)", s.handled.Load(), g.rejects.len())
		}
	})
	t.Run("the catalog changes", func(t *testing.T) {
		g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
		s := newReplayStack(g)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		domainmodel.NoteCatalogWrite()
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 2 {
			t.Fatal("a record from before a catalog write was replayed")
		}
	})
	t.Run("the TTL ends", func(t *testing.T) {
		now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
		g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
		g.rejects = newRejectCache(30*time.Second, func() time.Time { return now })
		s := newReplayStack(g)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		now = now.Add(29 * time.Second)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 1 {
			t.Fatal("a live record was not replayed")
		}
		now = now.Add(time.Second)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 2 {
			t.Fatal("an expired record was replayed")
		}
	})
	t.Run("a resolution failure falls back to the full path", func(t *testing.T) {
		res := &fakeResolver{known: map[string]bool{}}
		g := New(res, fakeKeys{}, DefaultDialects()...)
		s := newReplayStack(g)
		s.post("/v1/chat/completions", ghostBody, 9, false)
		res.err = fmt.Errorf("db down")
		s.post("/v1/chat/completions", ghostBody, 9, false)
		if s.handled.Load() != 2 {
			t.Fatal("a replay was made on a failed resolution")
		}
	})
}

func TestReplayRecordsOnlyAPlainUnknownModel404(t *testing.T) {
	g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
	s := newReplayStack(g)
	s.extraHdr = true
	s.post("/v1/chat/completions", ghostBody, 9, false)
	if g.rejects.len() != 0 {
		t.Fatal("a 404 carrying a header of the handler's own was recorded")
	}
	s.extraHdr, s.plain404 = false, true
	s.post("/v1/chat/completions", ghostBody, 9, false)
	if g.rejects.len() != 0 {
		t.Fatal("a 404 that is not an unknown-model answer was recorded")
	}
}

func TestReplayCanBeTurnedOffAndIsBounded(t *testing.T) {
	g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...).WithRejectTTL(0)
	s := newReplayStack(g)
	s.post("/v1/chat/completions", ghostBody, 9, false)
	s.post("/v1/chat/completions", ghostBody, 9, false)
	if s.handled.Load() != 2 || g.rejects != nil {
		t.Fatal("UNKNOWN_MODEL_REJECT_TTL=0 must turn the replay off")
	}

	g = New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
	for i := 0; i < rejectMaxEntries*2; i++ {
		g.rejects.put("/v1/chat/completions", uint(i%7+1), fmt.Sprintf("ghost-%d", i), &rejectEntry{status: 404, body: []byte("{}"), version: domainmodel.CatalogVersion()})
		if n := g.rejects.len(); n > rejectMaxEntries {
			t.Fatalf("%d records past the bound of %d", n, rejectMaxEntries)
		}
	}
	g.rejects.put("/v1/chat/completions", 1, strings.Repeat("m", rejectMaxModelBytes+1), &rejectEntry{status: 404, version: domainmodel.CatalogVersion()})
	if _, ok := g.rejects.get("/v1/chat/completions", 1, strings.Repeat("m", rejectMaxModelBytes+1)); ok {
		t.Fatal("an oversized model id was recorded")
	}
}

// The documented difference: once a model is recorded for an organization, a
// body malformed inside another member is answered with that 404 rather than
// the handler's 400. Both are refusals and nothing is forwarded.
func TestReplayAnswersAMalformedBodyNamingARecordedModelWith404(t *testing.T) {
	g := New(&fakeResolver{known: map[string]bool{}}, fakeKeys{}, DefaultDialects()...)
	s := newReplayStack(g)
	malformed := `{"model":"ghost/model","messages":[tru]}`
	if got := s.post("/v1/chat/completions", malformed, 9, false); got.Code != http.StatusBadRequest {
		t.Fatalf("before any record: %d, want the handler's 400", got.Code)
	}
	s.post("/v1/chat/completions", ghostBody, 9, false)
	if got := s.post("/v1/chat/completions", malformed, 9, false); got.Code != http.StatusNotFound {
		t.Fatalf("after the record: %d, want the replayed 404", got.Code)
	}
	// A body whose top level cannot be read is never replayed.
	if got := s.post("/v1/chat/completions", `{"model":"ghost/model"`, 9, false); got.Code != http.StatusBadRequest {
		t.Fatalf("truncated body: %d, want the handler's 400", got.Code)
	}
}
