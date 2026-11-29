package v1

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"tokamak/contract"
)

// The unknown-model flood: one authenticated client asking
// again and again for a model the catalog does not carry. This measures core's
// per-request cost of answering it through the real /v1 admission chain and
// the real dialect handler, at a small body and at the body sizes a coding
// agent sends, so the cost that scales with the body (the read, json.Valid and
// the shape parse) is visible:
//
//	go test -run '^$' -bench BenchmarkUnknownModelFlood -benchmem ./internal/bootstrap/httpserver/routes/v1/
func BenchmarkUnknownModelFlood(b *testing.B) {
	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	defer zerolog.SetGlobalLevel(zerolog.TraceLevel)
	for _, size := range []int{0, 50 << 10, 118 << 10} {
		body := goldenCases[0].body
		if size > 0 {
			body = strings.Replace(hotPathChatBody(size), `"model":"acme/known"`, `"model":"ghost/model"`, 1)
		}
		b.Run(fmt.Sprintf("body=%dKiB", len(body)>>10), func(b *testing.B) {
			s := newGoldenStack(b, true, defaultPolicy(b), contract.PrincipalAPIKey)
			// Warm: the first miss reads the catalog and renders the 404.
			if rec := s.post("/v1/chat/completions", "application/json", body); rec.Code != http.StatusNotFound {
				b.Fatalf("warm-up answered %d", rec.Code)
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				s.engine.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					b.Fatalf("status %d", rec.Code)
				}
			}
		})
	}
}
