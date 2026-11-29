package v1

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"tokamak/contract"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

// The unknown-model replay against the REAL dialect
// handlers behind the real /v1 admission chain: a repeat is answered by the
// model gate with the handler's own 404, byte for byte and header for header,
// without the user load and without the handler; and it stops the moment the
// catalog carries the model.
func TestUnknownModelRepeatIsReplayedByteForByte(t *testing.T) {
	for _, tc := range goldenCases {
		s := newGoldenStack(t, true, defaultPolicy(t), contract.PrincipalAPIKey)
		first := s.post(tc.path, "application/json", tc.body)
		if first.Code != http.StatusNotFound || strings.TrimSpace(first.Body.String()) != tc.want {
			t.Fatalf("%s: first answer %d %s", tc.path, first.Code, first.Body.String())
		}
		loads := s.userLoads.Load()
		if loads != 1 {
			t.Fatalf("%s: the first request ran %d user loads, want 1", tc.path, loads)
		}
		endpoint := inferencemetrics.EndpointFamily(tc.path)
		replayed := inferencemetrics.UnknownModelCount(endpoint, inferencemetrics.UnknownModelReplayed)

		for i := 0; i < 3; i++ {
			got := s.post(tc.path, "application/json", tc.body)
			if got.Code != first.Code || got.Body.String() != first.Body.String() {
				t.Fatalf("%s: replay %d answered %d %s, want %d %s", tc.path, i, got.Code, got.Body.String(), first.Code, first.Body.String())
			}
			if fmt.Sprint(got.Header()) != fmt.Sprint(first.Header()) {
				t.Fatalf("%s: replay headers %v, want %v", tc.path, got.Header(), first.Header())
			}
		}
		if s.userLoads.Load() != loads {
			t.Fatalf("%s: repeats ran %d user loads; a replay answers before the user load", tc.path, s.userLoads.Load()-loads)
		}
		if d := inferencemetrics.UnknownModelCount(endpoint, inferencemetrics.UnknownModelReplayed) - replayed; d != 3 {
			t.Fatalf("%s: replayed counter moved by %v, want 3", tc.path, d)
		}
		if s.store.transactions() != 0 {
			t.Fatalf("%s: %d capacity transactions", tc.path, s.store.transactions())
		}

		// The model appears in the catalog: the next request is no longer
		// refused. The store refuses it with 429, so it never needs an upstream.
		s.catalog.mu.Lock()
		s.catalog.rows = append(s.catalog.rows, &domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "ghost/model", ProviderOriginalModelID: "ghost", Active: true})
		s.catalog.mu.Unlock()
		domainmodel.NoteCatalogWrite()
		s.store.err = &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 3}
		if got := s.post(tc.path, "application/json", tc.body); got.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: a model added to the catalog answered %d %s, want traffic-guard's 429", tc.path, got.Code, got.Body.String())
		}
	}
}
