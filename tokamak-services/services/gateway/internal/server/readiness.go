package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// errDraining is the readiness failure during graceful shutdown. It is
// distinct from a peer failure so an operator reading the probe body can
// tell "this pod is going away" from "a dependency is down".
var errDraining = errors.New("gateway is draining")

// readinessCheck gates /readyz on every peer whose loss makes this instance
// useless.
//
// It used to check core alone. Auth sits on the critical path of EVERY
// authenticated request — identity resolution and the authorization call
// both go there — so an auth outage left the gateway reporting ready,
// staying in the load-balancer rotation, and answering the entire API with
// 502s. Liveness deliberately still ignores peers: a gateway that cannot
// reach auth should be taken out of rotation, not restarted.
//
// Billing is excluded by default and that exclusion is load-bearing: its
// routes are mounted only when TOKAMAK_BILLING_URL is set, and a billing
// outage must degrade one route family rather than remove the whole public
// API from service.
func readinessCheck(cfg Config) (func(context.Context) error, error) {
	peers := map[string]string{
		"core":    cfg.CoreURL,
		"auth":    cfg.AuthURL,
		"billing": cfg.BillingURL,
	}
	selected := make(map[string]string, len(cfg.ReadyzPeers))
	for _, raw := range cfg.ReadyzPeers {
		name := strings.ToLower(strings.TrimSpace(raw))
		url, known := peers[name]
		if !known {
			// A name nobody recognizes is a typo, and silently dropping it
			// disables exactly the check it was asking for: with
			// GATEWAY_READYZ_PEERS=authz the selection is empty and /readyz
			// answers 200 unconditionally forever. Refusing to boot surfaces
			// the typo at deploy time instead of during the outage it was
			// supposed to catch.
			return nil, fmt.Errorf("GATEWAY_READYZ_PEERS: unknown peer %q (valid: core, auth, billing)", raw)
		}
		if strings.TrimSpace(url) == "" {
			// Known peer, no URL configured. Unlike a typo this is a
			// legitimate deployment shape — a chart that always lists
			// billing and clears its URL per environment — so it warns
			// rather than failing boot.
			log.Warn().Str("peer", name).
				Msg("readiness peer requested but its URL is not configured; skipping")
			continue
		}
		selected[name] = strings.TrimSpace(url)
	}
	if len(selected) == 0 {
		log.Warn().Msg("readiness has no configured peers; /readyz reflects only this process")
	}

	timeout := cfg.ReadyzPeerTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	// Probe order is fixed so the peer a failure NAMES is reproducible. Map
	// iteration is randomized, so with two peers down the probe blamed a
	// different one on each scrape and the reported cause changed under an
	// operator mid-incident.
	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)

	probe := func(ctx context.Context) error {
		// Peers are probed CONCURRENTLY because they share the caller's
		// deadline. MountHealth hands the whole check one two-second context,
		// so probing in sequence spent the budget cumulatively: two peers
		// that each answer in 1.1s — both inside their own two-second peer
		// timeout — made /readyz report 503 because the second probe
		// inherited the nearly-exhausted parent. The gateway then took itself
		// out of rotation over the arithmetic of its own health check.
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			go func(i int, url string) {
				defer wg.Done()
				peerCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				errs[i] = peerReady(peerCtx, url)
			}(i, selected[name])
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				return fmt.Errorf("peer %s not ready: %w", names[i], err)
			}
		}
		return nil
	}

	gate := &readinessGate{ttl: readyzCacheTTL, probe: probe, now: time.Now}
	return func(ctx context.Context) error {
		// Draining is answered from this process's own state and is never
		// cached: a pod that has begun shutting down must leave the rotation
		// on the very next probe, not up to a TTL later.
		if draining.Load() {
			return errDraining
		}
		return gate.check(ctx)
	}, nil
}

// readyzCacheTTL bounds how often a readiness verdict is recomputed.
//
// /readyz is PUBLIC and, as an orchestrator probe, exempt from the IP gate,
// the concurrency ceiling and the rate limiter — all three deliberately, so a
// saturated gateway cannot fail its own healthcheck and get itself killed.
// That exemption used to make it the one unauthenticated endpoint with an
// unbounded fan-out: every GET launched a fresh probe into core AND auth, so
// anyone could turn a flood of a cheap public request into a flood against
// the dependency every authenticated request needs. Load shedding protects
// the gateway and the health path routes around it; the health path has to
// bound itself.
//
// One second is short enough that a real state change is visible well inside
// any orchestrator's probe interval, and long enough that a million requests
// per second still cost each peer one probe per second.
const readyzCacheTTL = time.Second

// readinessGate caches the verdict for readyzCacheTTL and coalesces the
// concurrent probes that miss it, so N simultaneous callers cost one fan-out
// rather than N.
type readinessGate struct {
	ttl   time.Duration
	probe func(context.Context) error
	now   func() time.Time

	mu       sync.Mutex
	at       time.Time
	err      error
	fresh    bool
	inflight *readinessProbe
}

// readinessProbe is one in-flight fan-out and the result its followers wait
// for. The result travels on the probe rather than through the cache so a
// verdict that must not be cached can still be answered to the callers that
// were waiting for it.
type readinessProbe struct {
	done chan struct{}
	err  error
}

func (g *readinessGate) check(ctx context.Context) error {
	g.mu.Lock()
	if g.fresh && g.now().Sub(g.at) < g.ttl {
		err := g.err
		g.mu.Unlock()
		return err
	}
	if running := g.inflight; running != nil {
		g.mu.Unlock()
		select {
		case <-running.done:
			return running.err
		case <-ctx.Done():
			// This caller's own deadline, not the probe's. Waiting past it
			// would hold a connection the prober has already given up on.
			return ctx.Err()
		}
	}
	running := &readinessProbe{done: make(chan struct{})}
	g.inflight = running
	g.mu.Unlock()

	running.err = g.probe(ctx)

	g.mu.Lock()
	// A verdict reached because THIS caller's context expired describes the
	// caller, not the peers, and must not be served to anyone else for a
	// second. Followers still get it — they were waiting on this probe — but
	// the next arrival re-probes.
	if ctx.Err() == nil {
		g.err, g.at, g.fresh = running.err, g.now(), true
	}
	g.inflight = nil
	g.mu.Unlock()
	close(running.done)
	return running.err
}

// peerReady probes a peer's /readyz, not its /healthz.
//
// The distinction is the whole point of the check. MountHealth makes
// /healthz unconditional — it answers 200 whenever the process is running —
// so probing it proves only that the peer is reachable. Auth's /readyz is
// where it pings its database. An auth database outage therefore left the
// gateway reporting ready, staying in rotation and answering every
// authenticated request with a 502, which is the exact failure this readiness
// check exists to prevent; probing /healthz would have caught only the
// narrower case of auth being entirely gone.
//
// This is deliberately gateway-local rather than a change to
// serviceruntime.PeerReady: that helper is shared, and other callers depend
// on its liveness semantics.
//
// The trade-off is a readiness cascade — a peer that reports itself unready
// makes the gateway unready too. That is correct for core and auth, because
// a gateway that cannot reach them cannot serve, and it is why billing is
// not in the default peer set.
func peerReady(ctx context.Context, baseURL string) error {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return errors.New("peer URL not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := readinessClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("peer returned status %d", resp.StatusCode)
	}
	return nil
}

// readinessClient is pooled so a probe on every scrape interval does not
// open a fresh connection each time. The per-probe deadline comes from the
// caller's context.
var readinessClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	},
}
