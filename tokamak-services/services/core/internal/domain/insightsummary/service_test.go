package insightsummary

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type fakeStore struct {
	facts     *SessionFacts
	captures  []Capture
	tools     []ToolEvent
	previous  *SessionSummary
	put       *SessionSummary
	consumed  []int64
	sessions  []SessionForDigest
	digest    *Digest
	putD      *Digest
	pending   []PendingSession
	filter    PendingFilter
	adoptions int
	noPrompts bool
	mu        sync.Mutex
	days      map[string]*DayDigest
	putDays   []*DayDigest
}

func (f *fakeStore) ClaimSession(_ context.Context, req ClaimRequest) (*SessionClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filter = req.Filter
	id := req.SessionID
	if id == "" {
		if len(f.pending) == 0 {
			return nil, nil
		}
		id = f.pending[0].SessionID
		f.pending = f.pending[1:]
	}
	if f.facts == nil || len(f.captures) == 0 {
		return nil, nil
	}
	return &SessionClaim{SessionID: id, OrganizationID: f.facts.OrganizationID, UserID: f.facts.UserID, Token: req.Token, Fence: 1, Attempt: 1}, nil
}
func (f *fakeStore) RenewSessionClaim(context.Context, SessionClaim, time.Duration) (bool, error) {
	return true, nil
}
func (f *fakeStore) ReleaseSessionClaim(context.Context, SessionClaim, time.Duration) (bool, error) {
	return true, nil
}
func (f *fakeStore) SessionFacts(context.Context, string) (*SessionFacts, error) { return f.facts, nil }
func (f *fakeStore) Captures(context.Context, string) ([]Capture, error)         { return f.captures, nil }
func (f *fakeStore) ToolEvents(context.Context, *SessionFacts) ([]ToolEvent, error) {
	return f.tools, nil
}
func (f *fakeStore) PutSessionSummary(_ context.Context, _ SessionClaim, s *SessionSummary, ids []int64) error {
	f.put, f.consumed = s, ids
	return nil
}
func (f *fakeStore) GetSessionSummary(context.Context, uint, string) (*SessionSummary, error) {
	return f.previous, nil
}
func (f *fakeStore) SessionsForDigest(context.Context, DigestRequest) ([]SessionForDigest, error) {
	return f.sessions, nil
}
func (f *fakeStore) GetDigest(context.Context, DigestRequest) (*Digest, error) { return f.digest, nil }
func (f *fakeStore) GetDayDigests(_ context.Context, _ DigestRequest, days []string) (map[string]*DayDigest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]*DayDigest{}
	for _, d := range days {
		if c := f.days[d]; c != nil {
			cp := *c
			out[d] = &cp
		}
	}
	return out, nil
}
func (f *fakeStore) PutDayDigest(_ context.Context, d *DayDigest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.days == nil {
		f.days = map[string]*DayDigest{}
	}
	cp := *d
	// The database keeps microseconds; so does the fake.
	cp.GeneratedAt = cp.GeneratedAt.Truncate(time.Microsecond)
	f.days[d.Day] = &cp
	f.putDays = append(f.putDays, &cp)
	return nil
}
func (f *fakeStore) PutDigest(_ context.Context, d *Digest) error            { f.putD = d; return nil }
func (f *fakeStore) SweepCaptures(context.Context, time.Time) (int64, error) { return 0, nil }
func (f *fakeStore) PromptsWaiting(context.Context, uint, string) (bool, error) {
	return !f.noPrompts, nil
}
func (f *fakeStore) AdoptRequestPrompts(context.Context) (int, error) { f.adoptions++; return 0, nil }

type fakeGen struct {
	system, user string
	answer       string
	err          error
	calls        int
	org          uint
	// noModel lists organizations the generator has no model for.
	noModel map[uint]bool
	// requireOrgModel is what RequiresOrganizationModel answers.
	requireOrgModel bool
	// answerFor, when set, picks the answer from the prompt; the digest tests
	// use it to answer day and period calls differently.
	answerFor func(system, user string) string
	// Day and period calls run concurrently; these are counted under mu.
	mu                    sync.Mutex
	dayCalls, periodCalls int
	dayUsers              map[string]string
	periodUser            string
}

func (g *fakeGen) Complete(_ context.Context, org uint, system, user string) (string, string, error) {
	if g.noModel[org] {
		return "", "", ErrNoModel
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.org, g.system, g.user = org, system, user
	switch system {
	case daySystemPrompt:
		g.dayCalls++
		if g.dayUsers == nil {
			g.dayUsers = map[string]string{}
		}
		g.dayUsers[user[strings.Index(user, "Day: ")+5:][:10]] = user
	case periodSystemPrompt:
		g.periodCalls++
		g.periodUser = user
	}
	if g.err != nil {
		return "", "", g.err
	}
	if g.answerFor != nil {
		return g.answerFor(system, user), "test-model", nil
	}
	return g.answer, "test-model", nil
}
func (g *fakeGen) Available(_ context.Context, org uint) bool { return !g.noModel[org] }
func (g *fakeGen) RequiresOrganizationModel() bool            { return g.requireOrgModel }

var t0 = time.Date(2026, 9, 17, 22, 0, 0, 0, time.UTC)

func fixture() (*fakeStore, *fakeGen, *Service) {
	store := &fakeStore{
		facts: &SessionFacts{SessionID: "s1", OrganizationID: 1, UserID: 23, Client: "claude-code", Models: []string{"opus-5"}, StartedAt: t0, LastSeenAt: t0.Add(time.Hour), Prompts: 3, Commits: 1},
		captures: []Capture{
			{ID: 1, OccurredAt: t0.Add(1 * time.Minute), Prompt: "Why does the platform aggregate double count? API_KEY=sk-live-SECRET"},
			{ID: 2, OccurredAt: t0.Add(20 * time.Minute), Prompt: "Write a failing test for it"},
			{ID: 3, OccurredAt: t0.Add(40 * time.Minute), Prompt: strings.Repeat("x", MaxPromptChars+500)},
		},
		tools: []ToolEvent{{At: t0.Add(2 * time.Minute), Tool: "Read"}, {At: t0.Add(3 * time.Minute), Tool: "Read"}, {At: t0.Add(21 * time.Minute), Tool: "Write"}, {At: t0.Add(41 * time.Minute), Tool: "Bash"}},
	}
	gen := &fakeGen{answer: "```json\n" + `{"summary":"Fixed a double count in the platform aggregate.","themes":["Insights Aggregate","go tests","insights aggregate"],"requests":[{"i":1,"summary":"Asked why the aggregate double counts.","outcome":"read the fold"},{"i":2,"summary":"Requested a failing test."},{"i":9,"summary":"bogus index"}]}` + "\n```"}
	svc := NewService(store, gen, zerolog.Nop())
	svc.now = func() time.Time { return t0.Add(2 * time.Hour) }
	return store, gen, svc
}

func TestSummarizeSessionBuildsPromptGroupsToolsAndConsumesCaptures(t *testing.T) {
	store, gen, svc := fixture()
	if err := svc.SummarizeSession(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if gen.calls != 1 || gen.org != 1 || !strings.Contains(gen.system, "ONE JSON object") {
		t.Fatalf("generator not called for the session's organization with the session instruction: %d org=%d %q", gen.calls, gen.org, gen.system[:40])
	}
	// The prompt carries the asks, the tools used and the outcome in words,
	// and bounds a long prompt.
	for _, want := range []string{"[1] 22:01", "double count", "tools used after this prompt: Read", "[2] 22:20", "Write", "[3] 22:40", "Bash", "made commits"} {
		if !strings.Contains(gen.user, want) {
			t.Fatalf("prompt missing %q:\n%s", want, gen.user)
		}
	}
	// Activity counters never reach the model: it echoes numbers it is given.
	for _, banned := range []string{"×", "API calls", "API errors", "active minutes", "3 prompts", "1 commits"} {
		if strings.Contains(gen.user, banned) {
			t.Fatalf("prompt leaks activity counter %q:\n%s", banned, gen.user)
		}
	}
	if strings.Count(gen.user, "x") > MaxPromptChars+50 {
		t.Fatal("long prompt was not clipped")
	}
	got := store.put
	if got == nil || got.Summary != "Fixed a double count in the platform aggregate." || got.Model != "test-model" {
		t.Fatalf("summary not stored: %+v", got)
	}
	// Themes are lowercased and deduplicated in the model's order.
	if strings.Join(got.Themes, "|") != "insights aggregate|go tests" {
		t.Fatalf("themes = %v", got.Themes)
	}
	// One line per prompt, in time order, tools attached, bogus index ignored,
	// the skipped prompt given a generic line.
	if len(got.Requests) != 3 || got.PromptsCovered != 3 {
		t.Fatalf("requests = %+v", got.Requests)
	}
	if got.Requests[0].Summary != "Asked why the aggregate double counts." || got.Requests[0].Tools["Read"] != 2 || got.Requests[0].Outcome != "read the fold" {
		t.Fatalf("request 1 = %+v", got.Requests[0])
	}
	if got.Requests[1].Tools["Write"] != 1 || got.Requests[2].Summary != "A request the summary did not describe." || got.Requests[2].Tools["Bash"] != 1 {
		t.Fatalf("requests 2/3 = %+v %+v", got.Requests[1], got.Requests[2])
	}
	// The captures that fed the summary are consumed in the same write.
	if len(store.consumed) != 3 || store.consumed[0] != 1 || store.consumed[2] != 3 {
		t.Fatalf("consumed = %v", store.consumed)
	}
	// Nothing stored quotes the prompt.
	for _, r := range got.Requests {
		if strings.Contains(r.Summary, "SECRET") || strings.Contains(r.Outcome, "SECRET") {
			t.Fatal("prompt text leaked into the summary")
		}
	}
}

func TestSummarizeSessionFoldsInThePreviousSummary(t *testing.T) {
	store, gen, svc := fixture()
	store.previous = &SessionSummary{Summary: "Earlier: read the routing code.", Requests: []RequestSummary{{At: t0.Add(-time.Hour), Summary: "Asked to browse the router."}}}
	if err := svc.SummarizeSession(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gen.user, "Earlier summary of this same session") {
		t.Fatal("previous summary not offered to the model")
	}
	if len(store.put.Requests) != 4 || store.put.Requests[0].Summary != "Asked to browse the router." {
		t.Fatalf("earlier request lines lost: %+v", store.put.Requests)
	}
}

func TestSummarizeSessionRefusesBadModelOutputAndKeepsCaptures(t *testing.T) {
	store, gen, svc := fixture()
	gen.answer = "Sorry, I cannot help with that."
	if err := svc.SummarizeSession(context.Background(), "s1"); err == nil || store.put != nil {
		t.Fatalf("non-JSON output accepted: %v %+v", err, store.put)
	}
	gen.answer = `{"summary":"","themes":[]}`
	if err := svc.SummarizeSession(context.Background(), "s1"); err == nil || store.put != nil {
		t.Fatal("empty summary accepted")
	}
	gen.err = errors.New("upstream 429")
	if err := svc.SummarizeSession(context.Background(), "s1"); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("generator error swallowed: %v", err)
	}
	if store.consumed != nil {
		t.Fatal("captures consumed although no summary was written")
	}
}

func TestSummarizeSessionWithoutCapturesOrGeneratorIsANoOp(t *testing.T) {
	store, gen, svc := fixture()
	store.captures = nil
	if err := svc.SummarizeSession(context.Background(), "s1"); err != nil || gen.calls != 0 {
		t.Fatalf("empty session called the model: %v %d", err, gen.calls)
	}
	off := NewService(store, nil, zerolog.Nop())
	if off.Enabled() {
		t.Fatal("service with no generator reports enabled")
	}
	if err := off.SummarizeSession(context.Background(), "s1"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("disabled service: %v", err)
	}
	if _, err := off.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0, End: t0.Add(time.Hour)}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("disabled digest: %v", err)
	}
	if n, err := off.SummarizePending(context.Background()); n != 0 || err != nil {
		t.Fatalf("disabled sweep did work: %d %v", n, err)
	}
}

func TestSummarizePendingContinuesPastOneFailure(t *testing.T) {
	store := newOwnershipStore()
	store.add("a-failing", 1, 1)
	store.add("b-healthy", 2, 2)
	gen := &ownershipGen{complete: func(_ context.Context, org uint, _ int) (string, error) {
		if org == 1 {
			return "", errors.New("boom")
		}
		return ownershipAnswer, nil
	}}
	n, err := ownershipService(store, gen).SummarizePending(context.Background())
	if err != nil || n != 1 || gen.count(1) != 1 || gen.count(2) != 1 {
		t.Fatalf("sweep = %d %v calls=%d/%d", n, err, gen.count(1), gen.count(2))
	}
}

func TestSummarizeSessionWithoutAModelForTheOrganizationKeepsCaptures(t *testing.T) {
	store, gen, svc := fixture()
	gen.noModel = map[uint]bool{1: true}
	if svc.EnabledFor(context.Background(), 1) || !svc.EnabledFor(context.Background(), 2) || !svc.Enabled() {
		t.Fatal("EnabledFor must follow the generator's per-organization answer while Enabled stays true")
	}
	err := svc.SummarizeSession(context.Background(), "s1")
	if !errors.Is(err, ErrNoModel) || store.put != nil || store.consumed != nil || gen.calls != 0 {
		t.Fatalf("no-model session: %v put=%+v consumed=%v calls=%d", err, store.put, store.consumed, gen.calls)
	}
	// The sweep treats it as "not yet", not as a failure, and hands the
	// generator's answer about deployment defaults to the store as the filter.
	gen.requireOrgModel = true
	store.pending = []PendingSession{{SessionID: "s1", OrganizationID: 1}}
	n, err := svc.SummarizePending(context.Background())
	if err != nil || n != 0 || !store.filter.RequireOrganizationModel {
		t.Fatalf("sweep = %d %v filter=%+v", n, err, store.filter)
	}
	// A digest that would need the model reports the same condition.
	store.sessions = []SessionForDigest{{SessionSummary: SessionSummary{SessionID: "a", Summary: "earlier", GeneratedAt: t0}, StartedAt: t0, Prompts: 1}}
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0.Add(-24 * time.Hour), End: t0}); !errors.Is(err, ErrNoModel) {
		t.Fatalf("digest without a model: %v", err)
	}
}

// digestGen answers day and period calls differently and counts each kind.
// Day calls see only the sessions of one day, so the answer names the day
// found in the prompt.
func digestGen(gen *fakeGen) {
	gen.answerFor = func(system, user string) string {
		if system == daySystemPrompt {
			day := user[strings.Index(user, "Day: ")+5:][:10]
			return `{"headline":"Work on ` + day + `.","bullets":["- Fixed the aggregate for ` + day + `.","Fixed the aggregate for ` + day + `.","Wrote a failing test."],"themes":["Insights Aggregate","rollback"]}`
		}
		return `{"headline":"Two threads of work.","highlights":[{"title":"Aggregate fix","detail":"Fixed a double count.","who":["James Dam","Jan","James Dam"],"days":["2026-09-17","2026-01-01","2026-09-16"]},{"title":"","detail":"dropped"},{"title":"Rollback","detail":"A rollback path.","who":["Long"],"days":["2026-09-16"]}],"themes":["insights aggregate","rollback","something new"]}`
	}
}

func digestSessions(day time.Time) []SessionForDigest {
	return []SessionForDigest{
		{SessionSummary: SessionSummary{SessionID: "a", UserID: 1, Summary: "Fixed the aggregate.", Themes: []string{"insights aggregate"}, GeneratedAt: day.Add(10 * time.Hour)}, UserName: "James Dam", TeamName: "Jan", Repository: "tokamakhq/tokamak", StartedAt: day.Add(9 * time.Hour), Prompts: 9, Commits: 3, PullRequests: 1, LinesAdded: 40, ActiveSeconds: 3600},
		{SessionSummary: SessionSummary{SessionID: "b", UserID: 2}, UserName: "Ash", TeamName: "Brain", StartedAt: day.Add(11 * time.Hour), Prompts: 4, ActiveSeconds: 7200},
		{SessionSummary: SessionSummary{SessionID: "c", UserID: 3, Summary: "Rollback path.", Themes: []string{"rollback"}, GeneratedAt: day.Add(-10 * time.Hour)}, UserName: "Long", TeamName: "Robot Control", StartedAt: day.Add(-20 * time.Hour), Prompts: 12, Commits: 2},
		// Started before the window, ran into it: counted on the first day.
		{SessionSummary: SessionSummary{SessionID: "d", UserID: 3}, UserName: "Long", TeamName: "Robot Control", StartedAt: day.Add(-30 * 24 * time.Hour), Prompts: 1},
		// A day with sessions and no summary at all.
		{SessionSummary: SessionSummary{SessionID: "e", UserID: 2}, UserName: "Ash", TeamName: "Brain", StartedAt: day.Add(-2*24*time.Hour + time.Hour), Prompts: 2, Commits: 1},
	}
}

func TestDigestBuildsDayTextsThenThePeriodAndCachesBoth(t *testing.T) {
	store, gen, svc := fixture()
	digestGen(gen)
	day := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	// Nanoseconds on the clock: the cache must survive the database dropping them.
	svc.now = func() time.Time { return day.Add(14*time.Hour + 123456789*time.Nanosecond) }
	store.sessions = digestSessions(day)
	req := DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: day.Add(-6 * 24 * time.Hour).Add(5 * time.Hour), End: day.Add(23 * time.Hour)}
	d, err := svc.Digest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Window on day edges; totals over every session in it.
	if !d.Period.StartDate.Equal(day.Add(-6*24*time.Hour)) || !d.Period.EndDate.Equal(day.Add(24*time.Hour)) {
		t.Fatalf("period not on day edges: %v", d.Period)
	}
	if !d.Fresh || d.Stale || d.Sessions != 5 || d.SummarisedSessions != 2 || d.Prompts != 28 || d.Model != "test-model" {
		t.Fatalf("digest counts: %+v", d)
	}
	// Two day calls (the two days with summaries) and one period call.
	if gen.dayCalls != 2 || gen.periodCalls != 1 || len(store.putDays) != 2 {
		t.Fatalf("calls day=%d period=%d stored=%d", gen.dayCalls, gen.periodCalls, len(store.putDays))
	}
	// Days newest first; the early session lands on the window's first day.
	dates := []string{}
	for _, l := range d.ByDay {
		dates = append(dates, l.Date)
	}
	if strings.Join(dates, ",") != "2026-09-17,2026-09-16,2026-09-15,2026-09-11" {
		t.Fatalf("days = %v", dates)
	}
	today := d.ByDay[0]
	if today.Status != DayLive || today.Headline != "Work on 2026-09-17." || today.Summary != today.Headline || len(today.Bullets) != 2 || today.Bullets[0] != "Fixed the aggregate for 2026-09-17." {
		t.Fatalf("today text = %+v", today)
	}
	if today.Sessions != 2 || today.SummarisedSessions != 1 || today.People != 2 || today.Commits != 3 || today.PullRequests != 1 || today.LinesAdded != 40 || today.ActiveSeconds != 10800 {
		t.Fatalf("today counters = %+v", today)
	}
	// Most active first (by active time), teams by session count then name.
	if len(today.TopPeople) != 2 || today.TopPeople[0].Name != "Ash" || today.TopPeople[0].Team != "Brain" || strings.Join(today.Teams, ",") != "Brain,Jan" {
		t.Fatalf("today people/teams = %+v %v", today.TopPeople, today.Teams)
	}
	if !strings.Contains(gen.dayUsers["2026-09-17"], "1 of the day's 2 sessions have a summary") || !strings.Contains(gen.dayUsers["2026-09-17"], "James Dam (Jan) · tokamakhq/tokamak") || strings.Contains(gen.dayUsers["2026-09-17"], "Rollback path") {
		t.Fatalf("day prompt:\n%s", gen.dayUsers["2026-09-17"])
	}
	// Yesterday has ended and settled: final.
	if d.ByDay[1].Status != DayFinal || d.ByDay[1].Headline == "" {
		t.Fatalf("yesterday = %+v", d.ByDay[1])
	}
	// A day with sessions but no summary carries counters and no text.
	if d.ByDay[2].Status != DayUnsummarised || d.ByDay[2].Headline != "" || d.ByDay[2].Commits != 1 || d.ByDay[2].Bullets == nil {
		t.Fatalf("unsummarised day = %+v", d.ByDay[2])
	}
	// The period is written from the day texts, oldest day first.
	if !strings.Contains(gen.periodUser, "## 2026-09-16 Wed") || strings.Index(gen.periodUser, "2026-09-16 Wed") > strings.Index(gen.periodUser, "2026-09-17 Thu") || !strings.Contains(gen.periodUser, "most active: Ash (Brain), James Dam (Jan)") {
		t.Fatalf("period prompt:\n%s", gen.periodUser)
	}
	if d.Headline != "Two threads of work." || d.Summary != d.Headline || len(d.Highlights) != 2 {
		t.Fatalf("period = %+v", d)
	}
	// Highlights keep known days only, newest first, and de-duplicate names.
	if h := d.Highlights[0]; strings.Join(h.Days, ",") != "2026-09-17,2026-09-16" || strings.Join(h.Who, ",") != "James Dam,Jan" {
		t.Fatalf("highlight = %+v", h)
	}
	if len(d.Themes) != 3 || d.Themes[0] != (Theme{Label: "insights aggregate", Sessions: 1}) || d.Themes[2] != (Theme{Label: "something new", Sessions: 0}) {
		t.Fatalf("themes = %+v", d.Themes)
	}
	if store.putD == nil || store.putD.SourceFingerprint == "" {
		t.Fatal("period not cached with its fingerprint")
	}

	// Read again, past DigestMinAge: both layers come from the cache.
	store.digest = store.putD
	gen.dayCalls, gen.periodCalls = 0, 0
	svc.now = func() time.Time { return day.Add(14*time.Hour + 5*time.Minute) }
	again, err := svc.Digest(context.Background(), req)
	if err != nil || again.Fresh || gen.dayCalls != 0 || gen.periodCalls != 0 || again.Headline != "Two threads of work." || again.ByDay[0].Headline == "" {
		t.Fatalf("cache miss: %v fresh=%v day=%d period=%d %+v", err, again.Fresh, gen.dayCalls, gen.periodCalls, again)
	}
	// A session joining today without a summary changes counters only.
	store.sessions = append(store.sessions, SessionForDigest{SessionSummary: SessionSummary{SessionID: "f", UserID: 4}, UserName: "Mimi", StartedAt: day.Add(13 * time.Hour), Prompts: 3})
	svc.now = func() time.Time { return day.Add(15 * time.Hour) }
	again, err = svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != 0 || gen.periodCalls != 0 || again.ByDay[0].Sessions != 3 || again.ByDay[0].People != 3 {
		t.Fatalf("unsummarised join regenerated: %v day=%d period=%d %+v", err, gen.dayCalls, gen.periodCalls, again.ByDay[0])
	}
	// A newly summarised session today rewrites today (past DayMinAge) and
	// then the period, because the day text it read changed.
	store.sessions[5].Summary, store.sessions[5].GeneratedAt = "Design sync.", day.Add(15*time.Hour)
	again, err = svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != 1 || gen.periodCalls != 1 || !again.Fresh || again.ByDay[0].SummarisedSessions != 2 {
		t.Fatalf("newly summarised session ignored: %v day=%d period=%d", err, gen.dayCalls, gen.periodCalls)
	}
	if _, ok := gen.dayUsers["2026-09-16"]; !ok || store.putDays[len(store.putDays)-1].Day != "2026-09-17" {
		t.Fatalf("the wrong day was rewritten: %+v", store.putDays[len(store.putDays)-1])
	}
}

func TestDigestNeverRewritesAFinishedDay(t *testing.T) {
	store, gen, svc := fixture()
	digestGen(gen)
	day := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return day.Add(14 * time.Hour) }
	store.sessions = digestSessions(day)
	req := DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: day.Add(-6 * 24 * time.Hour), End: day.Add(23 * time.Hour)}
	if _, err := svc.Digest(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	store.digest = store.putD
	gen.dayCalls, gen.periodCalls = 0, 0
	yesterday := store.days["2026-09-16"].GeneratedAt

	// Regenerate rewrites today and the period, never a finished day.
	req.Regenerate = true
	svc.now = func() time.Time { return day.Add(14*time.Hour + 30*time.Second) }
	d, err := svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != 1 || gen.periodCalls != 1 || !store.days["2026-09-16"].GeneratedAt.Equal(yesterday) || d.ByDay[1].Status != DayFinal {
		t.Fatalf("regenerate: %v day=%d period=%d", err, gen.dayCalls, gen.periodCalls)
	}
	req.Regenerate = false
	store.digest = store.putD
	gen.dayCalls, gen.periodCalls = 0, 0

	// A finished day's summary re-folded later changes nothing.
	store.sessions[2].GeneratedAt = day.Add(13 * time.Hour)
	svc.now = func() time.Time { return day.Add(20 * time.Hour) }
	if _, err := svc.Digest(context.Background(), req); err != nil || gen.dayCalls != 0 || gen.periodCalls != 0 {
		t.Fatalf("re-folded summary rewrote a finished day: %v day=%d period=%d", err, gen.dayCalls, gen.periodCalls)
	}
	// A session of that day newly summarised does rewrite it, once.
	store.sessions[4].StartedAt = day.Add(-20 * time.Hour)
	store.sessions[4].Summary, store.sessions[4].GeneratedAt = "Late summary.", day.Add(19*time.Hour)
	d, err = svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != 1 || !strings.Contains(gen.dayUsers["2026-09-16"], "2 of the day's 2 sessions") || d.ByDay[1].SummarisedSessions != 2 {
		t.Fatalf("newly summarised finished day: %v day=%d", err, gen.dayCalls)
	}
}

func TestDigestServesCachedTextWhenGenerationFails(t *testing.T) {
	store, gen, svc := fixture()
	digestGen(gen)
	day := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return day.Add(14 * time.Hour) }
	store.sessions = digestSessions(day)
	req := DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: day.Add(-6 * 24 * time.Hour), End: day.Add(23 * time.Hour)}

	// Nothing cached and the model is down: the digest still answers, with
	// every counter, an Error, and the days marked failed.
	gen.err = errors.New("provider-apikey-get-error")
	d, err := svc.Digest(context.Background(), req)
	if err != nil || !d.Stale || d.Error == "" || d.Headline != "" || d.ByDay[0].Status != DayFailed || d.ByDay[0].Sessions != 2 || d.ByDay[2].Status != DayUnsummarised {
		t.Fatalf("cold failure: %v %+v", err, d)
	}
	// Written once, then the model fails again on a regenerate: the earlier
	// text stays on the page, marked stale, with no Error.
	gen.err = nil
	if _, err := svc.Digest(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	store.digest = store.putD
	gen.err = errors.New("upstream 503")
	req.Regenerate = true
	svc.now = func() time.Time { return day.Add(15 * time.Hour) }
	d, err = svc.Digest(context.Background(), req)
	if err != nil || !d.Stale || d.Error != "" || d.Headline != "Two threads of work." || d.ByDay[0].Headline != "Work on 2026-09-17." || d.ByDay[0].Status != DayLive {
		t.Fatalf("warm failure: %v %+v", err, d)
	}
	// No model for the organization is still the handler's 503.
	gen.noModel = map[uint]bool{1: true}
	if _, err := svc.Digest(context.Background(), req); !errors.Is(err, ErrNoModel) && err != nil {
		t.Fatalf("no model: %v", err)
	}
}

func TestDigestFollowsTheReadersCalendar(t *testing.T) {
	store, gen, svc := fixture()
	digestGen(gen)
	svc.now = func() time.Time { return time.Date(2026, 9, 18, 6, 0, 0, 0, time.UTC) }
	// 20:00Z on the 17th is 03:00 on the 18th at UTC+7.
	store.sessions = []SessionForDigest{{SessionSummary: SessionSummary{SessionID: "a", UserID: 1, Summary: "Night work.", GeneratedAt: time.Date(2026, 9, 17, 21, 0, 0, 0, time.UTC)}, UserName: "Casey", StartedAt: time.Date(2026, 9, 17, 20, 0, 0, 0, time.UTC), Prompts: 3}}
	req := DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, TZOffsetMinutes: 420, Start: time.Date(2026, 9, 11, 17, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 18, 16, 59, 0, 0, time.UTC)}
	d, err := svc.Digest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Local day edges: 17:00Z the day before.
	if !d.Period.StartDate.Equal(time.Date(2026, 9, 11, 17, 0, 0, 0, time.UTC)) || !d.Period.EndDate.Equal(time.Date(2026, 9, 18, 17, 0, 0, 0, time.UTC)) || d.TZOffsetMinutes != 420 {
		t.Fatalf("local window: %v tz=%d", d.Period, d.TZOffsetMinutes)
	}
	if len(d.ByDay) != 1 || d.ByDay[0].Date != "2026-09-18" || d.ByDay[0].Status != DayLive || store.putDays[0].TZOffsetMinutes != 420 {
		t.Fatalf("local day: %+v", d.ByDay)
	}
	// An absurd offset is clamped rather than trusted.
	req.TZOffsetMinutes = 100000
	if d, err := svc.Digest(context.Background(), req); err != nil || d.TZOffsetMinutes != MaxTZOffsetMinutes {
		t.Fatalf("offset not clamped: %v %d", err, d.TZOffsetMinutes)
	}
}

func TestDigestBoundsDayGenerationsPerRead(t *testing.T) {
	store, gen, svc := fixture()
	digestGen(gen)
	end := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return end.Add(12 * time.Hour) }
	for i := 0; i < MaxDayGenerations+6; i++ {
		at := end.Add(-time.Duration(i)*24*time.Hour + time.Hour)
		store.sessions = append(store.sessions, SessionForDigest{SessionSummary: SessionSummary{SessionID: fmt.Sprint(i), UserID: 1, Summary: "work", GeneratedAt: at.Add(time.Hour)}, UserName: "A", StartedAt: at, Prompts: 1})
	}
	req := DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: end.Add(-30 * 24 * time.Hour), End: end.Add(23 * time.Hour)}
	d, err := svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != MaxDayGenerations {
		t.Fatalf("day calls = %d (%v)", gen.dayCalls, err)
	}
	// The newest days are written first; the oldest wait as pending.
	if d.ByDay[0].Headline == "" || d.ByDay[MaxDayGenerations-1].Headline == "" || d.ByDay[MaxDayGenerations].Status != DayPending || d.ByDay[len(d.ByDay)-1].Status != DayPending {
		t.Fatalf("generation order: first=%+v boundary=%+v", d.ByDay[0], d.ByDay[MaxDayGenerations])
	}
	// The next read fills the rest.
	store.digest = store.putD
	gen.dayCalls = 0
	svc.now = func() time.Time { return end.Add(12*time.Hour + 2*time.Minute) }
	d, err = svc.Digest(context.Background(), req)
	if err != nil || gen.dayCalls != 6 || d.ByDay[len(d.ByDay)-1].Status != DayFinal {
		t.Fatalf("second read day calls = %d (%v)", gen.dayCalls, err)
	}
}

func TestDigestValidatesScopeAndWindow(t *testing.T) {
	_, _, svc := fixture()
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: "project", Start: t0, End: t0.Add(time.Hour)}); !errors.Is(err, ErrScope) {
		t.Fatalf("scope: %v", err)
	}
	// A future end clamps to now first; a window wider than retention is refused.
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0.Add(-100 * 24 * time.Hour), End: t0}); !errors.Is(err, ErrWindow) {
		t.Fatalf("window: %v", err)
	}
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0, End: t0}); !errors.Is(err, ErrWindow) {
		t.Fatalf("empty window: %v", err)
	}
	// The bound applies to the day-edged window that is actually used: a full
	// 92-day request from mid-day expands by under a day and is answered; one
	// that expands past the slack is refused.
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0.Add(-MaxWindow), End: t0}); err != nil {
		t.Fatalf("92-day window refused after expansion: %v", err)
	}
	if _, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeOrg, Start: t0.Add(-MaxWindow - 25*time.Hour), End: t0}); !errors.Is(err, ErrWindow) {
		t.Fatalf("window past the expansion slack accepted: %v", err)
	}
}

func TestDigestWithNothingSummarisedSkipsTheModel(t *testing.T) {
	store, gen, svc := fixture()
	store.sessions = []SessionForDigest{{SessionSummary: SessionSummary{SessionID: "b"}, StartedAt: t0, Prompts: 4, Commits: 2}}
	d, err := svc.Digest(context.Background(), DigestRequest{OrganizationID: 1, ScopeKind: ScopeMember, ScopeID: 23, Start: t0.Add(-24 * time.Hour), End: t0})
	if err != nil || gen.calls != 0 || d.Summary != "" || d.Sessions != 1 || d.SummarisedSessions != 0 || len(d.ByDay) != 1 || d.ByDay[0].Status != DayUnsummarised || d.ByDay[0].Commits != 2 {
		t.Fatalf("empty digest: %v calls=%d %+v", err, gen.calls, d)
	}
}

func TestExtractJSONTolerancesAndClip(t *testing.T) {
	for _, raw := range []string{`{"a":1}`, "Here you go:\n```json\n{\"a\":1}\n```\nDone.", "  {\"a\":1}  "} {
		if got, err := extractJSON(raw); err != nil || got != `{"a":1}` {
			t.Fatalf("extract %q -> %q %v", raw, got, err)
		}
	}
	if _, err := extractJSON("no object here"); err == nil {
		t.Fatal("accepted text without an object")
	}
	if got := clip("héllo", 2); got != "h" {
		t.Fatalf("clip cut inside a rune: %q", got)
	}
}

// A missing summary says whether one is coming: prompts captured or staged
// keep it pending; none at all means nothing will ever be written.
func TestSessionSummaryTellsPendingFromNoPrompts(t *testing.T) {
	store, _, svc := fixture()
	store.previous = nil
	if _, err := svc.SessionSummary(context.Background(), 1, "s1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("prompts waiting: %v, want ErrNotFound", err)
	}
	store.noPrompts = true
	if _, err := svc.SessionSummary(context.Background(), 1, "s1"); !errors.Is(err, ErrNoPrompts) {
		t.Fatalf("no prompts: %v, want ErrNoPrompts", err)
	}
}

// Every sweep adopts staged request prompts before it claims sessions, so a
// request-derived session becomes claimable in the same sweep.
func TestSummarizePendingAdoptsRequestPromptsFirst(t *testing.T) {
	store, _, svc := fixture()
	if _, err := svc.SummarizePending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.adoptions != 1 {
		t.Fatalf("adoptions = %d, want 1", store.adoptions)
	}
}
