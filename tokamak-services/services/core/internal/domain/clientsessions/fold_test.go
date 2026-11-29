package clientsessions

import (
	"context"
	"errors"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"tokamak/core/internal/domain/clienttelemetry"
	"tokamak/core/internal/domain/tokenusage"
)

func f(v float64) *float64 { return &v }

func TestFoldGroupsBySessionAndCountsOnlyDeltas(t *testing.T) {
	org := uint(7)
	scope := clienttelemetry.Scope{UserID: 3, OrganizationID: &org}
	t0 := time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC)
	events := []clienttelemetry.Event{
		{Signal: "logs", Client: "claude-code", Name: "claude_code.user_prompt", OccurredAt: t0.Add(2 * time.Minute), SessionID: "s1", Attrs: map[string]string{"terminal_type": "vscode"}},
		{Signal: "logs", Client: "claude-code", Name: "claude_code.api_request", OccurredAt: t0, SessionID: "s1", Model: "opus-5"},
		{Signal: "logs", Client: "claude-code", Name: "claude_code.api_error", OccurredAt: t0.Add(time.Minute), SessionID: "s1", Model: "opus-5"},
		{Signal: "metrics", Client: "claude-code", Name: "claude_code.lines_of_code.count", OccurredAt: t0.Add(3 * time.Minute), SessionID: "s1", Attrs: map[string]string{"type": "added"}, Numeric: f(120), Delta: true},
		// Cumulative sums restate a running total; they must never add up.
		{Signal: "metrics", Client: "claude-code", Name: "claude_code.commit.count", OccurredAt: t0.Add(4 * time.Minute), SessionID: "s1", Numeric: f(9), Delta: false},
		{Signal: "metrics", Client: "claude-code", Name: "claude_code.commit.count", OccurredAt: t0.Add(4 * time.Minute), SessionID: "s1", Numeric: f(1), Delta: true},
		{Signal: "metrics", Client: "claude-code", Name: "claude_code.cost.usage", OccurredAt: t0.Add(4 * time.Minute), SessionID: "s1", Numeric: f(0.25), Delta: true, Attrs: map[string]string{"start_type": "resume"}},
		{Signal: "metrics", Client: "claude-code", Name: "claude_code.token.usage", OccurredAt: t0.Add(4 * time.Minute), SessionID: "s1", Numeric: f(1000), Delta: true, Attrs: map[string]string{"type": "cacheRead"}},
		// No session id: contributes nothing.
		{Signal: "logs", Client: "claude-code", Name: "claude_code.user_prompt", OccurredAt: t0},
		// A second session of the same owner.
		{Signal: "logs", Client: "codex-cli", Name: "codex.user_prompt", OccurredAt: t0.Add(time.Hour), SessionID: "s2"},
	}
	deltas := Fold(scope, events)
	if len(deltas) != 2 {
		t.Fatalf("sessions = %d, want 2", len(deltas))
	}
	var s1 *Delta
	for i := range deltas {
		if deltas[i].SessionID == "s1" {
			s1 = &deltas[i]
		}
	}
	if s1 == nil {
		t.Fatal("s1 missing")
	}
	if s1.ID != RowID(7, 3, "s1") || s1.Client != "claude-code" {
		t.Fatalf("identity: %+v", s1)
	}
	if !s1.StartedAt.Equal(t0) || !s1.LastSeenAt.Equal(t0.Add(4*time.Minute)) {
		t.Fatalf("window: %v..%v", s1.StartedAt, s1.LastSeenAt)
	}
	if s1.Prompts != 1 || s1.APIRequests != 1 || s1.APIErrors != 1 || s1.Events != 8 {
		t.Fatalf("log counters: %+v", s1)
	}
	if s1.LinesAdded != 120 || s1.Commits != 1 || s1.ReportedCacheReadTokens != 1000 || s1.ReportedCostUSD != 0.25 {
		t.Fatalf("metric counters: %+v", s1)
	}
	if s1.TerminalType != "vscode" || s1.StartType != "resume" || len(s1.Models) != 1 || s1.Models[0] != "opus-5" {
		t.Fatalf("attributes: %+v", s1)
	}
	if Fold(clienttelemetry.Scope{UserID: 3}, events) != nil {
		t.Fatal("org-less scope folded")
	}
}

func kv(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

// janRecord is a Jan Agent log record as its encoder writes it: the full name
// as event_name, body and event.name, then session.id and prompt.id.
func janRecord(at time.Time, name, session string, failed bool, extra ...*common.KeyValue) *logpb.LogRecord {
	attrs := append([]*common.KeyValue{kv("event.name", name), kv("session.id", session), kv("prompt.id", "p-1")}, extra...)
	severity := logpb.SeverityNumber_SEVERITY_NUMBER_INFO
	if failed {
		severity = logpb.SeverityNumber_SEVERITY_NUMBER_ERROR
	}
	return &logpb.LogRecord{TimeUnixNano: uint64(at.UnixNano()), ObservedTimeUnixNano: uint64(at.UnixNano()), SeverityNumber: severity,
		EventName: name, Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: name}}, Attributes: attrs}
}

func deltaSum(name string, start, at time.Time, value float64, attrs ...*common.KeyValue) *metricpb.Metric {
	return &metricpb.Metric{Name: name, Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{IsMonotonic: true,
		AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
		DataPoints: []*metricpb.NumberDataPoint{{StartTimeUnixNano: uint64(start.UnixNano()), TimeUnixNano: uint64(at.UnixNano()),
			Value: &metricpb.NumberDataPoint_AsDouble{AsDouble: value}, Attributes: attrs}}}}}
}

func genAISpans(service, session string, at time.Time, ops ...string) *traces.ExportTraceServiceRequest {
	spans := make([]*tracepb.Span, 0, len(ops))
	for i, op := range ops {
		spans = append(spans, &tracepb.Span{TraceId: []byte("abcdefghijklmnop"), SpanId: []byte{9, 9, 9, 9, 9, 9, 9, byte(i + 1)},
			StartTimeUnixNano: uint64(at.Add(-time.Second).UnixNano()), EndTimeUnixNano: uint64(at.UnixNano()),
			Name: service + "." + op, Attributes: []*common.KeyValue{kv("gen_ai.operation.name", op), kv("session.id", session)}})
	}
	return &traces.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resource.Resource{Attributes: []*common.KeyValue{kv("service.name", service)}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}}
}

// parsed runs exports through the ingest parser, as the OTLP handler does
// before it stores and folds the accepted rows.
func parsed(t *testing.T, now time.Time, exports map[string]proto.Message) []clienttelemetry.Event {
	t.Helper()
	var out []clienttelemetry.Event
	for _, signal := range []string{"logs", "metrics", "traces"} {
		msg, ok := exports[signal]
		if !ok {
			continue
		}
		wire, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		res, err := clienttelemetry.ParseExport(signal, wire, true, clienttelemetry.ExportContext{}, now)
		if err != nil || res.Rejected != 0 {
			t.Fatalf("%s: %v %+v", signal, err, res)
		}
		out = append(out, res.Events...)
	}
	return out
}

// TestJanAgentExportFoldsIntoOneSession: a Jan Agent export folds prompts,
// inference calls, errors, tool results and tool decisions from its log
// events and tokens, cost and active time from its delta metrics, all into the
// session.id it reports. A subagent's records (agent.run_id) land in the
// parent session, every metric point carries session.id so no launch:<id>
// session appears beside it, and Jan's chat / execute_tool spans (a hand-run
// Jan with traces on) add nothing, because its log events already counted
// that work.
func TestJanAgentExportFoldsIntoOneSession(t *testing.T) {
	org := uint(7)
	scope := clienttelemetry.Scope{UserID: 3, OrganizationID: &org}
	now := time.Now().UTC()
	start := now.Add(-time.Minute)
	const session, launch, model = "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b", "9a8b7c6d5e4f30211203f4e5d6c7b8a9", "claude-sonnet-4-6"
	child := []*common.KeyValue{kv("agent.run_id", "run-7"), kv("subagent.name", "explore")}
	res := &resource.Resource{Attributes: []*common.KeyValue{kv("service.name", "jan-agent"), kv("tokamak.launch.id", launch)}}
	records := []*logpb.LogRecord{
		janRecord(now.Add(-50*time.Second), "jan_agent.user_prompt", session, false),
		janRecord(now.Add(-45*time.Second), "jan_agent.api_request", session, false, kv("model", model), kv("provider", "tokamak")),
		janRecord(now.Add(-40*time.Second), "jan_agent.tool_decision", session, false, kv("tool_name", "bash"), kv("decision", "accept")),
		janRecord(now.Add(-40*time.Second), "jan_agent.tool_result", session, false, kv("tool_name", "bash"), kv("decision", "accept")),
		// The subagent: its own run id, the parent's session id.
		janRecord(now.Add(-30*time.Second), "jan_agent.api_request", session, false, append(child, kv("model", model))...),
		janRecord(now.Add(-28*time.Second), "jan_agent.tool_result", session, true, append(child, kv("tool_name", "read"), kv("decision", "reject"))...),
		janRecord(now.Add(-28*time.Second), "jan_agent.tool_decision", session, false, append(child, kv("tool_name", "read"), kv("decision", "reject"))...),
		janRecord(now.Add(-25*time.Second), "jan_agent.subagent_result", session, false, child...),
		janRecord(now.Add(-20*time.Second), "jan_agent.api_error", session, true, kv("model", model)),
		janRecord(now.Add(-10*time.Second), "jan_agent.compaction", session, false),
	}
	sid := kv("session.id", session)
	usage := func(class string, n float64) *metricpb.Metric {
		return deltaSum("jan_agent.token.usage", start, now, n, sid, kv("model", model), kv("provider", "tokamak"), kv("type", class))
	}
	events := parsed(t, now, map[string]proto.Message{
		"logs": &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{Resource: res, ScopeLogs: []*logpb.ScopeLogs{{LogRecords: records}}}}},
		"metrics": &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{Resource: res, ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{
			deltaSum("jan_agent.session.count", start, now, 1, sid),
			deltaSum("jan_agent.prompt.count", start, now, 1, sid),
			deltaSum("jan_agent.api_request.count", start, now, 2, sid, kv("model", model), kv("success", "true")),
			deltaSum("jan_agent.tool.count", start, now, 2, sid, kv("tool_name", "bash")),
			deltaSum("jan_agent.turn.count", start, now, 3, sid, kv("agent", "main")),
			usage("input", 2400), usage("output", 600), usage("cache_read", 10000), usage("cache_write", 1600),
			deltaSum("jan_agent.cost.usage", start, now, 0.0246, sid, kv("model", model)),
			deltaSum("jan_agent.active_time.total", start, now, 42.5, sid),
		}}}}}},
		"traces": genAISpans("jan-agent", session, now, "chat", "execute_tool", "chat"),
	})

	deltas := Fold(scope, events)
	if len(deltas) != 1 {
		t.Fatalf("sessions = %d (%+v), want exactly the one Jan reported", len(deltas), deltas)
	}
	d := deltas[0]
	if d.SessionID != session || d.ID != RowID(7, 3, session) || d.Client != "jan-agent" || d.LaunchID != launch {
		t.Fatalf("identity: %+v", d)
	}
	if d.Prompts != 1 || d.APIRequests != 2 || d.APIErrors != 1 || d.ToolResults != 2 || d.ToolDecisions != 2 {
		t.Fatalf("event counters (spans and *.count metrics must add nothing): %+v", d)
	}
	if d.ReportedInputTokens != 2400 || d.ReportedOutputTokens != 600 || d.ReportedCacheReadTokens != 10000 ||
		d.ReportedCacheCreationTokens != 1600 || d.ReportedCostUSD != 0.0246 || d.ActiveSeconds != 42.5 {
		t.Fatalf("metric counters: %+v", d)
	}
	if d.Events != int64(len(events)) || len(d.Models) != 1 || d.Models[0] != model {
		t.Fatalf("events %d of %d, models %v", d.Events, len(events), d.Models)
	}
}

// TestOpenCodeSpansStillCount is the regression guard for the span switch the
// Jan adapter introduced: OpenCode exports traces only, so its chat and
// execute_tool spans are its inference calls and tool runs.
func TestOpenCodeSpansStillCount(t *testing.T) {
	org := uint(7)
	scope := clienttelemetry.Scope{UserID: 3, OrganizationID: &org}
	now := time.Now().UTC()
	events := parsed(t, now, map[string]proto.Message{"traces": genAISpans("opencode", "oc-1", now, "chat", "execute_tool", "chat")})
	deltas := Fold(scope, events)
	if len(deltas) != 1 || deltas[0].Client != "opencode" || deltas[0].APIRequests != 2 || deltas[0].ToolResults != 1 {
		t.Fatalf("OpenCode spans no longer fold: %+v", deltas)
	}
}

type stubRepo struct {
	members []MemberRow
	cells   []Cell
}

func (s *stubRepo) Summary(context.Context, tokenusage.AnalyticsQuery, time.Time) (*Summary, error) {
	return &Summary{Sessions: 4, MembersWithTelemetry: 2}, nil
}
func (s *stubRepo) List(_ context.Context, _ tokenusage.AnalyticsQuery, opts ListOptions, now time.Time) ([]Session, int64, error) {
	out := make([]Session, 0, opts.Limit)
	for i := 0; i < opts.Limit; i++ {
		out = append(out, Session{ID: "x", StartedAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute)})
	}
	return out, 500, nil
}
func (s *stubRepo) Get(context.Context, tokenusage.AnalyticsScope, string, time.Time) (*Session, error) {
	return nil, nil
}
func (s *stubRepo) Timeline(context.Context, *Session) ([]TimelineBucket, error) { return nil, nil }
func (s *stubRepo) Heatmap(_ context.Context, _ tokenusage.AnalyticsQuery, grain Grain, _ int) (*Heatmap, error) {
	if grain == GrainMemberHour {
		return &Heatmap{Members: s.members}, nil
	}
	return &Heatmap{Cells: s.cells}, nil
}
func (s *stubRepo) Attribute(context.Context, []Session) error { return nil }
func (s *stubRepo) Totals(context.Context, tokenusage.AnalyticsQuery) (*SummaryTotals, *ReportedTokens, error) {
	return &SummaryTotals{Sessions: 4}, &ReportedTokens{}, nil
}
func (s *stubRepo) Members(context.Context, tokenusage.AnalyticsQuery, int, time.Time) ([]MemberStats, error) {
	return nil, nil
}
func (s *stubRepo) MemberActiveSeconds(context.Context, tokenusage.AnalyticsQuery) (map[uint]float64, error) {
	return map[uint]float64{}, nil
}

func (s *stubRepo) MemberPage(context.Context, tokenusage.AnalyticsQuery, ListOptions, time.Time) ([]ActivityMember, bool, error) {
	return nil, false, nil
}
func (s *stubRepo) Series(context.Context, tokenusage.AnalyticsQuery, int) ([]SeriesPoint, error) {
	return nil, nil
}
func (s *stubRepo) Insights(context.Context, tokenusage.AnalyticsQuery) (*Insights, error) {
	return &Insights{}, nil
}

func TestServiceWindowAndFilterRules(t *testing.T) {
	svc := NewService(&stubRepo{})
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	q := tokenusage.AnalyticsQuery{StartDate: now.AddDate(0, 0, -100), EndDate: now}
	if _, err := svc.Summary(context.Background(), q, nil); !errors.Is(err, ErrWindow) {
		t.Fatalf("93-day window accepted: %v", err)
	}
	q = tokenusage.AnalyticsQuery{StartDate: now.AddDate(0, 0, -7), EndDate: now.Add(time.Hour), Scope: tokenusage.AnalyticsScope{Provider: "openai"}}
	if _, err := svc.Summary(context.Background(), q, nil); !errors.Is(err, ErrFilter) {
		t.Fatalf("provider filter accepted: %v", err)
	}
	q.Scope = tokenusage.AnalyticsScope{}
	sum, err := svc.Summary(context.Background(), q, Roster{{UserID: 1}, {UserID: 2}, {UserID: 3}, {UserID: 4}})
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Period.EndDate.Equal(now) {
		t.Fatalf("future end not clamped: %v", sum.Period.EndDate)
	}
	if sum.MembersInScope == nil || *sum.MembersInScope != 4 || sum.TelemetryCoverage == nil || *sum.TelemetryCoverage != 0.5 {
		t.Fatalf("coverage: %+v", sum)
	}
	if _, err := svc.Heatmap(context.Background(), q, Grain("weekly"), 0, nil); !errors.Is(err, ErrGrain) {
		t.Fatalf("unknown grain accepted: %v", err)
	}
	if _, err := svc.Get(context.Background(), tokenusage.AnalyticsScope{}, "not-a-row-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
}

func TestServiceListPagesAndMarksLive(t *testing.T) {
	svc := NewService(&stubRepo{})
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	q := tokenusage.AnalyticsQuery{StartDate: now.AddDate(0, 0, -7), EndDate: now}
	page, err := svc.List(context.Background(), q, ListOptions{Limit: 1000, Offset: 10, Sort: "bogus"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != MaxListLimit || page.Total != 500 || page.NextOffset == nil || *page.NextOffset != 210 {
		t.Fatalf("paging: n=%d total=%d next=%v", len(page.Sessions), page.Total, page.NextOffset)
	}
	s := page.Sessions[0]
	if !s.Live || s.DurationSeconds != 59*60 || s.Attribution.Method != "none" || s.Models == nil {
		t.Fatalf("derived fields: %+v", s)
	}
}

func TestHeatmapCompletesGridsAndMergesRoster(t *testing.T) {
	repo := &stubRepo{
		cells:   []Cell{{Weekday: 1, Hour: 9, ActiveMinutes: 30, Sessions: 2}, {Weekday: 4, Hour: 15, ActiveMinutes: 60}},
		members: []MemberRow{{Member: Member{UserID: 2, Name: "Bee"}, Cells: []Cell{{Hour: 10, ActiveMinutes: 40}}, TotalActiveMinutes: 40}},
	}
	svc := NewService(repo)
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	q := tokenusage.AnalyticsQuery{StartDate: time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC), EndDate: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)}

	hm, err := svc.Heatmap(context.Background(), q, GrainHourWeekday, 420, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hm.Cells) != 168 || hm.MaxActive != 60 || hm.TZOffsetMinutes != 420 {
		t.Fatalf("grid: %d cells max %d tz %d", len(hm.Cells), hm.MaxActive, hm.TZOffsetMinutes)
	}
	var painted int
	for _, c := range hm.Cells {
		if c.Weekday == 1 && c.Hour == 9 && c.Share == 0.5 {
			painted++
		}
		if c.Weekday == 4 && c.Hour == 15 && c.Share == 1 {
			painted++
		}
	}
	if painted != 2 {
		t.Fatalf("shares not painted: %+v", hm.Cells[33])
	}

	members, err := svc.Heatmap(context.Background(), q, GrainMemberHour, 0, Roster{{UserID: 1, Name: "Ann"}, {UserID: 2, Name: "Bee"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(members.Members) != 2 || !members.Members[0].HasTelemetry || members.Members[0].UserID != 2 {
		t.Fatalf("active first: %+v", members.Members)
	}
	if members.Members[1].HasTelemetry || len(members.Members[1].Cells) != 24 || members.Members[1].Name != "Ann" {
		t.Fatalf("roster merge: %+v", members.Members[1])
	}

	days, err := svc.Heatmap(context.Background(), q, GrainDay, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(days.Cells) != 7 || days.Cells[0].Date != "2026-09-10" || days.Cells[6].Date != "2026-09-16" {
		t.Fatalf("calendar: %+v", days.Cells)
	}
	if _, err := svc.Heatmap(context.Background(), q, GrainMemberHour, 100000, nil); err != nil {
		t.Fatalf("absurd offset should be neutralised, got %v", err)
	}
}
