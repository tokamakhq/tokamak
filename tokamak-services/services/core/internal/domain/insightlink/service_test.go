package insightlink

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/clientsessions"
)

// fakeRepo answers the lookups from maps and records what Apply received.
type fakeRepo struct {
	unlinked  []Request
	stale     []Request
	byRef     map[int64]string
	sources   map[string]string
	byLaunch  map[int64]string
	byWindow  map[int64]string
	api       []APISession
	applied   []Resolution
	unlinkedN int
}

func (f *fakeRepo) Exclusive(_ context.Context, fn func(Repository) error) (bool, error) {
	return true, fn(f)
}
func (f *fakeRepo) ScanState(context.Context) (ScanCursor, ScanFrontier, error) {
	return ScanCursor{}, ScanFrontier{}, nil
}
func (f *fakeRepo) SaveScanCursor(context.Context, ScanCursor) error { return nil }
func (f *fakeRepo) Unlinked(context.Context, time.Time, int64, int) ([]Request, error) {
	f.unlinkedN++
	if f.unlinkedN > 1 {
		return nil, nil
	}
	return f.unlinked, nil
}
func (f *fakeRepo) Stale(context.Context, time.Time, time.Time, int) ([]Request, error) {
	return f.stale, nil
}
func (f *fakeRepo) RequestMatches(_ context.Context, reqs []Request) (map[int64]string, error) {
	out := map[int64]string{}
	for _, r := range reqs {
		if v, ok := f.byRef[r.ID]; ok {
			out[r.ID] = v
		}
	}
	return out, nil
}
func (f *fakeRepo) SessionSources(_ context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if v, ok := f.sources[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}
func (f *fakeRepo) LaunchMatches(_ context.Context, reqs []Request) (map[int64]string, error) {
	out := map[int64]string{}
	for _, r := range reqs {
		if v, ok := f.byLaunch[r.ID]; ok {
			out[r.ID] = v
		}
	}
	return out, nil
}
func (f *fakeRepo) WindowMatches(_ context.Context, reqs []Request, _ time.Duration) (map[int64]string, error) {
	out := map[int64]string{}
	for _, r := range reqs {
		if v, ok := f.byWindow[r.ID]; ok {
			out[r.ID] = v
		}
	}
	return out, nil
}
func (f *fakeRepo) APISessions(context.Context, []Owner, time.Time) ([]APISession, error) {
	return f.api, nil
}
func (f *fakeRepo) Apply(_ context.Context, res Resolution) error {
	f.applied = append(f.applied, res)
	return nil
}
func (f *fakeRepo) Sweep(context.Context, time.Time) (int64, error) { return 3, nil }

func TestResolveLinksStrongestEvidenceFirst(t *testing.T) {
	t0 := time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC)
	team := uint(4)
	reqs := []Request{
		// Request tier: the telemetry recorded this request id.
		{ID: 1, CreatedAt: t0, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code", UpstreamRequestID: "req_1", ClientSessionID: "sess-a", LaunchID: "L1"},
		// Session tier onto an existing telemetry session.
		{ID: 2, CreatedAt: t0.Add(time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code", ClientSessionID: "sess-a", LaunchID: "L1"},
		// Session tier with no session row yet: a request-derived row is built.
		{ID: 3, CreatedAt: t0.Add(2 * time.Minute), OrganizationID: 7, UserID: 3, TeamID: &team, APIKeyID: "k", ClientName: "codex-cli", ClientSessionID: "conv-9", Model: "gpt-5"},
		// Launch tier onto a telemetry session.
		{ID: 4, CreatedAt: t0.Add(3 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "oh-my-pi", LaunchID: "L2"},
		// Launch tier with no telemetry: the launch session is built.
		{ID: 5, CreatedAt: t0.Add(4 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "oh-my-pi", LaunchID: "L3"},
		// Window tier onto a telemetry session.
		{ID: 6, CreatedAt: t0.Add(5 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code"},
		// No identity, known client: a gap session.
		{ID: 7, CreatedAt: t0.Add(6 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "droid", Model: "m"},
		{ID: 8, CreatedAt: t0.Add(7 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "droid", Model: "m"},
		// No identity, unknown client: usage, not a session.
		{ID: 9, CreatedAt: t0.Add(8 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "", UserAgent: "python-requests/2.31"},
		// No label but a User-Agent that names the client: joins the gap session.
		{ID: 11, CreatedAt: t0.Add(8 * time.Minute), OrganizationID: 7, UserID: 3, APIKeyID: "k2", ClientName: "", UserAgent: "claude-cli/2.1.274 (external, cli)"},
		// No key at all.
		{ID: 10, CreatedAt: t0.Add(9 * time.Minute), OrganizationID: 7, UserID: 3, ClientName: "claude-code", PriorSession: "old-row"},
	}
	sessA := clientsessions.RowID(7, 3, "sess-a")
	repo := &fakeRepo{
		byRef:    map[int64]string{1: sessA},
		sources:  map[string]string{sessA: clientsessions.SourceOTel},
		byLaunch: map[int64]string{4: "tel-L2"},
		byWindow: map[int64]string{6: "tel-W"},
	}
	svc := NewService(repo, Config{}, zerolog.Nop())
	res, err := svc.Resolve(context.Background(), reqs)
	if err != nil {
		t.Fatal(err)
	}
	tiers := map[int64]Link{}
	for _, l := range res.Links {
		tiers[l.RequestID] = l
	}
	want := map[int64]Tier{1: TierRequest, 2: TierSession, 3: TierSession, 4: TierLaunch, 5: TierLaunch, 6: TierWindow, 7: TierWindow, 8: TierWindow, 9: TierNone, 10: TierNone, 11: TierWindow}
	for id, tier := range want {
		if tiers[id].Tier != tier {
			t.Errorf("request %d: tier %s, want %s", id, tiers[id].Tier, tier)
		}
	}
	if tiers[1].SessionRowID != sessA || tiers[2].SessionRowID != sessA {
		t.Fatalf("session rows: %+v %+v", tiers[1], tiers[2])
	}
	if tiers[4].SessionRowID != "tel-L2" || tiers[6].SessionRowID != "tel-W" || tiers[9].SessionRowID != "" {
		t.Fatalf("targets: %+v", tiers)
	}
	// Built sessions: conv-9 (session tier), launch:L3, one gap session for k2.
	built := map[string]APISession{}
	for _, a := range res.Sessions {
		built[a.SessionID] = a
	}
	if len(built) != 3 {
		t.Fatalf("built sessions: %+v", res.Sessions)
	}
	if c := built["conv-9"]; c.RowID != clientsessions.RowID(7, 3, "conv-9") || c.ClientName != "codex-cli" || c.TeamID == nil || *c.TeamID != 4 || len(c.Models) != 1 || c.Models[0] != "gpt-5" {
		t.Fatalf("conv-9: %+v", c)
	}
	if l := built["launch:L3"]; l.LaunchID != "L3" || l.ClientName != "oh-my-pi" || tiers[5].SessionRowID != l.RowID {
		t.Fatalf("launch session: %+v", l)
	}
	var gap APISession
	for id, a := range built {
		if len(id) > 4 && id[:4] == GapSessionPrefix {
			gap = a
		}
	}
	if gap.SessionID == "" || gap.APIKeyID != "k2" || !gap.StartedAt.Equal(t0.Add(6*time.Minute)) || !gap.LastSeenAt.Equal(t0.Add(8*time.Minute)) || tiers[7].SessionRowID != gap.RowID || tiers[8].SessionRowID != gap.RowID || tiers[11].SessionRowID != gap.RowID {
		t.Fatalf("gap session: %+v links %+v %+v", gap, tiers[7], tiers[8])
	}
	// Touched covers new targets and the prior session of a re-evaluated row.
	touched := map[string]bool{}
	for _, id := range res.Touched {
		touched[id] = true
	}
	for _, id := range []string{sessA, "tel-L2", "tel-W", "old-row", gap.RowID} {
		if !touched[id] {
			t.Fatalf("not touched: %s (%v)", id, res.Touched)
		}
	}
}

func TestRunOnceBackfillsThenReevaluatesThenSweeps(t *testing.T) {
	t0 := time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC)
	repo := &fakeRepo{
		unlinked: []Request{{ID: 1, CreatedAt: t0, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code"}},
		stale:    []Request{{ID: 2, CreatedAt: t0, OrganizationID: 7, UserID: 3, APIKeyID: "k", ClientName: "claude-code", PriorSession: "p"}},
		byWindow: map[int64]string{2: "tel"},
	}
	svc := NewService(repo, Config{Batch: 10}, zerolog.Nop())
	svc.now = func() time.Time { return t0.Add(time.Hour) }
	stats, err := svc.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Linked != 1 || stats.Reevaluated != 1 || stats.Swept != 3 || stats.ByTier[TierWindow] != 2 {
		t.Fatalf("stats: %+v", stats)
	}
	if len(repo.applied) != 2 || repo.applied[1].Links[0].SessionRowID != "tel" || repo.applied[1].Touched[0] != "p" {
		t.Fatalf("applied: %+v", repo.applied)
	}
}

func TestSessionizeSplitsOnSilenceAndContinuesExistingSessions(t *testing.T) {
	t0 := time.Date(2026, 9, 18, 9, 0, 0, 0, time.UTC)
	o := Owner{OrganizationID: 7, UserID: 3, APIKeyID: "k"}
	mk := func(id int64, at time.Time) Request {
		return Request{ID: id, CreatedAt: at, OrganizationID: o.OrganizationID, UserID: o.UserID, APIKeyID: o.APIKeyID, ClientName: "claude-code"}
	}
	gap := 30 * time.Minute
	reqs := []Request{mk(1, t0), mk(2, t0.Add(10*time.Minute)), mk(3, t0.Add(29*time.Minute)),
		mk(4, t0.Add(65*time.Minute)), // 36 minutes of silence: a new session
		mk(5, t0.Add(70*time.Minute)),
		// another owner interleaved
		{ID: 6, CreatedAt: t0.Add(5 * time.Minute), OrganizationID: 7, UserID: 9, APIKeyID: "k", ClientName: "codex-cli"},
	}
	out := Sessionize(reqs, nil, gap)
	if len(out) != 3 {
		t.Fatalf("sessions: %d %+v", len(out), out)
	}
	ids := map[int64]string{}
	for _, s := range out {
		for _, r := range s.Requests {
			ids[r.ID] = s.SessionID
		}
		if len(s.SessionID) != len(GapSessionPrefix)+24 {
			t.Fatalf("session id shape: %q", s.SessionID)
		}
	}
	if ids[1] != ids[2] || ids[2] != ids[3] || ids[3] == ids[4] || ids[4] != ids[5] || ids[6] == ids[1] {
		t.Fatalf("grouping: %+v", ids)
	}
	// Stable: the same requests name the same sessions on a second pass.
	again := Sessionize(reqs, nil, gap)
	if again[0].SessionID != out[0].SessionID {
		t.Fatal("session id not stable")
	}
	// An existing session is continued when the new request is within the gap
	// of its window, and a request beyond it opens a new one.
	existing := []APISession{{SessionID: out[1].SessionID, OrganizationID: 7, UserID: 3, APIKeyID: "k", StartedAt: t0.Add(65 * time.Minute), LastSeenAt: t0.Add(70 * time.Minute)}}
	next := Sessionize([]Request{mk(7, t0.Add(90*time.Minute)), mk(8, t0.Add(150*time.Minute))}, existing, gap)
	if len(next) != 2 || next[0].SessionID != out[1].SessionID || next[1].SessionID == out[1].SessionID {
		t.Fatalf("continuation: %+v", next)
	}
}
