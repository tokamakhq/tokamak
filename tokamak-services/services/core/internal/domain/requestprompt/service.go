// Package requestprompt stages the prompts of request-derived sessions for
// the session summariser.
//
// Session summaries were written only from the `user_prompt` events a launched
// client exports. A member whose agent calls the API directly sends no
// telemetry, so its sessions, though fully metered, could never be summarised.
// For organizations with organization.FeatureInsightsPromptSummaries on, the
// request path now hands the conversation's first user message and each new
// person's turn here; the summariser adopts them once the reconciler has built
// the session row they name.
//
// Best effort by contract: staging never blocks or fails a request, a full
// queue drops the prompt, and a switch that cannot be read reads as OFF, so an
// unreadable switch never keeps text the organization did not ask for.
// Nothing here is billing evidence and nothing here grants scope.
package requestprompt

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/organization"
)

// Capture is one staged prompt.
type Capture struct {
	// EventID is the replay key (EventID): the same turn resent on a later
	// request of the conversation stages nothing.
	EventID        string
	OrganizationID uint
	UserID         uint
	// SessionRowID is the client_sessions row the reconciler builds for the
	// request's derived session id.
	SessionRowID string
	OccurredAt   time.Time
	Prompt       string
}

// Store persists staged prompts; a conflicting EventID is not an error.
type Store interface {
	StagePrompts(ctx context.Context, captures []Capture) error
}

// FeatureChecker reads an organization switch.
type FeatureChecker interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}

const (
	// switchTTL bounds how long a switch change takes to apply to staging. The
	// switch is read on the request path; an uncached read would be one
	// organization lookup per inference request.
	switchTTL = time.Minute
	// maxInFlight bounds concurrent staging writes. A write beyond it is
	// dropped, never queued behind the request.
	maxInFlight  = 32
	writeTimeout = 5 * time.Second
	// seenGeneration bounds the remembered event ids: two generations of at
	// most this many, the older dropped when the newer fills.
	seenGeneration = 1 << 16
)

// Service stages prompts. A nil *Service is valid and stages nothing.
type Service struct {
	store Store
	orgs  FeatureChecker
	log   zerolog.Logger
	now   func() time.Time
	slots chan struct{}

	mu       sync.Mutex
	switches map[uint]switchEntry

	// seen and older remember event ids already handed to a write. Every
	// request of a conversation carries its opening turn again; without this
	// each one would take a write slot for an insert that conflicts, and
	// under load crowd out the new turns that are sent only once.
	seenMu sync.Mutex
	seen   map[string]struct{}
	older  map[string]struct{}
}

type switchEntry struct {
	on      bool
	expires time.Time
}

// NewService returns a Service; nil store or orgs disables it.
func NewService(store Store, orgs FeatureChecker, log zerolog.Logger) *Service {
	return &Service{store: store, orgs: orgs, log: log, now: time.Now,
		slots: make(chan struct{}, maxInFlight), switches: map[uint]switchEntry{},
		seen: map[string]struct{}{}, older: map[string]struct{}{}}
}

// Available reports whether the service can stage at all.
func (s *Service) Available() bool {
	return s != nil && s.store != nil && s.orgs != nil
}

// Enabled reports the organization's prompt-summary switch, cached for
// switchTTL. A lookup failure reads as OFF and is not cached.
func (s *Service) Enabled(ctx context.Context, orgID uint) bool {
	if !s.Available() || orgID == 0 {
		return false
	}
	now := s.now()
	s.mu.Lock()
	e, ok := s.switches[orgID]
	s.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e.on
	}
	on, err := s.orgs.FeatureEnabled(ctx, orgID, organization.FeatureInsightsPromptSummaries)
	if err != nil {
		return false
	}
	s.mu.Lock()
	s.switches[orgID] = switchEntry{on: on, expires: now.Add(switchTTL)}
	s.mu.Unlock()
	return on
}

// Stage writes captures in the background. It returns at once. A capture
// this replica already handed to a write is skipped; when maxInFlight writes
// are already running the rest are dropped and may be staged by a later
// request that carries them again.
func (s *Service) Stage(captures []Capture) {
	if !s.Available() || len(captures) == 0 {
		return
	}
	captures = s.unseen(captures)
	if len(captures) == 0 {
		return
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.forget(captures)
		s.log.Debug().Int("prompts", len(captures)).Msg("request prompt staging saturated; prompts dropped")
		return
	}
	go func() {
		defer func() { <-s.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		defer cancel()
		if err := s.store.StagePrompts(ctx, captures); err != nil {
			s.forget(captures)
			s.log.Warn().Err(err).Int("prompts", len(captures)).Msg("request prompt staging failed; prompts dropped")
		}
	}()
}

// unseen keeps the captures not already handed to a write and remembers them.
func (s *Service) unseen(captures []Capture) []Capture {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	out := captures[:0:0]
	for _, c := range captures {
		_, inSeen := s.seen[c.EventID]
		_, inOlder := s.older[c.EventID]
		if inSeen || inOlder {
			continue
		}
		if len(s.seen) >= seenGeneration {
			s.older, s.seen = s.seen, make(map[string]struct{}, seenGeneration)
		}
		s.seen[c.EventID] = struct{}{}
		out = append(out, c)
	}
	return out
}

// forget releases captures whose write never happened, so a later request
// carrying the same turn stages it.
func (s *Service) forget(captures []Capture) {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	for _, c := range captures {
		delete(s.seen, c.EventID)
		delete(s.older, c.EventID)
	}
}

// EventID is the replay key of one turn: a digest of the session row, the
// turn's position in the conversation and its text, length-prefixed so no two
// field lists hash alike. 64 hex characters, as client_prompt_captures wants.
func EventID(sessionRowID string, index int, text string) string {
	h := sha256.New()
	for _, field := range []string{"request-prompt/v1", sessionRowID, strconv.Itoa(index), text} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		h.Write(n[:])
		h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}
