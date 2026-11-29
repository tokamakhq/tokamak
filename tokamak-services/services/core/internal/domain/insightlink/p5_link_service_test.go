package insightlink

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/clientsessions"
)

// Correctness tests for the Insights reconciler (linker). The fake
// below keeps state across ticks so RunOnce can be exercised the way the job
// drives it: backfill, re-evaluation of weak links, budgets and ordering. It
// mirrors the documented repository contract (model.go Repository) and never
// stands in for the SQL itself; insightlinkrepo/p5_link_*_pg_test.go does.

var p5T0 = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

type p5MemLink struct {
	link     Link
	linkedAt time.Time
}

type p5MemSession struct {
	APISession
	source string
}

type p5MemRepo struct {
	clock    *time.Time
	usage    []Request
	links    map[int64]p5MemLink
	sessions map[string]*p5MemSession
	byRef    map[int64]string
	byLaunch map[int64]string
	byWindow map[int64]string

	// Leak makes APISessions ignore its owner filter, to prove the domain
	// never links across scopes even if the repository were to over-return.
	leakAPISessions bool

	// held makes Exclusive report another process mid-tick.
	held bool

	// cursor is the stored scan cursor; optIn the current opt-in
	// fingerprint (a test changes it to model an organization switching
	// Insights on or off); unlinkedAfter the id bound of every Unlinked.
	cursor        ScanCursor
	optIn         string
	unlinkedAfter []int64
	cursorSaves   int
	// off lists organizations with Insights off: Unlinked skips their rows.
	off map[uint]bool
	// panicUnlinked makes Unlinked panic.
	panicUnlinked bool

	unlinkedCalls, staleCalls, applyCalls, sweepCalls int
	exclusiveCalls                                    int
	// sessionWrites and linkWrites count what Apply rewrote; linkRefreshes
	// what it only re-stamped (an unchanged decision).
	sessionWrites, linkWrites, linkRefreshes            int
	unlinkedSince, staleSince, staleBefore, sweepBefore time.Time
	unlinkedLimit, staleLimit                           int
	launchAsked, windowAsked, refAsked                  []int64
	ownersAsked                                         [][]Owner
	reevaluatedIDs                                      []int64
	failUnlinked, failApply                             error
}

func newP5MemRepo(clock *time.Time) *p5MemRepo {
	return &p5MemRepo{clock: clock, links: map[int64]p5MemLink{}, sessions: map[string]*p5MemSession{},
		byRef: map[int64]string{}, byLaunch: map[int64]string{}, byWindow: map[int64]string{}}
}

func (m *p5MemRepo) addTelemetry(rowID string, org, user uint, key, sessionID string) {
	m.sessions[rowID] = &p5MemSession{APISession: APISession{RowID: rowID, OrganizationID: org, UserID: user, APIKeyID: key, SessionID: sessionID}, source: clientsessions.SourceOTel}
}

func (m *p5MemRepo) Exclusive(_ context.Context, fn func(Repository) error) (bool, error) {
	m.exclusiveCalls++
	if m.held {
		return false, nil
	}
	return true, fn(m)
}

func (m *p5MemRepo) ScanState(context.Context) (ScanCursor, ScanFrontier, error) {
	var top int64
	for _, r := range m.usage {
		top = max(top, r.ID)
	}
	return m.cursor, ScanFrontier{Now: *m.clock, Top: top, OptIn: m.optIn}, nil
}

func (m *p5MemRepo) SaveScanCursor(_ context.Context, c ScanCursor) error {
	c.Stored = true
	m.cursor = c
	m.cursorSaves++
	return nil
}

func (m *p5MemRepo) Unlinked(_ context.Context, since time.Time, afterID int64, limit int) ([]Request, error) {
	m.unlinkedCalls++
	m.unlinkedSince, m.unlinkedLimit = since, limit
	m.unlinkedAfter = append(m.unlinkedAfter, afterID)
	if m.panicUnlinked {
		panic("synthetic unlinked panic")
	}
	if m.failUnlinked != nil {
		return nil, m.failUnlinked
	}
	var out []Request
	for _, r := range m.usage {
		if _, done := m.links[r.ID]; done || r.CreatedAt.Before(since) || r.ID <= afterID || m.off[r.OrganizationID] {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *p5MemRepo) Stale(_ context.Context, since, decidedBefore time.Time, limit int) ([]Request, error) {
	m.staleCalls++
	m.staleSince, m.staleBefore, m.staleLimit = since, decidedBefore, limit
	type cand struct {
		r  Request
		at time.Time
	}
	var c []cand
	for _, r := range m.usage {
		l, ok := m.links[r.ID]
		if !ok || r.CreatedAt.Before(since) || !l.linkedAt.Before(decidedBefore) {
			continue
		}
		weak := l.link.Tier == TierNone || l.link.Tier == TierWindow
		if s := m.sessions[l.link.SessionRowID]; s != nil && s.source == clientsessions.SourceAPI {
			weak = true
		}
		if !weak {
			continue
		}
		rr := r
		rr.PriorSession, rr.PriorTier = l.link.SessionRowID, l.link.Tier
		c = append(c, cand{rr, l.linkedAt})
	}
	sort.Slice(c, func(i, j int) bool {
		if !c[i].at.Equal(c[j].at) {
			return c[i].at.Before(c[j].at)
		}
		return c[i].r.ID < c[j].r.ID
	})
	var out []Request
	for i := 0; i < len(c) && i < limit; i++ {
		out = append(out, c[i].r)
		m.reevaluatedIDs = append(m.reevaluatedIDs, c[i].r.ID)
	}
	return out, nil
}

func (m *p5MemRepo) pick(src map[int64]string, reqs []Request, asked *[]int64) map[int64]string {
	out := map[int64]string{}
	for _, r := range reqs {
		*asked = append(*asked, r.ID)
		if v, ok := src[r.ID]; ok {
			out[r.ID] = v
		}
	}
	return out
}

func (m *p5MemRepo) RequestMatches(_ context.Context, reqs []Request) (map[int64]string, error) {
	return m.pick(m.byRef, reqs, &m.refAsked), nil
}
func (m *p5MemRepo) LaunchMatches(_ context.Context, reqs []Request) (map[int64]string, error) {
	return m.pick(m.byLaunch, reqs, &m.launchAsked), nil
}
func (m *p5MemRepo) WindowMatches(_ context.Context, reqs []Request, _ time.Duration) (map[int64]string, error) {
	return m.pick(m.byWindow, reqs, &m.windowAsked), nil
}

func (m *p5MemRepo) SessionSources(_ context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if s := m.sessions[id]; s != nil {
			out[id] = s.source
		}
	}
	return out, nil
}

func (m *p5MemRepo) APISessions(_ context.Context, owners []Owner, since time.Time) ([]APISession, error) {
	m.ownersAsked = append(m.ownersAsked, append([]Owner(nil), owners...))
	want := map[Owner]bool{}
	for _, o := range owners {
		want[o] = true
	}
	var out []APISession
	for _, s := range m.sessions {
		o := Owner{OrganizationID: s.OrganizationID, UserID: s.UserID, APIKeyID: s.APIKeyID}
		if s.source != clientsessions.SourceAPI || !strings.HasPrefix(s.SessionID, GapSessionPrefix) || s.LastSeenAt.Before(since) {
			continue
		}
		if !want[o] && !m.leakAPISessions {
			continue
		}
		a := s.APISession
		a.Models = append([]string(nil), s.Models...)
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out, nil
}

func (m *p5MemRepo) Apply(_ context.Context, res Resolution) error {
	m.applyCalls++
	if m.failApply != nil {
		return m.failApply
	}
	m.sessionWrites += len(res.Sessions)
	for _, a := range res.Sessions {
		s := m.sessions[a.RowID]
		if s == nil {
			cp := a
			cp.Models = append([]string(nil), a.Models...)
			m.sessions[a.RowID] = &p5MemSession{APISession: cp, source: clientsessions.SourceAPI}
			continue
		}
		if a.StartedAt.Before(s.StartedAt) {
			s.StartedAt = a.StartedAt
		}
		if a.LastSeenAt.After(s.LastSeenAt) {
			s.LastSeenAt = a.LastSeenAt
		}
		for _, model := range a.Models {
			if !hasString(s.Models, model) {
				s.Models = append(s.Models, model)
			}
		}
		sort.Strings(s.Models)
	}
	for _, l := range res.Links {
		if l.Unchanged {
			stored, ok := m.links[l.RequestID]
			if !ok || stored.link.Tier != l.Tier || stored.link.SessionRowID != l.SessionRowID {
				return errors.New("p5MemRepo: a link marked unchanged differs from the stored decision")
			}
			stored.linkedAt = *m.clock
			m.links[l.RequestID] = stored
			m.linkRefreshes++
			continue
		}
		l.Unchanged = false
		m.links[l.RequestID] = p5MemLink{link: l, linkedAt: *m.clock}
		m.linkWrites++
	}
	for _, id := range res.Touched {
		s := m.sessions[id]
		if s == nil || s.source != clientsessions.SourceAPI {
			continue
		}
		used := false
		for _, l := range m.links {
			if l.link.SessionRowID == id {
				used = true
				break
			}
		}
		if !used {
			delete(m.sessions, id)
		}
	}
	return nil
}

func (m *p5MemRepo) Sweep(_ context.Context, before time.Time) (int64, error) {
	m.sweepCalls++
	m.sweepBefore = before
	return 0, nil
}

func (m *p5MemRepo) apiSessions() []APISession {
	var out []APISession
	for _, s := range m.sessions {
		if s.source == clientsessions.SourceAPI {
			out = append(out, s.APISession)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RowID < out[j].RowID })
	return out
}

func p5Service(repo Repository, clock *time.Time, cfg Config) *Service {
	svc := NewService(repo, cfg, zerolog.Nop())
	svc.now = func() time.Time { return *clock }
	return svc
}

func p5LinksByID(res Resolution) map[int64]Link {
	out := map[int64]Link{}
	for _, l := range res.Links {
		out[l.RequestID] = l
	}
	return out
}

// ── Tier precedence ─────────────────────────────────────────────────────────

func TestP5LinkTierPrecedenceLadder(t *testing.T) {
	const org, user = uint(7), uint(3)
	sessRow := clientsessions.RowID(org, user, "sess-tel")
	full := Request{ID: 1, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k", ClientName: "claude-code",
		UpstreamRequestID: "req_1", ClientSessionID: "sess-tel", LaunchID: "L1"}
	cases := []struct {
		name    string
		mutate  func(*Request)
		tier    Tier
		row     string
		builtID string // session id of a request-derived row expected in Sessions
	}{
		{"request beats every other tier", func(*Request) {}, TierRequest, "tel-ref", ""},
		{"gateway request id also answers the request tier", func(r *Request) { r.UpstreamRequestID, r.RequestID = "", "gw_1" }, TierRequest, "tel-ref", ""},
		{"session beats launch and window", func(r *Request) { r.UpstreamRequestID = "" }, TierSession, sessRow, ""},
		{"launch telemetry beats window", func(r *Request) { r.UpstreamRequestID, r.ClientSessionID = "", "" }, TierLaunch, "tel-launch", ""},
		{"window telemetry when no identity", func(r *Request) { r.UpstreamRequestID, r.ClientSessionID, r.LaunchID = "", "", "" }, TierWindow, "tel-window", ""},
		{"no key and no identity is none", func(r *Request) {
			r.UpstreamRequestID, r.ClientSessionID, r.LaunchID, r.APIKeyID = "", "", "", ""
		}, TierNone, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := p5T0.Add(time.Hour)
			repo := newP5MemRepo(&clock)
			repo.addTelemetry(sessRow, org, user, "k", "sess-tel")
			repo.byRef[1] = "tel-ref"
			repo.byLaunch[1] = "tel-launch"
			repo.byWindow[1] = "tel-window"
			r := full
			tc.mutate(&r)
			res, err := p5Service(repo, &clock, Config{}).Resolve(context.Background(), []Request{r})
			if err != nil {
				t.Fatal(err)
			}
			got := p5LinksByID(res)[1]
			if got.Tier != tc.tier || got.SessionRowID != tc.row || got.OrganizationID != org || !got.CreatedAt.Equal(p5T0) {
				t.Fatalf("link %+v, want tier %s row %q", got, tc.tier, tc.row)
			}
			if len(res.Sessions) != 0 {
				t.Fatalf("telemetry-backed tiers must not build request-derived rows: %+v", res.Sessions)
			}
			// A row decided by a stronger tier is never offered to a weaker lookup.
			if tc.tier.Rank() < TierLaunch.Rank() && len(repo.launchAsked) != 0 {
				t.Fatalf("launch lookup asked for an already linked row: %v", repo.launchAsked)
			}
			if tc.tier.Rank() < TierWindow.Rank() && len(repo.windowAsked) != 0 {
				t.Fatalf("window lookup asked for an already linked row: %v", repo.windowAsked)
			}
		})
	}
}

func TestP5LinkStrongVersusWeakTargets(t *testing.T) {
	const org, user = uint(7), uint(3)
	clock := p5T0.Add(time.Hour)
	repo := newP5MemRepo(&clock)
	otelRow := clientsessions.RowID(org, user, "sess-otel")
	apiRow := clientsessions.RowID(org, user, "sess-api")
	repo.addTelemetry(otelRow, org, user, "k", "sess-otel")
	repo.sessions[apiRow] = &p5MemSession{APISession: APISession{RowID: apiRow, OrganizationID: org, UserID: user, APIKeyID: "k", SessionID: "sess-api",
		StartedAt: p5T0.Add(10 * time.Minute), LastSeenAt: p5T0.Add(20 * time.Minute)}, source: clientsessions.SourceAPI}
	reqs := []Request{
		// Session tier onto telemetry: used as is, nothing built.
		{ID: 1, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k", ClientName: "claude-code", ClientSessionID: "sess-otel"},
		// Session tier onto an existing request-derived row: extended (earlier start).
		{ID: 2, CreatedAt: p5T0.Add(5 * time.Minute), OrganizationID: org, UserID: user, APIKeyID: "k", ClientName: "claude-code", ClientSessionID: "sess-api", Model: "m2"},
		// Launch: a telemetry match wins over building launch:L.
		{ID: 3, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k", ClientName: "pi", LaunchID: "L"},
		// Same launch id, no telemetry match for this row: launch:L is built.
		{ID: 4, CreatedAt: p5T0.Add(time.Minute), OrganizationID: org, UserID: user, APIKeyID: "k", ClientName: "pi", LaunchID: "L"},
		// Window telemetry wins over a gap session.
		{ID: 5, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k2", ClientName: "droid"},
		// Unknown client with a key and no telemetry: usage, not a session.
		{ID: 6, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k2", UserAgent: "python-requests/2.31"},
		// Known client with a key and no telemetry: a gap session.
		{ID: 7, CreatedAt: p5T0, OrganizationID: org, UserID: user, APIKeyID: "k3", ClientName: "droid"},
	}
	repo.byLaunch[3] = "tel-launch"
	repo.byWindow[5] = "tel-window"
	res, err := p5Service(repo, &clock, Config{}).Resolve(context.Background(), reqs)
	if err != nil {
		t.Fatal(err)
	}
	links := p5LinksByID(res)
	launchRow := clientsessions.RowID(org, user, LaunchSessionPrefix+"L")
	want := map[int64]Link{
		1: {Tier: TierSession, SessionRowID: otelRow},
		2: {Tier: TierSession, SessionRowID: apiRow},
		3: {Tier: TierLaunch, SessionRowID: "tel-launch"},
		4: {Tier: TierLaunch, SessionRowID: launchRow},
		5: {Tier: TierWindow, SessionRowID: "tel-window"},
		6: {Tier: TierNone},
	}
	for id, w := range want {
		if links[id].Tier != w.Tier || links[id].SessionRowID != w.SessionRowID {
			t.Errorf("request %d: %+v want %+v", id, links[id], w)
		}
	}
	if links[7].Tier != TierWindow || !strings.HasPrefix(p5SessionIDOf(res, links[7].SessionRowID), GapSessionPrefix) {
		t.Fatalf("gap session link: %+v", links[7])
	}
	built := map[string]APISession{}
	for _, a := range res.Sessions {
		built[a.RowID] = a
	}
	if _, ok := built[otelRow]; ok {
		t.Fatal("a telemetry session was offered for an api upsert")
	}
	if a, ok := built[apiRow]; !ok || !a.StartedAt.Equal(p5T0.Add(5*time.Minute)) || !a.LastSeenAt.Equal(p5T0.Add(5*time.Minute)) || len(a.Models) != 1 {
		// ensure() builds from the request alone; the upsert (LEAST/GREATEST)
		// widens the stored window, so the payload carries only this request.
		t.Fatalf("existing api row payload: %+v", a)
	}
	if a, ok := built[launchRow]; !ok || a.LaunchID != "L" || a.SessionID != LaunchSessionPrefix+"L" {
		t.Fatalf("launch session: %+v", a)
	}
	if len(built) != 3 {
		t.Fatalf("built sessions: %+v", res.Sessions)
	}
}

func p5SessionIDOf(res Resolution, rowID string) string {
	for _, a := range res.Sessions {
		if a.RowID == rowID {
			return a.SessionID
		}
	}
	return ""
}

// ── Gap sessionization boundaries ───────────────────────────────────────────

func p5Req(id int64, at time.Time, o Owner) Request {
	return Request{ID: id, CreatedAt: at, OrganizationID: o.OrganizationID, UserID: o.UserID, APIKeyID: o.APIKeyID, ClientName: "claude-code"}
}

func p5Group(out []GapSession) map[int64]string {
	ids := map[int64]string{}
	for _, s := range out {
		for _, r := range s.Requests {
			ids[r.ID] = s.SessionID
		}
	}
	return ids
}

func TestP5LinkSessionizeGapBoundaryIsInclusive(t *testing.T) {
	o := Owner{OrganizationID: 7, UserID: 3, APIKeyID: "k"}
	gap := 30 * time.Minute
	ids := p5Group(Sessionize([]Request{
		p5Req(1, p5T0, o),
		p5Req(2, p5T0.Add(gap), o),                   // exactly the gap: continues
		p5Req(3, p5T0.Add(2*gap+time.Nanosecond), o), // one nanosecond over: new session
	}, nil, gap))
	if ids[1] != ids[2] || ids[2] == ids[3] {
		t.Fatalf("boundary grouping: %+v", ids)
	}
	// The window grows with each request, so a chain of sub-gap silences is
	// one session however long it lasts.
	var chain []Request
	for i := 0; i < 20; i++ {
		chain = append(chain, p5Req(int64(10+i), p5T0.Add(time.Duration(i)*(gap-time.Second)), o))
	}
	if out := Sessionize(chain, nil, gap); len(out) != 1 || len(out[0].Requests) != 20 {
		t.Fatalf("chain: %d sessions", len(out))
	}
}

func TestP5LinkSessionizeExistingWindowBounds(t *testing.T) {
	o := Owner{OrganizationID: 7, UserID: 3, APIKeyID: "k"}
	gap := 30 * time.Minute
	start, end := p5T0.Add(2*time.Hour), p5T0.Add(3*time.Hour)
	existing := []APISession{{SessionID: "api:existing", OrganizationID: 7, UserID: 3, APIKeyID: "k", StartedAt: start, LastSeenAt: end}}
	for _, tc := range []struct {
		name string
		at   time.Time
		join bool
	}{
		{"exactly gap before start", start.Add(-gap), true},
		{"just over gap before start", start.Add(-gap - time.Nanosecond), false},
		{"inside window", start.Add(time.Minute), true},
		{"exactly gap after end", end.Add(gap), true},
		{"just over gap after end", end.Add(gap + time.Nanosecond), false},
	} {
		out := Sessionize([]Request{p5Req(1, tc.at, o)}, existing, gap)
		if len(out) != 1 || (out[0].SessionID == "api:existing") != tc.join {
			t.Errorf("%s: %+v", tc.name, out)
		}
	}
	// Several qualifying windows: the one seen last wins.
	two := append(existing, APISession{SessionID: "api:later", OrganizationID: 7, UserID: 3, APIKeyID: "k", StartedAt: end.Add(10 * time.Minute), LastSeenAt: end.Add(20 * time.Minute)})
	if out := Sessionize([]Request{p5Req(1, end.Add(5*time.Minute), o)}, two, gap); out[0].SessionID != "api:later" {
		t.Fatalf("latest-ending window should win: %+v", out)
	}
}

func TestP5LinkSessionizeIsOrderIndependentAndStable(t *testing.T) {
	o := Owner{OrganizationID: 7, UserID: 3, APIKeyID: "k"}
	gap := 30 * time.Minute
	var reqs []Request
	for i := 0; i < 12; i++ {
		at := p5T0.Add(time.Duration(i) * 10 * time.Minute)
		if i >= 6 {
			at = at.Add(time.Hour) // one silence: two sessions
		}
		reqs = append(reqs, p5Req(int64(i+1), at, o))
	}
	// Same-instant requests are ordered by id.
	reqs = append(reqs, p5Req(100, p5T0, o))
	want := p5Group(Sessionize(reqs, nil, gap))
	reversed := make([]Request, len(reqs))
	for i := range reqs {
		reversed[len(reqs)-1-i] = reqs[i]
	}
	if got := p5Group(Sessionize(reversed, nil, gap)); !reflect.DeepEqual(got, want) {
		t.Fatalf("order dependent: %v vs %v", got, want)
	}
	if len(Sessionize(reqs, nil, gap)) != 2 {
		t.Fatal("expected two sessions")
	}
	// The id depends on the first request's second only.
	shifted := append([]Request(nil), reqs...)
	shifted[0].CreatedAt = shifted[0].CreatedAt.Add(500 * time.Millisecond)
	shifted[len(shifted)-1].CreatedAt = shifted[len(shifted)-1].CreatedAt.Add(500 * time.Millisecond)
	if p5Group(Sessionize(shifted, nil, gap))[1] != want[1] {
		t.Fatal("sub-second drift renamed the session")
	}
	if id := want[1]; len(id) != len(GapSessionPrefix)+24 || len(id) > 64 {
		t.Fatalf("id shape %q", id)
	}
	// gap <= 0 falls back to the default.
	if got := p5Group(Sessionize(reqs, nil, 0)); !reflect.DeepEqual(got, want) {
		t.Fatalf("default gap: %v", got)
	}
}

func TestP5LinkSessionizeNeverCrossesOwners(t *testing.T) {
	gap := 30 * time.Minute
	owners := []Owner{
		{OrganizationID: 7, UserID: 3, APIKeyID: "k"},
		{OrganizationID: 8, UserID: 3, APIKeyID: "k"}, // same user and key string, other organization
		{OrganizationID: 7, UserID: 4, APIKeyID: "k"}, // other user
		{OrganizationID: 7, UserID: 3, APIKeyID: "k2"},
	}
	var reqs []Request
	for i, o := range owners {
		reqs = append(reqs, p5Req(int64(i+1), p5T0, o))
	}
	// Another organization's session covering the same instant must not be continued.
	existing := []APISession{{SessionID: "api:foreign", OrganizationID: 9, UserID: 3, APIKeyID: "k", StartedAt: p5T0, LastSeenAt: p5T0.Add(time.Hour)}}
	out := Sessionize(reqs, existing, gap)
	if len(out) != len(owners) {
		t.Fatalf("sessions %d want %d", len(out), len(owners))
	}
	seen := map[string]bool{}
	for _, s := range out {
		if s.SessionID == "api:foreign" || seen[s.SessionID] || len(s.Requests) != 1 || s.Requests[0].owner() != s.Owner {
			t.Fatalf("cross-owner session: %+v", s)
		}
		seen[s.SessionID] = true
	}
}

// ── Scope isolation through Resolve ─────────────────────────────────────────

func TestP5LinkResolveNeverLinksAcrossOrganizationsOrUsers(t *testing.T) {
	clock := p5T0.Add(time.Hour)
	repo := newP5MemRepo(&clock)
	// A telemetry session and an api gap session in org 7 / user 3 only.
	telRow := clientsessions.RowID(7, 3, "shared")
	repo.addTelemetry(telRow, 7, 3, "k", "shared")
	foreignGap := clientsessions.RowID(7, 3, "api:foreign-gap")
	repo.sessions[foreignGap] = &p5MemSession{APISession: APISession{RowID: foreignGap, OrganizationID: 7, UserID: 3, APIKeyID: "k", SessionID: "api:foreign-gap",
		StartedAt: p5T0.Add(-time.Minute), LastSeenAt: p5T0.Add(time.Hour)}, source: clientsessions.SourceAPI}
	repo.leakAPISessions = true
	var reqs []Request
	id := int64(0)
	for _, scope := range []struct{ org, user uint }{{8, 3}, {7, 4}} {
		for _, mut := range []func(*Request){
			func(r *Request) { r.ClientSessionID = "shared" },
			func(r *Request) { r.LaunchID = "L-shared" },
			func(r *Request) {},
		} {
			id++
			r := Request{ID: id, CreatedAt: p5T0, OrganizationID: scope.org, UserID: scope.user, APIKeyID: "k", ClientName: "claude-code"}
			mut(&r)
			reqs = append(reqs, r)
		}
	}
	res, err := p5Service(repo, &clock, Config{}).Resolve(context.Background(), reqs)
	if err != nil {
		t.Fatal(err)
	}
	built := map[string]APISession{}
	for _, a := range res.Sessions {
		built[a.RowID] = a
	}
	for _, r := range reqs {
		l := p5LinksByID(res)[r.ID]
		if l.SessionRowID == telRow || l.SessionRowID == foreignGap {
			t.Fatalf("request %d of org %d user %d linked into org 7 user 3: %+v", r.ID, r.OrganizationID, r.UserID, l)
		}
		a, ok := built[l.SessionRowID]
		if !ok || a.OrganizationID != r.OrganizationID || a.UserID != r.UserID || l.OrganizationID != r.OrganizationID {
			t.Fatalf("request %d target scope: link %+v session %+v", r.ID, l, a)
		}
	}
	// An existing gap session APISessions returned that no request joined is
	// not carried for upsert: Resolve writes a session only when the pass
	// widened it or added to it (formerly every returned row was rewritten
	// per pass). Even the leaky fake's foreign row therefore stays untouched.
	if a, ok := built[foreignGap]; ok {
		t.Fatalf("an unjoined existing gap session was carried for upsert: %+v", a)
	}
}

// ── Idempotency and re-evaluation through RunOnce ───────────────────────────

func p5MixedBacklog(clock time.Time) []Request {
	base := clock.Add(-3 * time.Hour)
	return []Request{
		{ID: 1, CreatedAt: base, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code", UpstreamRequestID: "r1"},
		{ID: 2, CreatedAt: base.Add(time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "codex-cli", ClientSessionID: "conv", Model: "m"},
		{ID: 3, CreatedAt: base.Add(2 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "pi", LaunchID: "L"},
		{ID: 4, CreatedAt: base.Add(3 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "droid"},
		{ID: 5, CreatedAt: base.Add(4 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "droid"},
		{ID: 6, CreatedAt: base.Add(5 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", UserAgent: "curl/8"},
		{ID: 7, CreatedAt: base.Add(6 * time.Minute), OrganizationID: 7, UserID: 3, ClientName: "claude-code"},
	}
}

func p5Decisions(repo *p5MemRepo) map[int64]string {
	out := map[int64]string{}
	for id, l := range repo.links {
		out[id] = string(l.link.Tier) + "→" + l.link.SessionRowID
	}
	return out
}

func TestP5LinkResolveIsDeterministic(t *testing.T) {
	clock := p5T0.Add(4 * time.Hour)
	repo := newP5MemRepo(&clock)
	repo.byRef[1] = "tel"
	reqs := p5MixedBacklog(clock)
	svc := p5Service(repo, &clock, Config{})
	first, err := svc.Resolve(context.Background(), reqs)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		again, err := svc.Resolve(context.Background(), reqs)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("resolution changed between identical calls:\n%+v\n%+v", first, again)
		}
	}
}

func TestP5LinkRunOnceIsIdempotentWithinAnInterval(t *testing.T) {
	clock := p5T0.Add(4 * time.Hour)
	repo := newP5MemRepo(&clock)
	repo.byRef[1] = "tel"
	repo.addTelemetry("tel", 7, 3, "k", "s")
	repo.usage = p5MixedBacklog(clock)
	svc := p5Service(repo, &clock, Config{Interval: 2 * time.Minute})
	stats, err := svc.RunOnce(context.Background())
	if err != nil || stats.Linked != 7 || stats.Reevaluated != 0 {
		t.Fatalf("first tick: %v %+v", err, stats)
	}
	if stats.ByTier[TierRequest] != 1 || stats.ByTier[TierSession] != 1 || stats.ByTier[TierLaunch] != 1 || stats.ByTier[TierWindow] != 2 || stats.ByTier[TierNone] != 2 {
		t.Fatalf("tiers: %+v", stats.ByTier)
	}
	decisions, sessions := p5Decisions(repo), repo.apiSessions()
	applies := repo.applyCalls

	// Same instant and just under one interval later: nothing to do, no writes.
	for _, d := range []time.Duration{0, 2*time.Minute - time.Second} {
		clock = p5T0.Add(4 * time.Hour).Add(d)
		stats, err = svc.RunOnce(context.Background())
		if err != nil || stats.Linked != 0 || stats.Reevaluated != 0 || repo.applyCalls != applies {
			t.Fatalf("re-run after %s: %v %+v applies=%d", d, err, stats, repo.applyCalls-applies)
		}
	}
	// Past the interval: weak links (none, window, or into a request-derived
	// row) are re-evaluated and decided the same way.
	clock = p5T0.Add(4*time.Hour + 2*time.Minute + time.Second)
	stats, err = svc.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// 2 (session into api row), 3 (launch into api row), 4, 5 (window gap), 6, 7 (none).
	if stats.Reevaluated != 6 || stats.Linked != 0 {
		t.Fatalf("re-evaluation: %+v", stats)
	}
	if got := p5Decisions(repo); !reflect.DeepEqual(got, decisions) {
		t.Fatalf("re-evaluation changed decisions:\n%v\n%v", got, decisions)
	}
	if got := repo.apiSessions(); !reflect.DeepEqual(got, sessions) {
		t.Fatalf("re-evaluation changed request-derived sessions:\n%+v\n%+v", got, sessions)
	}
}

func TestP5LinkRunOncePassesBoundsToRepository(t *testing.T) {
	clock := p5T0.Add(100 * 24 * time.Hour)
	repo := newP5MemRepo(&clock)
	cfg := Config{Interval: 5 * time.Minute, Lookback: 6 * time.Hour, Batch: 7, MaxPasses: 3}
	if _, err := p5Service(repo, &clock, cfg).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !repo.unlinkedSince.Equal(clock.Add(-DefaultRetention)) || repo.unlinkedLimit != 7 {
		t.Fatalf("unlinked bounds: %s %d", repo.unlinkedSince, repo.unlinkedLimit)
	}
	if !repo.staleSince.Equal(clock.Add(-6*time.Hour)) || !repo.staleBefore.Equal(clock.Add(-5*time.Minute)) || repo.staleLimit != 7 {
		t.Fatalf("stale bounds: %s %s %d", repo.staleSince, repo.staleBefore, repo.staleLimit)
	}
	if !repo.sweepBefore.Equal(clock.Add(-DefaultRetention)) || repo.sweepCalls != 1 {
		t.Fatalf("sweep: %s %d", repo.sweepBefore, repo.sweepCalls)
	}
}

func TestP5LinkWeakTierReevaluationUpgrades(t *testing.T) {
	clock := p5T0.Add(4 * time.Hour)
	repo := newP5MemRepo(&clock)
	base := clock.Add(-time.Hour)
	repo.usage = []Request{
		{ID: 1, CreatedAt: base, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "droid"},                           // gap → later telemetry window
		{ID: 2, CreatedAt: base, OrganizationID: 7, UserID: 3, APIKeyID: "k2", UserAgent: "curl/8", UpstreamRequestID: "r2"}, // none → later request ref
		{ID: 3, CreatedAt: base, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientSessionID: "conv"},                       // session into api row
		{ID: 4, CreatedAt: base, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "x", LaunchID: "L"},                // launch into api row
	}
	svc := p5Service(repo, &clock, Config{Interval: 2 * time.Minute, Lookback: 48 * time.Hour})
	if _, err := svc.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	gapRow := repo.links[1].link.SessionRowID
	if repo.links[1].link.Tier != TierWindow || repo.sessions[gapRow] == nil || repo.links[2].link.Tier != TierNone {
		t.Fatalf("initial: %v", p5Decisions(repo))
	}
	// Telemetry arrives late: a session covering request 1, and an event
	// recording request 2's id.
	repo.addTelemetry("tel", 7, 3, "k", "late")
	repo.byWindow[1] = "tel"
	repo.byRef[2] = "tel"
	clock = clock.Add(3 * time.Minute)
	stats, err := svc.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Reevaluated != 4 || stats.ByTier[TierWindow] != 1 || stats.ByTier[TierRequest] != 1 {
		t.Fatalf("re-evaluation stats: %+v", stats)
	}
	if l := repo.links[1].link; l.Tier != TierWindow || l.SessionRowID != "tel" {
		t.Fatalf("request 1 not moved to telemetry: %+v", l)
	}
	if l := repo.links[2].link; l.Tier != TierRequest || l.SessionRowID != "tel" {
		t.Fatalf("request 2 not upgraded: %+v", l)
	}
	if repo.sessions[gapRow] != nil {
		t.Fatal("the emptied gap session was not touched/dropped (prior session must be in Touched)")
	}
	// Upgraded links to telemetry are strong now; request-derived targets stay weak
	// for the whole lookback, so 3 and 4 keep being re-evaluated every interval.
	repo.reevaluatedIDs = nil
	clock = clock.Add(3 * time.Minute)
	if stats, err = svc.RunOnce(context.Background()); err != nil || stats.Reevaluated != 3 {
		t.Fatalf("third tick: %v %+v", err, stats)
	}
	sort.Slice(repo.reevaluatedIDs, func(i, j int) bool { return repo.reevaluatedIDs[i] < repo.reevaluatedIDs[j] })
	// 1 is window into telemetry (window is always weak), 3 and 4 target api rows.
	if !reflect.DeepEqual(repo.reevaluatedIDs, []int64{1, 3, 4}) {
		t.Fatalf("still-weak set: %v", repo.reevaluatedIDs)
	}
	// Past the lookback nothing is re-evaluated, however weak.
	clock = base.Add(48*time.Hour + time.Second)
	if stats, err = svc.RunOnce(context.Background()); err != nil || stats.Reevaluated != 0 {
		t.Fatalf("after lookback: %v %+v", err, stats)
	}
}

// ── Budgets and fairness ────────────────────────────────────────────────────

func TestP5LinkBacklogIsOldestFirstNotPerOwnerFair(t *testing.T) {
	clock := p5T0.Add(10 * time.Hour)
	repo := newP5MemRepo(&clock)
	base := clock.Add(-6 * time.Hour)
	for i := 0; i < 50; i++ { // owner A: a large, older backlog, one minute apart
		repo.usage = append(repo.usage, Request{ID: int64(i + 1), CreatedAt: base.Add(time.Duration(i) * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "kA", ClientName: "claude-code"})
	}
	const bID = 1000 // owner B, another organization: one newer row
	repo.usage = append(repo.usage, Request{ID: bID, CreatedAt: base.Add(55 * time.Minute), OrganizationID: 8, UserID: 4, APIKeyID: "kB", ClientName: "claude-code"})
	svc := p5Service(repo, &clock, Config{Interval: time.Minute, Batch: 10, MaxPasses: 2})
	var perTick []int
	firstB := 0
	for tick := 1; tick <= 4; tick++ {
		before := repo.unlinkedCalls
		stats, err := svc.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		perTick = append(perTick, stats.Linked)
		if calls := repo.unlinkedCalls - before; calls > 2 {
			t.Fatalf("tick %d made %d unlinked passes, budget 2", tick, calls)
		}
		if _, ok := repo.links[bID]; ok && firstB == 0 {
			firstB = tick
		}
		clock = clock.Add(time.Second) // stay inside the interval: no re-evaluation noise
	}
	// OBSERVED: global oldest-first FIFO bounded by Batch×MaxPasses per tick.
	// Owner B waits until owner A's older backlog is drained: ceil(51/20) = 3 ticks.
	if !reflect.DeepEqual(perTick, []int{20, 20, 11, 0}) || firstB != 3 {
		t.Fatalf("per tick %v, owner B first linked on tick %d", perTick, firstB)
	}
	// A's backlog spanned five passes yet stays one gap session (APISessions
	// continuity across passes and ticks).
	var aSessions int
	for _, a := range repo.apiSessions() {
		if a.OrganizationID == 7 {
			aSessions++
		}
	}
	if aSessions != 1 {
		t.Fatalf("owner A gap sessions: %d (%+v)", aSessions, repo.apiSessions())
	}
}

func TestP5LinkStaleBudgetRotatesOldestDecisionFirst(t *testing.T) {
	clock := p5T0.Add(10 * time.Hour)
	repo := newP5MemRepo(&clock)
	base := clock.Add(-time.Hour)
	for i := 0; i < 30; i++ { // 30 'none' links: no key
		repo.usage = append(repo.usage, Request{ID: int64(i + 1), CreatedAt: base.Add(time.Duration(i) * time.Second), OrganizationID: 7, UserID: 3})
	}
	svc := p5Service(repo, &clock, Config{Interval: time.Minute, Batch: 10, MaxPasses: 5})
	if stats, err := svc.RunOnce(context.Background()); err != nil || stats.Linked != 30 {
		t.Fatalf("backfill: %v %+v", err, stats)
	}
	counts := map[int64]int{}
	for tick := 0; tick < 3; tick++ {
		clock = clock.Add(time.Minute + time.Second)
		repo.reevaluatedIDs = nil
		stats, err := svc.RunOnce(context.Background())
		if err != nil || stats.Reevaluated != 10 {
			t.Fatalf("tick %d: %v %+v", tick, err, stats)
		}
		for _, id := range repo.reevaluatedIDs {
			counts[id]++
		}
	}
	if len(counts) != 30 {
		t.Fatalf("rotation reached %d of 30 links: %v", len(counts), counts)
	}
	for id, n := range counts {
		if n != 1 {
			t.Fatalf("link %d re-evaluated %d times in one rotation", id, n)
		}
	}
}

func TestP5LinkBackfillPassBudget(t *testing.T) {
	clock := p5T0.Add(10 * time.Hour)
	repo := newP5MemRepo(&clock)
	for i := 0; i < 100; i++ {
		repo.usage = append(repo.usage, Request{ID: int64(i + 1), CreatedAt: clock.Add(-time.Hour), OrganizationID: 7, UserID: 3})
	}
	svc := p5Service(repo, &clock, Config{Batch: 10, MaxPasses: 3})
	stats, err := svc.RunOnce(context.Background())
	if err != nil || stats.Linked != 30 || repo.unlinkedCalls != 3 || repo.applyCalls != 3 {
		t.Fatalf("budget: %v %+v unlinked=%d apply=%d", err, stats, repo.unlinkedCalls, repo.applyCalls)
	}
	// An exactly-full last page costs one extra (empty) Unlinked read.
	repo2 := newP5MemRepo(&clock)
	repo2.usage = repo.usage[:20]
	if _, err := p5Service(repo2, &clock, Config{Batch: 10, MaxPasses: 5}).RunOnce(context.Background()); err != nil || repo2.unlinkedCalls != 3 {
		t.Fatalf("full-page termination: %v unlinked=%d", err, repo2.unlinkedCalls)
	}
}

func TestP5LinkRunOnceStopsOnRepositoryError(t *testing.T) {
	clock := p5T0
	repo := newP5MemRepo(&clock)
	repo.failUnlinked = errors.New("boom")
	if _, err := p5Service(repo, &clock, Config{}).RunOnce(context.Background()); err == nil || repo.staleCalls != 0 || repo.sweepCalls != 0 {
		t.Fatalf("unlinked failure: %v stale=%d sweep=%d", err, repo.staleCalls, repo.sweepCalls)
	}
	repo = newP5MemRepo(&clock)
	repo.usage = []Request{{ID: 1, CreatedAt: p5T0.Add(-time.Hour), OrganizationID: 7, UserID: 3}}
	repo.failApply = errors.New("boom")
	stats, err := p5Service(repo, &clock, Config{}).RunOnce(context.Background())
	if err == nil || stats.Linked != 0 || repo.sweepCalls != 0 {
		t.Fatalf("apply failure: %v %+v sweep=%d", err, stats, repo.sweepCalls)
	}
	var nilSvc *Service
	if _, err := nilSvc.RunOnce(context.Background()); err == nil {
		t.Fatal("nil service ran")
	}
}

func TestP5LinkConfigDefaults(t *testing.T) {
	got := Config{}.withDefaults()
	if got.Interval != 2*time.Minute || got.Lookback != 48*time.Hour || got.SessionGap != 30*time.Minute || got.Batch != 5000 || got.MaxPasses != 20 {
		t.Fatalf("defaults: %+v", got)
	}
	if c := (Config{Interval: 29 * time.Second, Batch: 10001}).withDefaults(); c.Interval != DefaultInterval || c.Batch != DefaultBatch {
		t.Fatalf("out-of-range: %+v", c)
	}
	if c := (Config{Interval: 30 * time.Second, Batch: 10000}).withDefaults(); c.Interval != 30*time.Second || c.Batch != 10000 {
		t.Fatalf("in-range: %+v", c)
	}
	if DefaultRetention != 93*24*time.Hour || RequestRefWindow != 2*time.Hour {
		t.Fatal("retention/ref window drifted")
	}
}

// ── Single owner and write economy ──────────────────────────────────────────

// Every core replica runs the job: while another process holds the tick,
// RunOnce reads and writes nothing and says it skipped.
func TestP5LinkRunOnceSkipsWhileAnotherProcessHoldsTheTick(t *testing.T) {
	clock := p5T0.Add(4 * time.Hour)
	repo := newP5MemRepo(&clock)
	repo.usage = p5MixedBacklog(clock)
	repo.held = true
	svc := p5Service(repo, &clock, Config{})
	stats, err := svc.RunOnce(context.Background())
	if err != nil || !stats.Skipped || stats.Linked != 0 {
		t.Fatalf("held tick: %v %+v", err, stats)
	}
	if repo.unlinkedCalls+repo.staleCalls+repo.applyCalls+repo.sweepCalls != 0 || len(repo.links) != 0 {
		t.Fatalf("a skipped tick touched the repository: unlinked=%d stale=%d apply=%d sweep=%d links=%d",
			repo.unlinkedCalls, repo.staleCalls, repo.applyCalls, repo.sweepCalls, len(repo.links))
	}
	repo.held = false
	if stats, err = svc.RunOnce(context.Background()); err != nil || stats.Skipped || stats.Linked != 7 {
		t.Fatalf("free tick: %v %+v", err, stats)
	}
	if repo.exclusiveCalls != 2 {
		t.Fatalf("exclusive calls: %d", repo.exclusiveCalls)
	}
}

// Re-evaluating unchanged evidence rewrites no decision and no gap session:
// the links are only re-stamped (so the rotation advances), and a changed
// decision is still written.
func TestP5LinkReevaluationWritesOnlyChangedDecisions(t *testing.T) {
	clock := p5T0.Add(4 * time.Hour)
	repo := newP5MemRepo(&clock)
	repo.byRef[1] = "tel"
	repo.addTelemetry("tel", 7, 3, "k2", "s")
	repo.usage = p5MixedBacklog(clock)
	svc := p5Service(repo, &clock, Config{Interval: 2 * time.Minute})
	if _, err := svc.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	decisions, sessions := p5Decisions(repo), repo.apiSessions()
	writes, sessionWrites := repo.linkWrites, repo.sessionWrites

	clock = clock.Add(3 * time.Minute)
	stats, err := svc.RunOnce(context.Background())
	if err != nil || stats.Reevaluated != 6 || stats.Unchanged != 6 {
		t.Fatalf("unchanged re-evaluation: %v %+v", err, stats)
	}
	if repo.linkWrites != writes || repo.linkRefreshes != 6 {
		t.Fatalf("unchanged decisions rewritten: writes +%d refreshes %d", repo.linkWrites-writes, repo.linkRefreshes)
	}
	// Only the session- and launch-tier request-derived rows (built from the
	// requests, not read back) are carried; the gap session 4 and 5 already
	// hold is not. The repository's upsert skips the carried rows when they
	// would not change.
	if got := repo.sessionWrites - sessionWrites; got != 2 {
		t.Fatalf("sessions carried on unchanged re-evaluation: %d, want 2", got)
	}
	if !reflect.DeepEqual(p5Decisions(repo), decisions) || !reflect.DeepEqual(repo.apiSessions(), sessions) {
		t.Fatal("unchanged re-evaluation changed state")
	}
	// Late telemetry moves request 4 (window gap) onto a telemetry session:
	// exactly that decision is written.
	repo.byWindow[4] = "tel"
	writes = repo.linkWrites
	clock = clock.Add(3 * time.Minute)
	if stats, err = svc.RunOnce(context.Background()); err != nil || stats.Reevaluated != 6 || stats.Unchanged != 5 {
		t.Fatalf("changed re-evaluation: %v %+v", err, stats)
	}
	if repo.linkWrites-writes != 1 || repo.links[4].link.SessionRowID != "tel" {
		t.Fatalf("changed decision: writes +%d link %+v", repo.linkWrites-writes, repo.links[4].link)
	}
}

// A gap session a new request extends is still carried, with its widened window.
func TestP5LinkGapSessionCarriedOnlyWhenExtended(t *testing.T) {
	clock := p5T0.Add(time.Hour)
	repo := newP5MemRepo(&clock)
	o := Owner{OrganizationID: 7, UserID: 3, APIKeyID: "k"}
	row := clientsessions.RowID(7, 3, "api:existing")
	repo.sessions[row] = &p5MemSession{APISession: APISession{RowID: row, OrganizationID: 7, UserID: 3, APIKeyID: "k", SessionID: "api:existing",
		ClientName: "droid", StartedAt: p5T0, LastSeenAt: p5T0.Add(10 * time.Minute), Models: []string{"m"}}, source: clientsessions.SourceAPI}
	svc := p5Service(repo, &clock, Config{})
	inside := p5Req(1, p5T0.Add(5*time.Minute), o)
	inside.ClientName, inside.Model = "droid", "m"
	res, err := svc.Resolve(context.Background(), []Request{inside})
	if err != nil || len(res.Sessions) != 0 || p5LinksByID(res)[1].SessionRowID != row {
		t.Fatalf("request inside the stored window: %v sessions %+v links %+v", err, res.Sessions, res.Links)
	}
	later := p5Req(2, p5T0.Add(20*time.Minute), o)
	later.ClientName, later.Model = "droid", "m2"
	if res, err = svc.Resolve(context.Background(), []Request{later}); err != nil || len(res.Sessions) != 1 {
		t.Fatalf("extending request: %v %+v", err, res.Sessions)
	}
	if a := res.Sessions[0]; a.RowID != row || !a.LastSeenAt.Equal(later.CreatedAt) || !reflect.DeepEqual(a.Models, []string{"m", "m2"}) {
		t.Fatalf("extended session: %+v", a)
	}
	if got := repo.sessions[row].Models; !reflect.DeepEqual(got, []string{"m"}) {
		t.Fatalf("Resolve mutated the stored session's models: %v", got)
	}
}
