package router

import (
	"hash/fnv"
	"math"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
)

// Session-aware endpoint choice.
//
// Self-hosted upstreams (vLLM, SGLang) cache prompt prefixes per replica, and
// round-robin sent every turn of a session to a different one. A request that
// carries a session key is now placed by rendezvous (highest-random-weight)
// hashing of that key over the provider's healthy endpoints, so every turn of
// the session prefers the same replica, and adding or removing an endpoint
// moves only the sessions that endpoint owned.
//
// BOUNDED LOAD is a correctness guard, not a tuning knob: one very busy
// session must not overload its replica. Each endpoint may hold at most
// ceil(LoadFactor × (in-flight + 1) / healthy) of this process's in-flight
// forwards to the provider; a session whose preferred endpoint is at that
// bound spills to its next-ranked endpoint (Mirrokni, Thorup and Zadimoghaddam,
// "Consistent Hashing with Bounded Loads"). In-flight is counted per core
// process, so there is no shared state and no Redis on this path; round-robin
// forwards count toward it too, so the bound sees all of this process's load.

// LoadFactor is the bounded-load constant c: an endpoint may carry up to c
// times the mean in-flight load. 1.25 is the paper's usual choice.
const LoadFactor = 1.25

// inflight counts this process's forwards per (provider, endpoint URL).
type inflight struct {
	mu     sync.Mutex
	counts map[string]*int64
}

func (f *inflight) counter(providerID, url string) *int64 {
	key := providerID + "\x00" + url
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.counts == nil {
		f.counts = make(map[string]*int64)
	}
	c, ok := f.counts[key]
	if !ok {
		c = new(int64)
		f.counts[key] = c
	}
	return c
}

// score is the rendezvous weight of endpoint url for key. FNV-1a over
// key ‖ url, finalized with the splitmix64 mixer: deterministic across
// processes (every replica ranks a session's endpoints identically), unlike
// hash/maphash, whose seed is per process.
func score(key sessionrouting.Key, url string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(key[:]) // hash.Hash writes never fail
	_, _ = h.Write([]byte(url))
	x := h.Sum64()
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// loadBound is the most in-flight forwards one of n endpoints may hold when
// total are in flight across them, counting the one being placed.
func loadBound(total int64, n int) int64 {
	return int64(math.Ceil(LoadFactor * float64(total+1) / float64(n)))
}

// Pick chooses the endpoint for one forward and counts it in flight until
// release is called (exactly once; it is idempotent). A zero key keeps
// round-robin. The fallbacks match NextEndpoint: no endpoints is
// ErrNoEndpoints, one endpoint is that endpoint, and no healthy endpoint
// returns the first with ErrNoHealthyEndpoints.
func (r *RoundRobinRouter) Pick(providerID string, endpoints model.EndpointList, key sessionrouting.Key) (string, func(), error) {
	noop := func() {}
	if key.IsZero() || len(endpoints) <= 1 {
		url, err := r.NextEndpoint(providerID, endpoints)
		if err != nil || url == "" {
			return url, noop, err
		}
		return url, r.track(providerID, url), nil
	}
	healthy := endpoints.GetHealthy()
	if len(healthy) == 0 {
		return endpoints[0].URL, noop, model.ErrNoHealthyEndpoints
	}
	if len(healthy) == 1 {
		return healthy[0].URL, r.track(providerID, healthy[0].URL), nil
	}
	url, rank := r.rendezvous(providerID, healthy, key)
	log.Debug().
		Str("provider_id", providerID).
		Str("endpoint_url", url).
		Str("session_key", key.Short()).
		Int("rank", rank).
		Int("healthy_count", len(healthy)).
		Msg("selected endpoint for session")
	return url, r.track(providerID, url), nil
}

// rendezvous returns the highest-ranked endpoint for key that is under the
// load bound, and its rank (0 = the session's preferred endpoint). One always
// exists: n endpoints each at the bound would hold more than the total.
func (r *RoundRobinRouter) rendezvous(providerID string, healthy model.EndpointList, key sessionrouting.Key) (string, int) {
	type ranked struct {
		url   string
		score uint64
		load  int64
	}
	cands := make([]ranked, len(healthy))
	var total int64
	for i, ep := range healthy {
		load := atomic.LoadInt64(r.load.counter(providerID, ep.URL))
		cands[i] = ranked{url: ep.URL, score: score(key, ep.URL), load: load}
		total += load
	}
	// Insertion sort by score, descending, URL as the tie-break so equal
	// scores still rank identically everywhere. n is a handful of replicas.
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && (cands[j].score > cands[j-1].score ||
			(cands[j].score == cands[j-1].score && cands[j].url < cands[j-1].url)); j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	bound := loadBound(total, len(cands))
	for i, c := range cands {
		if c.load+1 <= bound {
			return c.url, i
		}
	}
	return cands[0].url, 0
}

func (r *RoundRobinRouter) track(providerID, url string) func() {
	c := r.load.counter(providerID, url)
	atomic.AddInt64(c, 1)
	var once sync.Once
	return func() { once.Do(func() { atomic.AddInt64(c, -1) }) }
}

// InFlight reports this process's in-flight forwards to one endpoint (tests,
// debugging).
func (r *RoundRobinRouter) InFlight(providerID, url string) int64 {
	return atomic.LoadInt64(r.load.counter(providerID, url))
}

// RankEndpoints is the order a key gives the endpoints, most preferred
// first, ignoring load (placement tests, debugging).
func RankEndpoints(key sessionrouting.Key, urls []string) []string {
	out := append([]string(nil), urls...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			a, b := score(key, out[j]), score(key, out[j-1])
			if a > b || (a == b && out[j] < out[j-1]) {
				out[j], out[j-1] = out[j-1], out[j]
				continue
			}
			break
		}
	}
	return out
}
