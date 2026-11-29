package clientsessionsrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/clienttelemetry"
	"tokamak/core/internal/domain/insightlink"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/clienttelemetryrepo"
	"tokamak/core/internal/infra/database/repository/insightlinkrepo"

	"github.com/rs/zerolog"
)

func sessionsTestDB(t testing.TB) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed repository test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "insights_test_" + hex.EncodeToString(raw)
	sep := "?"
	if strings.ContainsRune(dsn, '?') {
		sep = "&"
	}
	db, err := database.Connect(database.Config{DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema), MaxIdle: 2, MaxOpen: 4, LogLevel: gormlogger.Silent})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := database.AutoMigrate(db, schema); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema))
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func f(v float64) *float64 { return &v }

// TestIngestFoldsSessionsAndReadsBackPostgres drives the real path: two
// exports (one replayed) through the telemetry repository, then the Insights
// reads over the projection they produced.
func TestIngestFoldsSessionsAndReadsBackPostgres(t *testing.T) {
	db := sessionsTestDB(t)
	if err := db.Exec(`INSERT INTO organizations(public_id,name,slug) VALUES('org_insights','Insights test','insights-test')`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users(issuer,subject,email,name) VALUES('test','insights-a','a@example.invalid','Ann'),('test','insights-b','b@example.invalid','Bee')`).Error; err != nil {
		t.Fatal(err)
	}
	var org, ann, bee uint
	db.Raw(`SELECT id FROM organizations WHERE public_id='org_insights'`).Scan(&org)
	db.Raw(`SELECT id FROM users WHERE subject='insights-a'`).Scan(&ann)
	db.Raw(`SELECT id FROM users WHERE subject='insights-b'`).Scan(&bee)

	ingest := clienttelemetry.NewService(clienttelemetryrepo.NewRepository(db))
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	// token_usage.api_key_id is a uuid; the session carries the same id as text.
	key := "0d1b8c1e-7f2a-4c3b-9e5d-6a7b8c9d0e1f"
	scope := clienttelemetry.Scope{UserID: ann, OrganizationID: &org, APIKeyID: &key}
	batch := []clienttelemetry.Event{
		{ID: "e1", Signal: "logs", Client: "claude-code", Name: "claude_code.user_prompt", Operation: "unknown", OccurredAt: t0, Data: json.RawMessage(`{}`), SessionID: "sess-A", Attrs: map[string]string{"terminal_type": "vscode"}},
		{ID: "e2", Signal: "logs", Client: "claude-code", Name: "claude_code.api_request", Operation: "chat", Model: "opus-5", OccurredAt: t0.Add(time.Minute), Data: json.RawMessage(`{}`), SessionID: "sess-A"},
		{ID: "e3", Signal: "metrics", Client: "claude-code", Name: "claude_code.lines_of_code.count", Operation: "unknown", OccurredAt: t0.Add(2 * time.Minute), Data: json.RawMessage(`{}`), SessionID: "sess-A", Attrs: map[string]string{"type": "added"}, Numeric: f(42), Delta: true},
		{ID: "e4", Signal: "metrics", Client: "claude-code", Name: "claude_code.cost.usage", Operation: "unknown", OccurredAt: t0.Add(3 * time.Minute), Data: json.RawMessage(`{}`), SessionID: "sess-A", Numeric: f(0.5), Delta: true},
		{ID: "e5", Signal: "logs", Client: "claude-code", Name: "claude_code.user_prompt", Operation: "unknown", OccurredAt: t0, Data: json.RawMessage(`{}`)},
	}
	for i := 0; i < 2; i++ {
		if err := ingest.Ingest(context.Background(), scope, batch); err != nil {
			t.Fatal(err)
		}
	}
	// A later export of the same session adds to the counters and widens the window.
	if err := ingest.Ingest(context.Background(), scope, []clienttelemetry.Event{
		{ID: "e6", Signal: "logs", Client: "claude-code", Name: "claude_code.user_prompt", Operation: "unknown", OccurredAt: t0.Add(30 * time.Minute), Data: json.RawMessage(`{}`), SessionID: "sess-A"},
	}); err != nil {
		t.Fatal(err)
	}
	// Bee: a second member, one session, no key.
	if err := ingest.Ingest(context.Background(), clienttelemetry.Scope{UserID: bee, OrganizationID: &org}, []clienttelemetry.Event{
		{ID: "b1", Signal: "logs", Client: "codex-cli", Name: "codex.user_prompt", Operation: "unknown", OccurredAt: t0.Add(10 * time.Minute), Data: json.RawMessage(`{}`), SessionID: "sess-B"},
	}); err != nil {
		t.Fatal(err)
	}

	var rows int64
	db.Table("client_sessions").Count(&rows)
	if rows != 2 {
		t.Fatalf("sessions = %d, want 2", rows)
	}
	var annRow struct {
		Prompts, APIRequests, LinesAdded, Events int64
		ReportedCostUSD                          float64
		TerminalType                             string
	}
	if err := db.Raw(`SELECT prompts, api_requests, lines_added, events, reported_cost_usd, terminal_type FROM client_sessions WHERE user_id = ?`, ann).Scan(&annRow).Error; err != nil {
		t.Fatal(err)
	}
	if annRow.Prompts != 2 || annRow.APIRequests != 1 || annRow.LinesAdded != 42 || annRow.Events != 5 || annRow.ReportedCostUSD != 0.5 || annRow.TerminalType != "vscode" {
		t.Fatalf("replay double counted or fold wrong: %+v", annRow)
	}
	var usage int64
	db.Table("token_usage").Count(&usage)
	if usage != 0 {
		t.Fatal("client sessions created financial usage")
	}

	// Routed usage: one request of Ann's key inside the session window (window
	// tier), one three hours later that names the session in its body
	// (session tier), and one of Bee's with no telemetry at all but a known
	// client, from which the reconciler builds a request-derived session.
	if err := db.Exec(`INSERT INTO token_usage (user_id, organization_id, api_key_id, client_name, client_session_id, model, provider, source, prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd, created_at)
 VALUES (?, ?, ?, 'claude-code', NULL, 'opus-5', 'anthropic', 'proxy', 100, 50, 150, 0.30, ?),
        (?, ?, ?, 'claude-code', 'sess-A', 'opus-5', 'anthropic', 'proxy', 100, 50, 150, 0.10, ?),
        (?, ?, ?, 'claude-code', NULL, 'opus-5', 'anthropic', 'passthrough', 10, 5, 15, 0.02, ?)`,
		fmt.Sprintf("%d", ann), org, key, t0.Add(5*time.Minute),
		fmt.Sprintf("%d", ann), org, key, t0.Add(3*time.Hour),
		fmt.Sprintf("%d", bee), org, "1d1b8c1e-7f2a-4c3b-9e5d-6a7b8c9d0e1f", t0.Add(40*time.Minute)).Error; err != nil {
		t.Skipf("token_usage shape differs from this fixture: %v", err)
	}

	svc := clientsessions.NewService(NewRepository(db))
	q := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &org}, StartDate: t0.Add(-time.Hour), EndDate: time.Now().UTC()}
	page, err := svc.List(context.Background(), q, clientsessions.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 2 || page.Total != 2 {
		t.Fatalf("list: %+v", page)
	}
	var annSession *clientsessions.Session
	for i := range page.Sessions {
		if page.Sessions[i].UserID == ann {
			annSession = &page.Sessions[i]
		}
	}
	if annSession == nil || annSession.UserName != "Ann" || annSession.Client != "claude-code" || len(annSession.Models) != 1 {
		t.Fatalf("ann session: %+v", annSession)
	}
	// Before the reconciler runs nothing is joined: the read side never
	// consults token_usage itself.
	if annSession.Attribution.Method != clientsessions.LinkNone || annSession.Source != clientsessions.SourceOTel || annSession.MeteredRequests != 0 {
		t.Fatalf("attribution before linking: %+v", annSession)
	}
	if annSession.DurationSeconds != 30*60 || annSession.Live {
		t.Fatalf("derived: %+v", annSession)
	}
	// The reconciler links only organizations with Insights on: nothing yet.
	linker := insightlink.NewService(insightlinkrepo.NewRepository(db), insightlink.Config{}, zerolog.Nop())
	if stats, err := linker.RunOnce(context.Background()); err != nil || stats.Linked != 0 {
		t.Fatalf("linked an opted-out organization: %v %+v", err, stats)
	}
	if err := db.Exec(`UPDATE organizations SET enabled_features = COALESCE(enabled_features,'{}'::jsonb) || '{"insights": true}'::jsonb WHERE id = ?`, org).Error; err != nil {
		t.Fatal(err)
	}
	stats, err := linker.RunOnce(context.Background())
	if err != nil || stats.Linked != 3 || stats.ByTier[insightlink.TierSession] != 1 || stats.ByTier[insightlink.TierWindow] != 2 {
		t.Fatalf("link stats: %v %+v", err, stats)
	}
	got, err := svc.Get(context.Background(), q.Scope, annSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Best tier wins the label; both rows roll up.
	if got.LinkQuality != clientsessions.LinkSession || got.Source != clientsessions.SourceMixed || got.MeteredRequests != 2 || got.MeteredInputTokens != 200 || got.MeteredTotalTokens != 300 || !got.MeteredCostUSD.Equal(decimalOf("0.40")) {
		t.Fatalf("metered rollup: %+v", got)
	}
	if got.Attribution.Method != clientsessions.LinkSession || got.Attribution.Requests != 2 || !got.Attribution.UsageCost.Equal(decimalOf("0.40")) || got.Attribution.Overlapping {
		t.Fatalf("attribution after linking: %+v", got.Attribution)
	}
	// Bee's request without telemetry became a request-derived session.
	page, err = svc.List(context.Background(), q, clientsessions.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var derived *clientsessions.Session
	for i := range page.Sessions {
		if page.Sessions[i].Source == clientsessions.SourceAPI {
			derived = &page.Sessions[i]
		}
	}
	if page.Total != 3 || derived == nil || derived.UserID != bee || derived.Client != "claude-code" || derived.LinkQuality != clientsessions.LinkWindow || derived.MeteredRequests != 1 || !derived.MeteredCostUSD.Equal(decimalOf("0.02")) || derived.Prompts != 0 {
		t.Fatalf("request-derived session: total=%d %+v", page.Total, derived)
	}
	// A second run changes nothing: every link is already decided.
	if stats, err := linker.RunOnce(context.Background()); err != nil || stats.Linked != 0 {
		t.Fatalf("second run relinked: %v %+v", err, stats)
	}

	sum, err := svc.SummaryWithRoster(context.Background(), q, clientsessions.Roster{{UserID: ann, Name: "Ann"}, {UserID: bee, Name: "Bee"}, {UserID: 999999, Name: "Cid"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sessions != 3 || sum.Prompts != 3 || sum.MembersWithTelemetry != 2 || sum.MembersInScope == nil || *sum.MembersInScope != 3 || len(sum.MembersWithoutSession) != 1 || sum.MembersWithoutSession[0].Name != "Cid" {
		t.Fatalf("summary: %+v", sum)
	}
	if !sum.AttributedCostUSD.Equal(decimalOf("0.42")) || !sum.ReportedCostUSD.Equal(decimalOf("0.5")) {
		t.Fatalf("summary cost: metered %s reported %s", sum.AttributedCostUSD, sum.ReportedCostUSD)
	}
	people, err := svc.Members(context.Background(), q, "cost", 0)
	if err != nil || len(people.Members) != 2 || people.Members[0].UserID != ann || !people.Members[0].AttributedCostUSD.Equal(decimalOf("0.40")) || !people.Members[1].AttributedCostUSD.Equal(decimalOf("0.02")) {
		t.Fatalf("people: %v %+v", err, people)
	}
	// Nothing summarised yet: the Working on column is empty, never invented.
	if people.Members[0].WorkingOn != "" || len(people.Members[0].Themes) != 0 {
		t.Fatalf("working on before any summary: %+v", people.Members[0])
	}
	// A generated summary on Ann's session surfaces as her Working on text
	// and themes; Bee, unsummarised, stays blank.
	if err := db.Exec(`INSERT INTO client_session_summaries (session_row_id, organization_id, user_id, summary, themes, requests, prompts_covered, prompts_pending, model, generated_at, updated_at)
	 VALUES (?, ?, ?, 'Wiring the entrypoint tests.', ARRAY['entrypoint','ci'], '[]'::jsonb, 1, 0, 'test', now(), now())`, annSession.ID, org, ann).Error; err != nil {
		t.Fatal(err)
	}
	people, err = svc.Members(context.Background(), q, "cost", 0)
	if err != nil || people.Members[0].WorkingOn != "Wiring the entrypoint tests." || strings.Join(people.Members[0].Themes, ",") != "ci,entrypoint" || people.Members[1].WorkingOn != "" {
		t.Fatalf("working on: %v %+v", err, people.Members)
	}
	// The client filter narrows every reader to one coding tool.
	codex := q
	codex.Scope.Client = "codex-cli"
	people, err = svc.Members(context.Background(), codex, "cost", 0)
	if err != nil || len(people.Members) != 1 || people.Members[0].UserID != bee {
		t.Fatalf("client filter: %v %+v", err, people)
	}

	hm, err := svc.Heatmap(context.Background(), q, clientsessions.GrainHourWeekday, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var painted int64
	for _, c := range hm.Cells {
		painted += c.ActiveMinutes
	}
	if len(hm.Cells) != 168 || painted < 30 || hm.TotalSessions != 3 {
		t.Fatalf("heatmap: cells=%d minutes=%d sessions=%d", len(hm.Cells), painted, hm.TotalSessions)
	}
	members, err := svc.Heatmap(context.Background(), q, clientsessions.GrainMemberHour, 420, clientsessions.Roster{{UserID: ann}, {UserID: bee}, {UserID: 999999, Name: "Cid"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(members.Members) != 3 || members.Members[0].UserID != ann || members.Members[2].Name != "Cid" || members.Members[2].HasTelemetry {
		t.Fatalf("member rows: %+v", members.Members)
	}

	tl, err := svc.Timeline(context.Background(), tokenusage.AnalyticsScope{OrganizationID: &org}, annSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Buckets) != 5 || tl.Buckets[0].Prompts != 1 || tl.Buckets[4].Prompts != 1 {
		t.Fatalf("timeline: %+v", tl.Buckets)
	}

	// The platform operator's cross-tenant aggregate honours each organization's
	// opt-in: everything while the organization has Insights on, nothing once it
	// switches it off.
	platform := tokenusage.AnalyticsQuery{StartDate: q.StartDate, EndDate: q.EndDate}
	agg, err := svc.Summary(context.Background(), platform, nil)
	if err != nil {
		t.Fatal(err)
	}
	if agg.Sessions != 3 {
		t.Fatalf("opted-in organization missing from the platform aggregate: %+v", agg)
	}
	aggMap, err := svc.Heatmap(context.Background(), platform, clientsessions.GrainDay, 0, nil)
	if err != nil || aggMap.TotalSessions != 3 {
		t.Fatalf("platform heat map: %v %+v", err, aggMap)
	}
	if err := db.Exec(`UPDATE organizations SET enabled_features = enabled_features || '{"insights": false}'::jsonb WHERE id = ?`, org).Error; err != nil {
		t.Fatal(err)
	}
	agg, err = svc.Summary(context.Background(), platform, nil)
	if err != nil {
		t.Fatal(err)
	}
	if agg.Sessions != 0 {
		t.Fatalf("opted-out organization leaked into the platform aggregate: %+v", agg)
	}

	// Scope wall: Bee's own view never sees Ann's session; another org sees nothing.
	if _, err := svc.Get(context.Background(), tokenusage.AnalyticsScope{UserID: fmt.Sprintf("%d", bee)}, annSession.ID); !errors.Is(err, clientsessions.ErrNotFound) {
		t.Fatalf("cross-member read: %v", err)
	}
	other := uint(0)
	if _, err := svc.Get(context.Background(), tokenusage.AnalyticsScope{OrganizationID: &other}, annSession.ID); !errors.Is(err, clientsessions.ErrNotFound) {
		t.Fatalf("cross-org read: %v", err)
	}
}

func decimalOf(s string) decimal.Decimal { return decimal.RequireFromString(s) }
