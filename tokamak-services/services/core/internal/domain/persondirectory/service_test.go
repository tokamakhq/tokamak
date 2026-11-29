package persondirectory

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeRepo records what the service asked for and returns canned data.
type fakeRepo struct {
	recorded       []LoginEvent
	recordWindow   time.Duration
	recordErr      error
	loginEvents    []LoginEvent
	requestEvents  []ActivityEvent
	sessionEvents  []ActivityEvent
	auditEvents    []ActivityEvent
	memberEvents   []ActivityEvent
	listQuery      ListQuery
	listResult     ListResult
	usage          map[uint]UsageStat
	errStats       map[uint]ErrorStat
	loginCounts    map[uint]int64
	sparks         map[uint][]int64
	memberships    map[uint][]Membership
	person         *Person
	usageCalls     int
	failEnrichment bool
	userTeams      map[uint][]TeamRef
	teamsOrg       uint
	teamsCalls     int
}

func (f *fakeRepo) RecordLogin(_ context.Context, ev LoginEvent, window time.Duration) (bool, error) {
	if f.recordErr != nil {
		return false, f.recordErr
	}
	f.recorded = append(f.recorded, ev)
	f.recordWindow = window
	return true, nil
}
func (f *fakeRepo) EarliestLogin(context.Context) (*time.Time, error) { return nil, nil }
func (f *fakeRepo) ListLoginEvents(_ context.Context, _ uint, _, _ time.Time, _ int) ([]LoginEvent, error) {
	return f.loginEvents, nil
}
func (f *fakeRepo) LoginCounts(_ context.Context, _ []uint, _, _ time.Time) (map[uint]int64, error) {
	if f.failEnrichment {
		return nil, errors.New("boom")
	}
	return f.loginCounts, nil
}
func (f *fakeRepo) List(_ context.Context, q ListQuery) (ListResult, error) {
	f.listQuery = q
	return f.listResult, nil
}
func (f *fakeRepo) Find(context.Context, uint) (*Person, error) { return f.person, nil }
func (f *fakeRepo) Stats(context.Context, time.Time) (Stats, error) {
	return Stats{Total: 7}, nil
}
func (f *fakeRepo) Memberships(_ context.Context, _ []uint) (map[uint][]Membership, error) {
	if f.failEnrichment {
		return nil, errors.New("boom")
	}
	return f.memberships, nil
}
func (f *fakeRepo) UsageStats(_ context.Context, _ []uint, _ Window) (map[uint]UsageStat, error) {
	f.usageCalls++
	if f.failEnrichment {
		return nil, errors.New("boom")
	}
	return f.usage, nil
}
func (f *fakeRepo) ErrorStats(_ context.Context, _ []uint, _ time.Time) (map[uint]ErrorStat, error) {
	if f.failEnrichment {
		return nil, errors.New("boom")
	}
	return f.errStats, nil
}
func (f *fakeRepo) Sparklines(_ context.Context, _ []uint, _ int) (map[uint][]int64, error) {
	if f.failEnrichment {
		return nil, errors.New("boom")
	}
	return f.sparks, nil
}
func (f *fakeRepo) Daily(context.Context, uint, Window) ([]DayPoint, error) { return nil, nil }
func (f *fakeRepo) Breakdown(context.Context, uint, Window) (Breakdown, error) {
	return Breakdown{}, nil
}
func (f *fakeRepo) RequestEvents(context.Context, uint, Window, int) ([]ActivityEvent, error) {
	return f.requestEvents, nil
}
func (f *fakeRepo) SessionEvents(context.Context, uint, Window, int) ([]ActivityEvent, error) {
	return f.sessionEvents, nil
}
func (f *fakeRepo) AuditEvents(context.Context, uint, Window, int) ([]ActivityEvent, error) {
	return f.auditEvents, nil
}
func (f *fakeRepo) MembershipEvents(context.Context, uint, Window, int) ([]ActivityEvent, error) {
	return f.memberEvents, nil
}
func (f *fakeRepo) ListAudit(context.Context, AuditQuery) ([]AuditEntry, int64, error) {
	return nil, 0, nil
}

func TestHashIPIsStableAndNotReversible(t *testing.T) {
	a := HashIP("203.0.113.9")
	b := HashIP("203.0.113.9")
	if a != b {
		t.Fatalf("same address hashed differently: %q vs %q", a, b)
	}
	if a == "" || len(a) != 16 {
		t.Fatalf("expected a 16-char digest, got %q", a)
	}
	if a == "203.0.113.9" {
		t.Fatal("the address was stored verbatim")
	}
	if HashIP("203.0.113.10") == a {
		t.Fatal("two different addresses collided")
	}
	// "Not recorded" must stay distinguishable from "recorded as empty".
	if got := HashIP("   "); got != "" {
		t.Fatalf("blank address should hash to empty, got %q", got)
	}
}

func TestRecordLoginDeduplicatesOrdinarySessions(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)

	if _, err := svc.RecordLogin(context.Background(), RecordLoginInput{
		UserID: 42, IP: "198.51.100.4", UserAgent: "Chrome",
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if repo.recordWindow != DedupeWindow {
		t.Fatalf("ordinary session should carry the dedupe window, got %v", repo.recordWindow)
	}
	if len(repo.recorded) != 1 {
		t.Fatalf("expected one event, got %d", len(repo.recorded))
	}
	ev := repo.recorded[0]
	if ev.Method != MethodSession {
		t.Fatalf("expected the default method, got %q", ev.Method)
	}
	if ev.IPHash == "" || ev.IPHash == "198.51.100.4" {
		t.Fatalf("the raw address reached the row: %q", ev.IPHash)
	}
}

func TestRecordLoginNeverFoldsAnImpersonation(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	if _, err := svc.RecordLogin(context.Background(), RecordLoginInput{
		UserID: 9, Method: MethodImpersonation,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	// An operator entering somebody's account twice is two events; folding
	// the second into the first would hide it.
	if repo.recordWindow != 0 {
		t.Fatalf("impersonation must not de-duplicate, got window %v", repo.recordWindow)
	}
}

func TestRecordLoginIgnoresAnonymousCalls(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	wrote, err := svc.RecordLogin(context.Background(), RecordLoginInput{UserID: 0})
	if err != nil || wrote {
		t.Fatalf("a zero user id must write nothing, got wrote=%v err=%v", wrote, err)
	}
	if len(repo.recorded) != 0 {
		t.Fatal("a row was written for an unidentified caller")
	}
}

func TestRecordLoginTruncatesALongUserAgent(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	long := ""
	for i := 0; i < 1000; i++ {
		long += "x"
	}
	if _, err := svc.RecordLogin(context.Background(), RecordLoginInput{UserID: 1, UserAgent: long}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if got := len(repo.recorded[0].UserAgent); got != 400 {
		t.Fatalf("expected the agent string capped at 400, got %d", got)
	}
}

func TestTimelineMergesEverySourceNewestFirst(t *testing.T) {
	base := time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC)
	repo := &fakeRepo{
		loginEvents:   []LoginEvent{{OccurredAt: base.Add(-3 * time.Hour), Method: MethodSession, Provider: "google"}},
		requestEvents: []ActivityEvent{{At: base.Add(-1 * time.Hour), Kind: KindRequest, Title: "Request failed · 429"}},
		sessionEvents: []ActivityEvent{{At: base.Add(-2 * time.Hour), Kind: KindSession, Title: "Session started"}},
		auditEvents:   []ActivityEvent{{At: base.Add(-4 * time.Hour), Kind: KindAdmin, Title: "Account suspended"}},
		memberEvents:  []ActivityEvent{{At: base.Add(-5 * time.Hour), Kind: KindMembership, Title: "Joined"}},
	}
	svc := NewService(repo)

	events, err := svc.Timeline(context.Background(), 1, Window{Start: base.AddDate(0, 0, -30), End: base}, nil, 100)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("expected all five sources, got %d", len(events))
	}
	for i := 1; i < len(events); i++ {
		if events[i].At.After(events[i-1].At) {
			t.Fatalf("events are not newest-first at index %d", i)
		}
	}
	if events[0].Kind != KindRequest {
		t.Fatalf("expected the newest event first, got %q", events[0].Kind)
	}
}

func TestTimelineHonoursAKindFilter(t *testing.T) {
	base := time.Now().UTC()
	repo := &fakeRepo{
		loginEvents:   []LoginEvent{{OccurredAt: base, Method: MethodSession}},
		requestEvents: []ActivityEvent{{At: base, Kind: KindRequest}},
	}
	svc := NewService(repo)

	events, err := svc.Timeline(context.Background(), 1, Window{Start: base.AddDate(0, 0, -1), End: base},
		[]string{KindLogin}, 50)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if len(events) != 1 || events[0].Kind != KindLogin {
		t.Fatalf("the filter did not narrow to logins: %+v", events)
	}
}

func TestTimelineIgnoresAnUnknownKindRatherThanReturningNothing(t *testing.T) {
	base := time.Now().UTC()
	repo := &fakeRepo{requestEvents: []ActivityEvent{{At: base, Kind: KindRequest}}}
	svc := NewService(repo)

	events, err := svc.Timeline(context.Background(), 1, Window{Start: base.AddDate(0, 0, -1), End: base},
		[]string{"nonsense"}, 50)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	// A typo in the query string should not silently empty the page.
	if len(events) != 1 {
		t.Fatalf("expected the unfiltered timeline, got %d events", len(events))
	}
}

func TestLoginEventsBecomeReadableTimelineLines(t *testing.T) {
	now := time.Now().UTC()
	repo := &fakeRepo{loginEvents: []LoginEvent{
		{OccurredAt: now, Method: MethodSession, Provider: "google", UserAgent: "Chrome/129", IPHash: "abc123"},
		{OccurredAt: now.Add(-time.Hour), Method: MethodImpersonation, Provider: "google"},
	}}
	svc := NewService(repo)
	events, err := svc.Timeline(context.Background(), 1, Window{Start: now.AddDate(0, 0, -1), End: now},
		[]string{KindLogin}, 10)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if events[0].Title != "Signed in" {
		t.Fatalf("unexpected title %q", events[0].Title)
	}
	if events[0].Detail != "google · Chrome/129" {
		t.Fatalf("unexpected detail %q", events[0].Detail)
	}
	if events[0].Ref["ip_hash"] != "abc123" {
		t.Fatalf("the ip hash did not survive onto the timeline: %+v", events[0].Ref)
	}
	if events[1].Title != "Impersonated by an operator" {
		t.Fatalf("an impersonation should not read as an ordinary sign-in: %q", events[1].Title)
	}
}

func TestListClampsTheWindowAndPageSize(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	end := time.Now().UTC()

	if _, err := svc.List(context.Background(), ListQuery{
		Limit:  5000,
		Offset: -4,
		Window: Window{Start: end.AddDate(-2, 0, 0), End: end},
		Sort:   "something-else",
	}); err != nil {
		t.Fatalf("list: %v", err)
	}

	got := repo.listQuery
	if got.Limit != 20 {
		t.Fatalf("an absurd page size should fall back to the default, got %d", got.Limit)
	}
	if got.Offset != 0 {
		t.Fatalf("a negative offset should clamp to zero, got %d", got.Offset)
	}
	if got.Sort != SortLastActive {
		t.Fatalf("an unknown sort should fall back to last-active, got %q", got.Sort)
	}
	// Two years of daily rollup is not the cheap read this page assumes.
	if span := got.Window.End.Sub(got.Window.Start); span > 92*24*time.Hour {
		t.Fatalf("the window was not clamped to 92 days, got %v", span)
	}
}

func TestListDefaultsToThirtyDaysWhenNoWindowIsGiven(t *testing.T) {
	repo := &fakeRepo{}
	svc := NewService(repo)
	if _, err := svc.List(context.Background(), ListQuery{}); err != nil {
		t.Fatalf("list: %v", err)
	}
	span := repo.listQuery.Window.End.Sub(repo.listQuery.Window.Start)
	if span < 29*24*time.Hour || span > 31*24*time.Hour {
		t.Fatalf("expected a 30-day default window, got %v", span)
	}
}

func TestListStillRendersWhenEnrichmentFails(t *testing.T) {
	repo := &fakeRepo{
		listResult:     ListResult{People: []Person{{ID: 1, Email: "a@b.c"}}, Total: 1},
		failEnrichment: true,
	}
	svc := NewService(repo)

	res, err := svc.List(context.Background(), ListQuery{})
	if err != nil {
		t.Fatalf("a failing enrichment must not fail the page: %v", err)
	}
	if len(res.People) != 1 || res.People[0].Email != "a@b.c" {
		t.Fatalf("the identity half of the row was lost: %+v", res.People)
	}
	if res.People[0].Usage.Requests != 0 {
		t.Fatal("a failed usage read should leave the column empty, not invent a figure")
	}
}

func TestListMergesEnrichmentOntoTheRightPerson(t *testing.T) {
	repo := &fakeRepo{
		listResult: ListResult{People: []Person{{ID: 1}, {ID: 2}}, Total: 2},
		usage: map[uint]UsageStat{
			1: {Requests: 10},
			2: {Requests: 99},
		},
		loginCounts: map[uint]int64{2: 4},
		sparks:      map[uint][]int64{1: {1, 2, 3}},
		memberships: map[uint][]Membership{2: {{Name: "Jan", Role: "member"}}},
		errStats:    map[uint]ErrorStat{1: {Total: 4, Failed: 2}},
	}
	svc := NewService(repo)

	res, err := svc.List(context.Background(), ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if res.People[0].Usage.Requests != 10 || res.People[1].Usage.Requests != 99 {
		t.Fatalf("usage landed on the wrong rows: %+v", res.People)
	}
	if res.People[1].LoginCount != 4 || res.People[0].LoginCount != 0 {
		t.Fatalf("login counts landed on the wrong rows: %+v", res.People)
	}
	if len(res.People[0].Spark) != 3 || len(res.People[1].Spark) != 0 {
		t.Fatalf("sparklines landed on the wrong rows: %+v", res.People)
	}
	if len(res.People[1].Memberships) != 1 {
		t.Fatalf("memberships landed on the wrong rows: %+v", res.People)
	}
	if got := res.People[0].Errors.Rate(); got != 0.5 {
		t.Fatalf("expected a half failure rate, got %v", got)
	}
}

func TestErrorRateIsZeroWhenNothingWasTried(t *testing.T) {
	if got := (ErrorStat{}).Rate(); got != 0 {
		t.Fatalf("an empty window must not read as a failure rate, got %v", got)
	}
}

func TestWindowDaysNeverReportsZero(t *testing.T) {
	now := time.Now()
	if got := (Window{Start: now, End: now}).Days(); got != 1 {
		t.Fatalf("a zero-length window should count as one day, got %d", got)
	}
}
