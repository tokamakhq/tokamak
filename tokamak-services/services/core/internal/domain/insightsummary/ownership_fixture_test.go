package insightsummary

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Two services share this persistence seam, not a service-local ownership lock.
// Database time is represented by an explicitly advanced clock, never sleeps.
type ownershipState struct {
	claim                     SessionClaim
	deadline, attempted, next time.Time
}

type ownershipStore struct {
	fakeStore
	lock                 sync.Mutex
	now                  time.Time
	factsBy              map[string]*SessionFacts
	capturesBy           map[string][]Capture
	summaries            map[string]*SessionSummary
	claims               map[string]ownershipState
	missingModel         map[uint]bool
	claimErr, renewalErr error
	renewed              chan struct{}
}

func newOwnershipStore() *ownershipStore {
	return &ownershipStore{now: t0.Add(2 * time.Hour), factsBy: map[string]*SessionFacts{},
		capturesBy: map[string][]Capture{}, summaries: map[string]*SessionSummary{}, claims: map[string]ownershipState{}}
}

func (s *ownershipStore) AdoptRequestPrompts(context.Context) (int, error) { return 0, nil }

func (s *ownershipStore) PromptsWaiting(context.Context, uint, string) (bool, error) {
	return true, nil
}

func (s *ownershipStore) add(id string, org uint, captureID int64) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.factsBy[id] = &SessionFacts{SessionID: id, OrganizationID: org, UserID: org, StartedAt: t0, LastSeenAt: t0.Add(time.Minute), Prompts: 1}
	s.capturesBy[id] = []Capture{{ID: captureID, OccurredAt: t0, Prompt: "Describe the synthetic ownership test"}}
}

func (s *ownershipStore) clock() time.Time {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.now
}

func (s *ownershipStore) advance(d time.Duration) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.now = s.now.Add(d)
}

func (s *ownershipStore) state(id string) ownershipState {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.claims[id]
}

func (s *ownershipStore) ClaimSession(_ context.Context, req ClaimRequest) (*SessionClaim, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	var eligible []string
	for id, facts := range s.factsBy {
		w := s.claims[id]
		if req.SessionID != "" && req.SessionID != id {
			continue
		}
		if req.SessionID == "" && facts.LastSeenAt.After(req.QuietBefore) {
			continue
		}
		if req.Filter.RequireOrganizationModel && s.missingModel[facts.OrganizationID] {
			continue
		}
		if len(s.capturesBy[id]) == 0 || w.claim.LeaseUntil.After(s.now) || w.next.After(s.now) {
			continue
		}
		eligible = append(eligible, id)
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if x, y := s.claims[a].attempted, s.claims[b].attempted; !x.Equal(y) {
			return x.Before(y)
		}
		if x, y := s.factsBy[a].LastSeenAt, s.factsBy[b].LastSeenAt; !x.Equal(y) {
			return x.Before(y)
		}
		return a < b
	})
	if len(eligible) == 0 {
		return nil, nil
	}
	id := eligible[0]
	f, w := s.factsBy[id], s.claims[id]
	w.claim = SessionClaim{SessionID: id, OrganizationID: f.OrganizationID, UserID: f.UserID,
		Token: req.Token, Fence: w.claim.Fence + 1, Attempt: min(w.claim.Attempt+1, 32), LeaseUntil: s.now.Add(req.Lease)}
	w.deadline, w.attempted = s.now.Add(MaxSessionClaimLifetime), s.now
	s.claims[id] = w
	cp := w.claim
	return &cp, nil
}

func (s *ownershipStore) owned(c SessionClaim) bool {
	w := s.claims[c.SessionID]
	return c.Token != "" && w.claim.Token == c.Token && w.claim.Fence == c.Fence &&
		w.claim.OrganizationID == c.OrganizationID && w.claim.UserID == c.UserID &&
		w.claim.LeaseUntil.After(s.now) && w.deadline.After(s.now)
}

func (s *ownershipStore) RenewSessionClaim(_ context.Context, c SessionClaim, lease time.Duration) (bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.renewed != nil {
		defer func() { s.renewed <- struct{}{} }()
	}
	if s.renewalErr != nil {
		return false, s.renewalErr
	}
	if !s.owned(c) {
		return false, nil
	}
	w := s.claims[c.SessionID]
	w.claim.LeaseUntil = s.now.Add(lease)
	if w.claim.LeaseUntil.After(w.deadline) {
		w.claim.LeaseUntil = w.deadline
	}
	s.claims[c.SessionID] = w
	return true, nil
}

func (s *ownershipStore) ReleaseSessionClaim(_ context.Context, c SessionClaim, retry time.Duration) (bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.owned(c) {
		return false, nil
	}
	w := s.claims[c.SessionID]
	w.claim.Token, w.claim.LeaseUntil, w.deadline = "", time.Time{}, time.Time{}
	w.next = s.now.Add(retry)
	s.claims[c.SessionID] = w
	return true, nil
}

func (s *ownershipStore) SessionFacts(_ context.Context, id string) (*SessionFacts, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if f := s.factsBy[id]; f != nil {
		cp := *f
		return &cp, nil
	}
	return nil, nil
}

func (s *ownershipStore) Captures(_ context.Context, id string) ([]Capture, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return append([]Capture(nil), s.capturesBy[id]...), nil
}

func (s *ownershipStore) GetSessionSummary(_ context.Context, org uint, id string) (*SessionSummary, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if summary := s.summaries[id]; summary != nil && summary.OrganizationID == org {
		cp := *summary
		return &cp, nil
	}
	return nil, nil
}

func (s *ownershipStore) PutSessionSummary(_ context.Context, claim SessionClaim, summary *SessionSummary, ids []int64) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.owned(claim) {
		return ErrClaimLost
	}
	if summary.SessionID != claim.SessionID || summary.OrganizationID != claim.OrganizationID || summary.UserID != claim.UserID {
		return ErrInvalidClaim
	}
	cp := *summary
	consumed := map[int64]bool{}
	for _, id := range ids {
		consumed[id] = true
	}
	remaining := []Capture{}
	for _, c := range s.capturesBy[summary.SessionID] {
		if !consumed[c.ID] {
			remaining = append(remaining, c)
		}
	}
	s.capturesBy[summary.SessionID] = remaining
	cp.PromptsPending = int64(len(remaining))
	s.summaries[summary.SessionID] = &cp
	w := s.claims[claim.SessionID]
	w.claim.Token, w.claim.LeaseUntil, w.deadline = "", time.Time{}, time.Time{}
	w.claim.Attempt, w.next = 0, s.now
	s.claims[claim.SessionID] = w
	return nil
}

type ownershipGen struct {
	lock            sync.Mutex
	calls           map[uint]int
	complete        func(context.Context, uint, int) (string, error)
	requireOrgModel bool
}

func (g *ownershipGen) Complete(ctx context.Context, org uint, _, _ string) (string, string, error) {
	g.lock.Lock()
	if g.calls == nil {
		g.calls = map[uint]int{}
	}
	g.calls[org]++
	n := g.calls[org]
	g.lock.Unlock()
	text, err := g.complete(ctx, org, n)
	return text, "synthetic-model", err
}
func (g *ownershipGen) Available(context.Context, uint) bool { return true }
func (g *ownershipGen) RequiresOrganizationModel() bool      { return g.requireOrgModel }
func (g *ownershipGen) count(org uint) int {
	g.lock.Lock()
	defer g.lock.Unlock()
	return g.calls[org]
}

const ownershipAnswer = `{"summary":"Synthetic work completed.","themes":["testing"],"requests":[{"i":1,"summary":"Requested an ownership test."}]}`

func ownershipService(s *ownershipStore, g *ownershipGen) *Service {
	svc := NewService(s, g, zerolog.Nop())
	svc.now = s.clock
	return svc
}
