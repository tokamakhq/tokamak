package serviceauth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// SnapshotRevocation is a strict RevocationChecker backed by a durable store
// the owning service already has, kept in memory and refreshed on a timer.
//
// # Why a snapshot and not a lookup per request
//
// The obvious shape — query the store for each presented jti, cache the answer
// — does nothing here, because the gateway mints a NEW token with a NEW jti for
// every request. A per-jti cache would never hit, so that shape is one database
// round trip added to the authentication path of every inbound call.
//
// The revocation set, by contrast, is tiny by construction: an entry is only
// useful for as long as a token carrying that jti could still verify, and
// pkgdelegation.MaxTTLSeconds caps that at five minutes. So the whole live set
// fits in memory with room to spare, and the request path becomes a map lookup.
// This is the same trade the JWKS client already makes for signing keys.
//
// # What it costs
//
// Propagation is not instant: a revocation published to the store becomes
// effective at the next refresh. With the default interval that is a couple of
// seconds against a token lifetime of sixty, which is the point of the exercise.
// A design that needed sub-refresh propagation would need a push channel, and
// that is a different (and much larger) piece of work.
//
// # Fail closed, and what that actually means
//
// Two distinct failures, and neither may answer "not revoked":
//
//   - The FIRST load fails. Then the service does not start. A process that has
//     never read the revocation set cannot distinguish an empty set from an
//     unreachable one, and starting anyway is exactly the silent-permissive
//     behaviour this type exists to replace.
//   - Refreshes stop succeeding for longer than staleAfter. Then IsRevoked
//     returns an error, and pkgdelegation's verifier treats an error as
//     unavailable and rejects the token. Requests fail rather than being
//     admitted against a set that may be missing a revocation.
//
// The second failure mode is the one worth being explicit about: it turns a
// store outage into an authentication outage. That is the intended trade — but
// it is only defensible because the store is the service's OWN database, which
// it cannot serve without anyway. Backing this with a separate system would add
// a failure domain that can take down authentication while the service is
// otherwise healthy; backing it with the local database does not.
type SnapshotRevocation struct {
	load       func(context.Context) ([]string, error)
	refresh    time.Duration
	staleAfter time.Duration
	timeout    time.Duration
	now        func() time.Time

	mu       sync.RWMutex
	revoked  map[string]struct{}
	lastOK   time.Time
	lastErr  error
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// SnapshotRevocationConfig tunes the refresher. Zero values take the defaults,
// which are chosen against pkgdelegation.MaxTTLSeconds (300s): a revocation is
// effective well inside the lifetime of any token that could still carry the
// revoked jti, and staleness is declared long before a token minted at the last
// good refresh would itself have expired.
type SnapshotRevocationConfig struct {
	// Load returns the currently-live revoked jtis. Entries whose usefulness
	// has expired SHOULD be filtered by the query — see the migrations, which
	// index on expires_at for exactly this.
	Load func(context.Context) ([]string, error)
	// Refresh is the interval between loads. Default 2s.
	Refresh time.Duration
	// StaleAfter is how long the snapshot may go without a successful load
	// before IsRevoked starts failing closed. Default 30s — five refreshes'
	// worth of grace, and an order of magnitude inside MaxTTLSeconds.
	StaleAfter time.Duration
	// Timeout bounds a single load. Default 3s.
	Timeout time.Duration

	now func() time.Time // tests
}

// NewSnapshotRevocation performs the first load synchronously and returns an
// error if it fails: a service that cannot read the revocation set must not
// start. Call Start to begin refreshing, and Close to stop.
func NewSnapshotRevocation(ctx context.Context, cfg SnapshotRevocationConfig) (*SnapshotRevocation, error) {
	if cfg.Load == nil {
		return nil, errors.New("serviceauth: SnapshotRevocation needs a Load function")
	}
	if cfg.Refresh <= 0 {
		cfg.Refresh = 2 * time.Second
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 30 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.StaleAfter <= cfg.Refresh {
		return nil, fmt.Errorf("serviceauth: StaleAfter (%s) must exceed Refresh (%s), or the snapshot is stale the moment it is built", cfg.StaleAfter, cfg.Refresh)
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}

	s := &SnapshotRevocation{
		load:       cfg.Load,
		refresh:    cfg.Refresh,
		staleAfter: cfg.StaleAfter,
		timeout:    cfg.Timeout,
		now:        cfg.now,
		revoked:    map[string]struct{}{},
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	if err := s.reload(ctx); err != nil {
		return nil, fmt.Errorf("serviceauth: initial revocation load failed, refusing to start: %w", err)
	}
	return s, nil
}

// Start begins refreshing in the background. Safe to call once.
func (s *SnapshotRevocation) Start() {
	go func() {
		defer close(s.done)
		t := time.NewTicker(s.refresh)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				// A failed refresh is deliberately not fatal here: the
				// staleness check in IsRevoked is what turns sustained
				// failure into refusal, and a single blip should not
				// take the process down.
				_ = s.reload(context.Background())
			}
		}
	}()
}

// Close stops the refresher. Idempotent.
func (s *SnapshotRevocation) Close() {
	s.stopOnce.Do(func() {
		close(s.stop)
		<-s.done
	})
}

func (s *SnapshotRevocation) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	jtis, err := s.load(ctx)
	if err != nil {
		s.mu.Lock()
		s.lastErr = err
		s.mu.Unlock()
		return err
	}
	next := make(map[string]struct{}, len(jtis))
	for _, j := range jtis {
		if j != "" {
			next[j] = struct{}{}
		}
	}
	s.mu.Lock()
	s.revoked = next
	s.lastOK = s.now()
	s.lastErr = nil
	s.mu.Unlock()
	return nil
}

// IsRevoked implements pkgdelegation.RevocationChecker.
func (s *SnapshotRevocation) IsRevoked(jti string) (bool, error) {
	if jti == "" {
		// A token with no jti cannot be revoked individually, so admitting it
		// would create a credential with no kill switch at all.
		return false, errors.New("serviceauth: empty jti")
	}
	s.mu.RLock()
	age := s.now().Sub(s.lastOK)
	_, revoked := s.revoked[jti]
	lastErr := s.lastErr
	s.mu.RUnlock()

	if revoked {
		// A positive answer is trustworthy even from a stale snapshot: a jti
		// that was revoked does not become un-revoked, so report it without
		// consulting the staleness bound.
		return true, nil
	}
	if age > s.staleAfter {
		if lastErr != nil {
			return false, fmt.Errorf("%w: snapshot %s old: %w", pkgdelegation.ErrRevocationUnavailable, age.Truncate(time.Second), lastErr)
		}
		return false, fmt.Errorf("%w: snapshot %s old", pkgdelegation.ErrRevocationUnavailable, age.Truncate(time.Second))
	}
	return false, nil
}

// Healthy reports whether the snapshot is fresh enough to answer. Readiness
// probes can gate traffic on it, so a replica whose snapshot has gone stale
// stops receiving requests instead of rejecting them one at a time.
func (s *SnapshotRevocation) Healthy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.now().Sub(s.lastOK) <= s.staleAfter
}

var _ pkgdelegation.RevocationChecker = (*SnapshotRevocation)(nil)
