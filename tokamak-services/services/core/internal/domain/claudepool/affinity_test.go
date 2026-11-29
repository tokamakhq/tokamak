package claudepool

import (
	"context"
	"sync"
	"testing"
	"time"

	"tokamak/core/internal/domain/sessionrouting"
)

// lenientRepo returns EVERY row from ListSelectable, disabled or not, so the
// tests below prove it is Begin's own Selectable filter, not the repository,
// that keeps an ineligible credential out of an affinity hit.
type lenientRepo struct{ *fakeRepo }

func (r lenientRepo) ListSelectable(context.Context, uint, uint) ([]Credential, error) {
	return append([]Credential(nil), r.rows...), nil
}

// sharedStore is one AffinityStore two Service instances (two core replicas)
// share, as they share Redis.
type sharedStore struct {
	mu sync.Mutex
	m  map[string]int64
}

func (s *sharedStore) Get(_ context.Context, key string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.m[key]
	return id, ok
}

func (s *sharedStore) Set(_ context.Context, key string, id int64, _ time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]int64{}
	}
	s.m[key] = id
}

var poolKeyer = sessionrouting.NewKeyer([]byte("pool-test"))

func sessionAffinity(session string) sessionrouting.Key {
	return poolKeyer.Affinity(7, 1, claudeCodeShape.Model, session)
}

func beginWith(svc *Service, key sessionrouting.Key) *Session {
	return svc.Begin(context.Background(), BeginRequest{OrgID: org(7), UserID: 1, ProviderKind: "anthropic",
		ProviderEndpoints: anthropicEndpoints, Shape: claudeCodeShape, AffinityKey: key})
}

func newPoolWith(repo Repository, store AffinityStore) *Service {
	s := NewService(repo, plainCipher{}, nil, Config{PlatformEnabled: true, UtilizationCeiling: 0.9, AffinityTTL: time.Minute, AffinityStore: store})
	s.now = func() time.Time { return time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC) }
	return s
}

// THE INVARIANT: an affinity hit only reorders candidates that
// already passed Selectable. A disabled, invalid, rate-limited or
// over-ceiling credential named by the affinity is never chosen.
func TestAffinityNeverAdmitsAnIneligibleCredential(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	hot := 0.97
	ineligible := map[string]Credential{
		"paused (disabled)": func() Credential { c := active(9, "bad"); c.Status = StatusPaused; return c }(),
		"revoked":           func() Credential { c := active(9, "bad"); c.Status = StatusRevoked; return c }(),
		"invalid":           func() Credential { c := active(9, "bad"); c.Status = StatusInvalid; return c }(),
		"rate-limited": func() Credential {
			c := active(9, "bad")
			c.RateLimitedUntil = &later
			return c
		}(),
		"over the utilization ceiling": func() Credential {
			c := active(9, "bad")
			c.Util5h, c.UtilResetAt = &hot, &later
			return c
		}(),
	}
	for name, bad := range ineligible {
		store := &sharedStore{}
		repo := lenientRepo{&fakeRepo{
			settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
			rows:     []Credential{bad, active(1, "a"), active(2, "b")},
		}}
		svc := newPoolWith(repo, store)
		key := sessionAffinity("sess-1")
		store.Set(context.Background(), key.Hex(), 9, time.Minute)

		s := beginWith(svc, key)
		if s == nil {
			t.Fatalf("%s: no session", name)
		}
		for {
			if cred := s.Credential(); cred != nil && cred.PoolCredentialID != nil && *cred.PoolCredentialID == 9 {
				t.Fatalf("%s credential was chosen through affinity", name)
			}
			if _, ok := s.Next(context.Background(), Observation{Status: 401}); !ok {
				break
			}
		}
		if got := beginWith(svc, key).Credential(); got == nil || got.Secret != "a" {
			t.Fatalf("%s: the order must be the Selectable candidates unchanged, got %+v", name, got)
		}
	}
}

// An affinity hit on an eligible credential moves it to the front.
func TestAffinityReordersAnEligibleCredential(t *testing.T) {
	store := &sharedStore{}
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b"), active(3, "c")},
	}
	svc := newPoolWith(repo, store)
	key := sessionAffinity("sess-1")
	store.Set(context.Background(), key.Hex(), 3, time.Minute)
	if got := beginWith(svc, key).Credential().Secret; got != "c" {
		t.Fatalf("affinity on credential 3 chose %q", got)
	}
}

// Two sessions of one user no longer compete for one slot, and a second core
// replica sharing the store keeps each session on its own credential.
func TestAffinityIsPerSessionAndSharedAcrossReplicas(t *testing.T) {
	store := &sharedStore{}
	rows := func() []Credential { return []Credential{active(1, "a"), active(2, "b")} }
	settings := &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst}
	replicaA := newPoolWith(&fakeRepo{settings: settings, rows: rows()}, store)
	repoB := &fakeRepo{settings: settings, rows: rows()}
	replicaB := newPoolWith(repoB, store)
	ctx := context.Background()

	one, two := sessionAffinity("session-one"), sessionAffinity("session-two")
	s1 := beginWith(replicaA, one)
	s1.Observe(ctx, Observation{Status: 200}) // session one served by a
	s2 := beginWith(replicaA, two)
	if _, ok := s2.Next(ctx, Observation{Status: 429, HasRetryAfter: true, RetryAfter: time.Second}); !ok {
		t.Fatal("no second credential")
	}
	s2.Observe(ctx, Observation{Status: 200}) // session two served by b

	// Replica B has never seen either session, and its repository prefers b.
	repoB.rows = []Credential{active(2, "b"), active(1, "a")}
	if got := beginWith(replicaB, one).Credential().Secret; got != "a" {
		t.Fatalf("replica B moved session one off its credential: %q", got)
	}
	if got := beginWith(replicaB, two).Credential().Secret; got != "b" {
		t.Fatalf("replica B moved session two off its credential: %q", got)
	}
	if one.Hex() == two.Hex() {
		t.Fatal("two sessions of one user share an affinity slot")
	}
}

// A caller with no request session keeps the per-(user, model) key.
func TestAffinityWithoutASessionKeepsThePerUserKey(t *testing.T) {
	store := &sharedStore{}
	repo := &fakeRepo{
		settings: &OrgSettings{OrganizationID: 7, Enabled: true, CredentialOrder: OrderPoolFirst},
		rows:     []Credential{active(1, "a"), active(2, "b")},
	}
	svc := newPoolWith(repo, store)
	s := beginWith(svc, sessionrouting.Key{})
	s.Observe(context.Background(), Observation{Status: 200})
	if _, ok := store.m[legacyAffinityKey(1, claudeCodeShape.Model)]; !ok || len(store.m) != 1 {
		t.Fatalf("session-less affinity stored under %v", store.m)
	}
}

func TestMemoryAffinityStoreExpires(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	m := NewMemoryAffinityStore()
	m.SetClock(func() time.Time { return now })
	m.Set(context.Background(), "k", 5, time.Minute)
	if id, ok := m.Get(context.Background(), "k"); !ok || id != 5 {
		t.Fatal("fresh entry missing")
	}
	now = now.Add(61 * time.Second)
	if _, ok := m.Get(context.Background(), "k"); ok {
		t.Fatal("expired entry served")
	}
}
