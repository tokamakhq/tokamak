package modelrouter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	sessionMemorySize   = 16384
	sessionMemoryPerOrg = 1024
	// sessionMemoryTTL outlasts a pause in a working session. What it feeds —
	// the previous turn's model for a correction, and the model whose prompt
	// cache a long conversation keeps — is worth nothing after the
	// provider's own cache (5 minutes to an hour) has gone cold anyway.
	sessionMemoryTTL = 2 * time.Hour
	// correctionThreshold is the Noul probability from which a follow-up is a
	// correction. The labelled follow-ups of eval4 split cleanly around it.
	correctionThreshold = 0.5
	// minFirstTurnRunes is the shortest first human turn that names a
	// conversation on its own. "hi" or "continue" opens many conversations of
	// one caller; keyed on it, one conversation's previous route would steer
	// another's escalation and stickiness.
	minFirstTurnRunes = 24
)

// sessionTurn is how one human turn of a session was routed.
type sessionTurn struct {
	// turn fingerprints the human turns the route was for; the requests of
	// one agent turn (its tool loop) share it.
	turn          string
	model         string
	tier          string
	rank          int
	policyScope   string
	policyVersion int
}

// sessionEntry keeps a session's latest routed turn and the one before it: a
// tool-loop request of the latest turn asks for the turn before, not for its
// own turn's first request.
type sessionEntry struct {
	last   sessionTurn
	before *sessionTurn
}

// sessionRef locates one request in the session memory.
type sessionRef struct {
	key   string
	turn  string
	group string
}

type sessionKey struct {
	group string
	key   string
}

// sessionMemory is the per-session memory of routes: what served the previous
// human turn of a conversation. It is per process, like the classification
// cache; a session whose requests land on another replica simply has no
// previous turn there, which costs the correction escalation and the
// stickiness for that turn and nothing else.
type sessionMemory struct {
	entries *ttlCache[sessionKey, sessionEntry]
}

func newSessionMemory(now func() time.Time) *sessionMemory {
	return &sessionMemory{entries: newGroupedTTLCache[sessionKey, sessionEntry](sessionMemorySize, sessionMemoryPerOrg, sessionMemoryTTL, now, func(key sessionKey) string { return key.group })}
}

// refOf identifies a request's session and turn. The session is the client's
// own id when it sent one, else the conversation's first human turn — Chat
// Completions and Messages clients resend the whole conversation, so that
// turn names it for as long as the conversation lasts. Either is scoped to
// the caller, so two people who both start with "hi" never share a session.
// A first turn shorter than minFirstTurnRunes names no conversation, so
// without a client id it gets the zero ref, as does a body with no human
// text: no memory.
func refOf(s Subject, session string, turns []string) sessionRef {
	if session == "" && (len(turns) == 0 || utf8.RuneCountInString(strings.TrimSpace(turns[0])) < minFirstTurnRunes) {
		return sessionRef{}
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d|%d|%s|", s.OrganizationID, s.UserID, s.APIKeyID)
	if session != "" {
		fmt.Fprintf(h, "session|%s", session)
	} else {
		fmt.Fprintf(h, "first|%s", turns[0])
	}
	group := fmt.Sprintf("org:%d", s.OrganizationID)
	if s.OrganizationID == 0 {
		group = fmt.Sprintf("caller:%d:%s", s.UserID, s.APIKeyID)
	}
	ref := sessionRef{key: hex.EncodeToString(h.Sum(nil)), group: group}
	if len(turns) > 0 {
		last := sha256.Sum256([]byte(turns[len(turns)-1]))
		ref.turn = fmt.Sprintf("%d|%s", len(turns), hex.EncodeToString(last[:8]))
	}
	return ref
}

// previous returns the route of the turn before ref's, or nil.
func (m *sessionMemory) previous(ref sessionRef) *sessionTurn {
	if m == nil || ref.key == "" {
		return nil
	}
	e, ok := m.entries.get(sessionKey{group: ref.group, key: ref.key})
	if !ok {
		return nil
	}
	if e.last.turn == ref.turn {
		return e.before
	}
	last := e.last
	return &last
}

// record stores how ref's turn was routed. The read and the write are not one
// step: two concurrent requests of a session may race and the later write
// wins. The memory steers a later turn's start and stickiness; it is never
// what makes a route permitted or servable.
func (m *sessionMemory) record(ref sessionRef, t sessionTurn) {
	if m == nil || ref.key == "" {
		return
	}
	t.turn = ref.turn
	key := sessionKey{group: ref.group, key: ref.key}
	e, ok := m.entries.get(key)
	switch {
	case !ok:
		e = sessionEntry{last: t}
	case e.last.turn == ref.turn:
		e.last = t
	default:
		prev := e.last
		e = sessionEntry{last: t, before: &prev}
	}
	m.entries.put(key, e)
}
