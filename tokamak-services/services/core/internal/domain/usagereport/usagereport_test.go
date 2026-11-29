package usagereport

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

var sep2026 = Month{Year: 2026, Month: time.September}

func TestMonthArithmetic(t *testing.T) {
	m, err := ParseMonth("2026-09")
	require.NoError(t, err)
	require.Equal(t, sep2026, m)
	require.Equal(t, 30, m.Days())
	require.Equal(t, "August 2026", m.Previous().Label())
	require.Equal(t, 31, m.Previous().Days())
	require.Equal(t, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), m.End())
	require.Equal(t, 29, Month{2028, time.February}.Days(), "leap year")
	require.Equal(t, 28, Month{2026, time.February}.Days())
	require.Equal(t, Month{2025, time.December}, Month{2026, time.January}.Previous(), "year boundary")
	for _, bad := range []string{"", "2026-9", "2026-13", "26-09", "2026/09", "1999-01", "abcd-ef"} {
		_, err := ParseMonth(bad)
		require.ErrorIs(t, err, ErrInvalid, bad)
	}
	end := m.End()
	require.False(t, m.Settled(end.Add(SettleLag-time.Second)))
	require.True(t, m.Settled(end.Add(SettleLag)))
}

func TestPublicModelName(t *testing.T) {
	for in, want := range map[string]string{
		"anthropic/claude-opus-5": "claude-opus-5",
		"claude-opus-5":           "claude-opus-5",
		"openai/gpt-6-sol":        "gpt-6-sol",
		"OpenAI/GPT-6-Sol":        "gpt-6-sol",
		"gemini-3.8-flash-high":   "gemini-3.8-flash-high",
		"tokamak/":                "tokamak/",
		"a/b/c":                   "b/c",
	} {
		require.Equal(t, want, PublicModelName(in), in)
	}
}

func TestMergeModelsFoldsProviders(t *testing.T) {
	rows := mergeModels([]ModelUsage{
		{Model: "anthropic/claude-opus-5", Providers: []string{"Jan Router"}, Requests: 18617, CostUSD: usd("2579.68")},
		{Model: "claude-opus-5", Providers: []string{"anthropic"}, Requests: 21421, CostUSD: usd("5052.56")},
		{Model: "gpt-6-astra", Providers: []string{"codex"}, Requests: 1615, CostUSD: usd("1142.46")},
	}, usd("8774.70"))
	require.Len(t, rows, 2)
	require.Equal(t, "claude-opus-5", rows[0].Model)
	require.Equal(t, int64(40038), rows[0].Requests)
	require.True(t, usd("7632.24").Equal(rows[0].CostUSD))
	require.Equal(t, []string{"Jan Router", "anthropic"}, rows[0].Providers)
	require.Equal(t, []string{"anthropic/claude-opus-5", "claude-opus-5"}, rows[0].IDs)
	require.InDelta(t, 0.8698, rows[0].Share, 0.0001)
}

func TestFormatting(t *testing.T) {
	require.Equal(t, "$49,791.93", FormatUSD(usd("49791.93")))
	require.Equal(t, "$0.00", FormatUSD(usd("0")))
	require.Equal(t, "$1,000,000.01", FormatUSD(usd("1000000.005")))
	require.Equal(t, "282,616", FormatInt(282616))
	require.Equal(t, "55.49 B", FormatTokens(55494815654))
	require.Equal(t, "822.6 M", FormatTokens(822626577))
	require.Equal(t, "▼ 13.2%", FormatChange(-0.1324))
	require.Equal(t, "▲ 348.9%", FormatChange(3.4887))
	require.Equal(t, "0.0%", FormatChange(-0.0003))
	require.Equal(t, "7.1 s", FormatDuration(7062))
}

// fixture is a month shaped like the production sample the report was
// designed on: August carries no key, team or latency, September does.
func fixture() (*fakeData, fakeReliability, fakeRouting) {
	sep := monthData{
		totals: Totals{Requests: 1000, InputTokens: 400, OutputTokens: 100, TotalTokens: 10000, CacheReadTokens: 9000,
			CacheWriteTokens: 500, CostUSD: usd("300.00"), ActiveMembers: 12, ActiveKeys: 7, ModelIDs: 14,
			KeyRows: 1000, TeamRows: 600, LatencyRows: 1000},
		daily: []DayRow{
			{Day: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), Requests: 400, CostUSD: usd("100.00")},
			{Day: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Requests: 600, CostUSD: usd("200.00")},
		},
		teams: []TeamUsage{
			{TeamID: 0, Requests: 400, Tokens: 4000, CostUSD: usd("120.00"), MembersUsing: 9},
			{TeamID: 5, Name: "Jan", Requests: 400, Tokens: 4000, CostUSD: usd("150.00"), MembersUsing: 3},
			{TeamID: 4, Name: "Brain", Requests: 200, Tokens: 2000, CostUSD: usd("30.00"), MembersUsing: 1},
		},
		sessions: SessionTotals{Sessions: 50, Members: 6, Commits: 20, PullRequests: 4, LinesAdded: 900, RebuiltFromAPI: 30,
			MeteredCostUSD: usd("150.00"), Clients: []ClientUsage{
				{Client: "claude-code", Sessions: 30, Members: 5, MeteredCost: usd("100")},
				{Client: "oh-my-pi", Sessions: 8, Members: 1, MeteredCost: usd("20")},
				{Client: "opencode", Sessions: 5, Members: 1, MeteredCost: usd("10")},
				{Client: "codex-cli", Sessions: 4, Members: 1, MeteredCost: usd("10")},
				{Client: "pi", Sessions: 2, Members: 1, MeteredCost: usd("5")},
				{Client: "claude-cowork", Sessions: 1, Members: 1, MeteredCost: usd("5")},
			}},
	}
	// Fourteen model ids → twelve public models (two pairs merge).
	models := []string{"anthropic/claude-opus-5", "claude-opus-5", "openai/gpt-6-sol", "gpt-6-sol", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "m10", "m11", "m12"}
	for i, id := range models {
		sep.models = append(sep.models, ModelUsage{Model: id, Requests: int64(100 - i), CostUSD: usd("300").Div(usd("14")).Round(12)})
	}
	sep.models[13].CostUSD = usd("300").Sub(usd("300").Div(usd("14")).Round(12).Mul(usd("13")))
	for i := 0; i < 12; i++ {
		sep.members = append(sep.members, MemberUsage{UserID: string(rune('a' + i)), Name: "Member " + string(rune('A'+i)),
			Requests: 10, TotalTokens: int64(1000 - i*10), CacheReadTokens: int64(900 - i*10), CostUSD: usd("25.00")})
	}
	sep.members[0].CostUSD, sep.members[11].CostUSD = usd("40.00"), usd("10.00")
	aug := monthData{
		totals: Totals{Requests: 800, TotalTokens: 9000, CostUSD: usd("310.00"), ActiveMembers: 13, ModelIDs: 10},
		members: []MemberUsage{
			{UserID: "a", Requests: 5, TotalTokens: 500, CostUSD: usd("20.00")},
			{UserID: "b", Requests: 1, TotalTokens: 10, CostUSD: usd("0.15")},
			{UserID: "z", Requests: 4, TotalTokens: 40, CostUSD: usd("3.00")},
		},
	}
	data := &fakeData{
		org:    OrgInfo{ID: 1, PublicID: "org_1", Name: "Acme", CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), Members: 45},
		roster: []TeamRoster{{TeamID: 5, Name: "Jan", Members: 6}, {TeamID: 4, Name: "Brain", Members: 3}, {TeamID: 6, Name: "Sigma", Members: 2}},
		months: map[string]monthData{"2026-09": sep, "2026-08": aug},
	}
	p50, p95 := 7062.0, 51548.0
	rel := fakeReliability{byMonth: map[string]tokenusage.AnalyticsReliability{
		"2026-09": {RequestCount: 1000, ErrorCount: 10, StreamCount: 580, P50DurationMS: &p50, P95DurationMS: &p95,
			Errors: []tokenusage.ErrorClassCount{{ErrorClass: "client_cancelled", Count: 6}, {ErrorClass: "upstream_error", Count: 4}}},
	}}
	shareRouted := 0.008
	routing := fakeRouting{rep: &routinginsights.Report{
		Totals: routinginsights.Totals{Metrics: routinginsights.Metrics{Requests: 8, Fallbacks: 1}, RoutedShare: &shareRouted},
		ByTier: []routinginsights.TierRow{{Tier: "frontier", Rank: 2, Metrics: routinginsights.Metrics{Requests: 6}},
			{Tier: "fast", Rank: 0, Metrics: routinginsights.Metrics{Requests: 2}}},
	}}
	return data, rel, routing
}

func build(t *testing.T, features fakeFeatures) *Snapshot {
	t.Helper()
	data, rel, routing := fixture()
	b := NewBuilder(data, rel, routing, features)
	snap, err := b.Build(context.Background(), 1, sep2026, time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC), "23")
	require.NoError(t, err)
	return snap
}

func TestBuildReconcilesEverySection(t *testing.T) {
	s := build(t, fakeFeatures{"insights": true})
	require.False(t, s.Partial)
	require.Equal(t, "September 2026", s.Period.Label)

	// Teams, models, members and days each sum to the summary cost.
	teamSum := s.Teams.NoTeam.CostUSD
	for _, r := range s.Teams.Rows {
		teamSum = teamSum.Add(r.CostUSD)
	}
	require.True(t, teamSum.Equal(s.Summary.CostUSD), "teams sum %s", teamSum)
	modelSum := s.Models.Other.CostUSD
	for _, r := range s.Models.Top {
		modelSum = modelSum.Add(r.CostUSD)
	}
	require.True(t, modelSum.Equal(s.Summary.CostUSD), "models sum %s", modelSum)
	daySum := usd("0")
	for _, p := range s.Daily.Points {
		daySum = daySum.Add(p.CostUSD)
	}
	require.True(t, daySum.Equal(s.Summary.CostUSD))
	require.Len(t, s.Daily.Points, 30, "every day of the month, zero days included")
	require.Equal(t, "2026-09-17", s.Summary.BusiestDay.Date)

	memberSum := s.Members.OthersCost
	for _, r := range s.Members.ByCost {
		memberSum = memberSum.Add(r.CostUSD)
	}
	require.True(t, memberSum.Equal(usd("300.00")))
	require.Equal(t, 2, s.Members.OthersCount)
	require.Len(t, s.Members.ByCost, TopN)
	require.Len(t, s.Members.ByTokens, TopN)
	require.Len(t, s.Members.All, 12)
	require.Equal(t, 1, s.Members.Departed, "z was active in August only")

	// Fourteen ids, twelve public models: ten listed, two folded.
	require.Equal(t, 12, s.Summary.Models)
	require.Len(t, s.Models.Top, TopN)
	require.Equal(t, "2 other models", s.Models.Other.Model)
}

func TestBuildMarksPreviousMonthGapsNotRecorded(t *testing.T) {
	s := build(t, nil)
	require.False(t, s.Coverage.PrevKeys)
	require.False(t, s.Coverage.PrevTeams)
	require.False(t, s.Coverage.PrevLatency)
	require.Nil(t, s.Summary.PrevActiveKeys, "August recorded no keys: not a zero")
	require.False(t, s.Teams.PrevRecorded)
	require.Nil(t, s.Teams.Rows[0].PrevCostUSD)
	require.False(t, s.Reliability.PrevRecorded)
	require.Nil(t, s.Summary.PrevErrorRate)
	require.NotNil(t, s.Summary.ErrorRate)
	require.InDelta(t, 0.01, *s.Summary.ErrorRate, 1e-9)
	require.InDelta(t, 0.58, *s.Reliability.StreamShare, 1e-9)
	require.InDelta(t, -0.0323, *s.Summary.CostChange, 0.0001)
	// Per day: 300/30 = 10 vs 310/31 = 10, no change.
	require.InDelta(t, 0, *s.Summary.CostPerDayChange, 1e-9)
}

func TestBuildTeamsAndMembers(t *testing.T) {
	s := build(t, nil)
	require.Equal(t, "Jan", s.Teams.Rows[0].Name)
	require.Equal(t, int64(6), s.Teams.Rows[0].Roster)
	require.Equal(t, "No team", s.Teams.NoTeam.Name)
	require.InDelta(t, 0.4, s.Teams.NoTeam.Share, 1e-9)
	require.Len(t, s.Teams.Idle, 1)
	require.Equal(t, "Sigma", s.Teams.Idle[0].Name)

	top := s.Members.ByCost[0]
	require.Equal(t, "a", top.UserID)
	require.NotNil(t, top.PrevCostUSD)
	require.InDelta(t, 0.9, *top.CachedShare, 1e-9)
	var b MemberRow
	for _, m := range s.Members.All {
		if m.UserID == "b" {
			b = m
		}
	}
	require.NotNil(t, b.PrevCostUSD, "an August row under $1 is kept; the renderer calls it new")
	require.Equal(t, int64(1000), s.Members.ByTokens[0].TotalTokens)
}

func TestBuildSessionsOnlyWithInsights(t *testing.T) {
	require.Nil(t, build(t, fakeFeatures{}).Sessions)
	s := build(t, fakeFeatures{"insights": true})
	require.NotNil(t, s.Sessions)
	require.Len(t, s.Sessions.Clients, maxClientRows+1)
	other := s.Sessions.Clients[maxClientRows]
	require.Equal(t, "Other (Pi, Cowork)", other.Label)
	require.Equal(t, int64(3), other.Sessions)
	require.InDelta(t, 0.5, s.Sessions.MeteredShare, 1e-9)
}

func TestBuildRoutingTiersCheapestFirst(t *testing.T) {
	s := build(t, nil)
	require.NotNil(t, s.Routing)
	require.Equal(t, "fast", s.Routing.Tiers[0].Tier)
	require.InDelta(t, 0.25, s.Routing.Tiers[0].Share, 1e-9)
	require.Equal(t, int64(1), s.Routing.Fallbacks)
}

func TestBriefIsDerivedFromFigures(t *testing.T) {
	s := build(t, fakeFeatures{"insights": true})
	require.Len(t, s.Brief, 4)
	require.Contains(t, s.Brief[0], "Usage cost was $300.00, the same per day as August 2026.")
	require.Contains(t, s.Brief[0], "The busiest day was 17 Sep ($200.00).")
	require.Contains(t, s.Brief[2], "40.0% of usage cost has no team")
	require.Contains(t, s.Brief[3], "50 coding sessions from 6 members produced 20 commits and 4 pull requests.")

	empty := &Snapshot{Period: periodOf(sep2026)}
	require.Equal(t, []string{"No metered usage was recorded in September 2026."}, Brief(empty))
}

func TestSnapshotRoundTrips(t *testing.T) {
	s := build(t, fakeFeatures{"insights": true})
	raw, err := json.Marshal(s)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"cost_usd":"300"`, "money is a decimal string")
	back, err := Decode(raw)
	require.NoError(t, err)
	require.True(t, back.Summary.CostUSD.Equal(s.Summary.CostUSD))
	_, err = Decode([]byte(`{"schema_version":99}`))
	require.Error(t, err)
}

func newService(t *testing.T, now time.Time) (*Service, *fakeStore, *fakeNotifier) {
	t.Helper()
	data, rel, routing := fixture()
	store := newFakeStore()
	n := &fakeNotifier{}
	svc := NewService(store, NewBuilder(data, rel, routing, fakeFeatures{}), data, n, "https://app.example/", zerolog.Nop())
	svc.now = func() time.Time { return now }
	return svc, store, n
}

func TestRequestValidation(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newService(t, time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))

	_, err := svc.Request(ctx, 1, Month{2026, time.November}, false, nil, TriggerManual)
	require.ErrorIs(t, err, ErrInvalid, "a month that has not started")
	_, err = svc.Request(ctx, 1, Month{2024, time.December}, false, nil, TriggerManual)
	require.ErrorIs(t, err, ErrInvalid, "before the organization existed")

	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	require.False(t, r.Partial)
	_, err = svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.ErrorIs(t, err, ErrExists)
	_, err = svc.Request(ctx, 1, sep2026, true, nil, TriggerManual)
	require.ErrorIs(t, err, ErrExists, "regenerate while one is still queued is refused by the store")

	cur, err := svc.Request(ctx, 1, Month{2026, time.October}, false, nil, TriggerManual)
	require.NoError(t, err)
	require.True(t, cur.Partial, "the current month is month to date")
	_, err = svc.Request(ctx, 1, Month{2026, time.October}, false, nil, TriggerManual)
	require.NoError(t, err, "partial reports are never deduplicated")

	_, err = svc.Get(ctx, 1, "not-a-uuid")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = svc.Get(ctx, 2, r.ID)
	require.ErrorIs(t, err, ErrNotFound, "another organization's report")
}

func TestRunOnceGeneratesAndRegenerates(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := newService(t, time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	_, _, err = svc.Snapshot(ctx, 1, r.ID)
	require.ErrorIs(t, err, ErrNotReady)

	require.True(t, svc.RunOnce(ctx))
	require.False(t, svc.RunOnce(ctx), "nothing left")
	got, snap, err := svc.Snapshot(ctx, 1, r.ID)
	require.NoError(t, err)
	require.Equal(t, StateDone, got.State)
	require.True(t, snap.Summary.CostUSD.Equal(usd("300")))

	_, err = svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.ErrorIs(t, err, ErrExists, "a finished report blocks a plain request")
	again, err := svc.Request(ctx, 1, sep2026, true, nil, TriggerManual)
	require.NoError(t, err, "regenerate supersedes it")
	require.NotEqual(t, r.ID, again.ID)
	require.Len(t, store.reports, 2)
}

type failingData struct{ *fakeData }

func (failingData) Totals(context.Context, uint, time.Time, time.Time) (Totals, error) {
	return Totals{}, errors.New("boom")
}

func TestRunOnceRecordsFailure(t *testing.T) {
	ctx := context.Background()
	data, rel, routing := fixture()
	store := newFakeStore()
	svc := NewService(store, NewBuilder(failingData{data}, rel, routing, nil), data, nil, "", zerolog.Nop())
	svc.now = func() time.Time { return time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC) }
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	require.True(t, svc.RunOnce(ctx))
	got, err := svc.Get(ctx, 1, r.ID)
	require.NoError(t, err)
	require.Equal(t, StateFailed, got.State)
	require.Contains(t, got.Error, "boom")
	_, err = svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err, "a failed report does not block a new one")
}

func TestScheduleAndNotify(t *testing.T) {
	ctx := context.Background()
	// Before the settle lag on the 1st nothing is scheduled.
	svc, store, mail := newService(t, time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC))
	store.candidates = []uint{1}
	n, err := svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n)

	svc.now = func() time.Time { return time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC) }
	n, err = svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.True(t, svc.RunOnce(ctx))

	// Email is opt-in: nothing is sent until the organization asks.
	store.recipients = []string{"owner@example.com", "admin@example.com"}
	handled, err := svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, handled)

	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	handled, err = svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, handled)
	require.Len(t, mail.sent, 2)
	require.Equal(t, "September 2026 usage report for Acme is ready", mail.sent[0].subject)
	require.Contains(t, mail.sent[0].body, "https://app.example/admin/organization/reports")
	require.NotContains(t, mail.sent[0].body, "$", "figures stay behind sign-in")

	handled, err = svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, handled, "each report is announced once")
}

func TestNotifyRetriesThenStops(t *testing.T) {
	ctx := context.Background()
	svc, store, mail := newService(t, time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC))
	store.candidates = []uint{1}
	store.recipients = []string{"owner@example.com"}
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	_, err := svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.True(t, svc.RunOnce(ctx))
	mail.err = errors.New("smtp down")
	for i := 0; i < maxNotifyAttempts+2; i++ {
		_, err := svc.NotifyOnce(ctx)
		require.NoError(t, err)
	}
	for _, r := range store.reports {
		require.Equal(t, maxNotifyAttempts, r.NotifyAttempts)
		require.Nil(t, r.NotifiedAt)
		require.True(t, strings.Contains(r.NotifyError, "smtp down"))
	}
}

func TestFeatureKeyMatchesOrganization(t *testing.T) {
	// organization.FeatureUsageReports; the string is repeated to keep the
	// domain free of the organization package.
	require.Equal(t, "usage_reports", FeatureKey)
}
