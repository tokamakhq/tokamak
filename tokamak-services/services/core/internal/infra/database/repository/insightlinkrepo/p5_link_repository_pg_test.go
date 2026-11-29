package insightlinkrepo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightlink"
	"tokamak/core/internal/infra/database"
)

// The Insights reconciler against real PostgreSQL. Opt-in, serial,
// database-local fixtures in the same shape as clienttelemetryrepo's
// p5CaptureTestDB: a dedicated database, a random schema dropped on cleanup,
// synthetic organization/user ids only, and no role creation.

const (
	p5LinkDatabase      = "tokamak_perf531_tests"
	p5LinkOrgOne   uint = 910061 // Insights on
	p5LinkOrgTwo   uint = 910062 // Insights on
	p5LinkOrgOff   uint = 910063 // Insights off
	p5LinkUserOne  uint = 920061
	p5LinkUserTwo  uint = 920062
	p5LinkKeyOne        = "11000000-0000-4000-8000-000000000061"
	p5LinkKeyTwo        = "11000000-0000-4000-8000-000000000062"
)

func p5LinkTestDB(t testing.TB) *gorm.DB {
	t.Helper()
	if os.Getenv("TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES") != "1" {
		t.Skip("set TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1 for the disposable insights link fixture")
	}
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || !p5LinkDisposable(strings.TrimPrefix(u.Path, "/")) {
		t.Fatal("insights link fixtures require a PostgreSQL URL targeting tokamak_perf531_tests or a perf_* database")
	}
	raw := make([]byte, 6)
	_, err = rand.Read(raw)
	p5LinkOK(t, err, "generate isolated schema suffix")
	schema := "p5_link_" + hex.EncodeToString(raw)
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("lock_timeout", "5000")
	query.Set("statement_timeout", "120000")
	u.RawQuery = query.Encode()
	db, err := database.Connect(database.Config{DatabaseURL: u.String(), MaxIdle: 2, MaxOpen: 4, LogLevel: gormlogger.Silent})
	p5LinkOK(t, err, "connect insights link fixture")
	connection, err := db.DB()
	p5LinkOK(t, err, "get insights link fixture connection")
	t.Cleanup(func() { _ = connection.Close() })
	var actual string
	p5LinkOK(t, db.Raw("SELECT current_database()").Scan(&actual).Error, "verify fixture database")
	if "/"+actual != u.Path {
		t.Fatal("insights link fixture database identity mismatch; no mutations performed")
	}
	t.Cleanup(func() {
		p5LinkOK(t, db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)).Error, "drop isolated insights link schema")
	})
	p5LinkOK(t, database.AutoMigrate(db, schema), "migrate isolated insights link schema")
	p5LinkOK(t, db.Exec(`INSERT INTO organizations(id,public_id,name,slug,enabled_features) VALUES
	 (910061,'org_p5_link_one','Synthetic Link One','p5-link-one','{"insights": true}'::jsonb),
	 (910062,'org_p5_link_two','Synthetic Link Two','p5-link-two','{"insights": true}'::jsonb),
	 (910063,'org_p5_link_off','Synthetic Link Off','p5-link-off','{"insights": false}'::jsonb)`).Error, "seed synthetic organizations")
	p5LinkOK(t, db.Exec(`INSERT INTO users(id,issuer,subject,email,name) VALUES
	 (920061,'synthetic','p5-link-one','p5-link-one@example.invalid','Synthetic One'),
	 (920062,'synthetic','p5-link-two','p5-link-two@example.invalid','Synthetic Two')`).Error, "seed synthetic principals")
	return db
}

// p5LinkDisposable admits only the databases kept for these fixtures: the shared
// tokamak_perf531_tests database, or a dedicated disposable perf_* one.
func p5LinkDisposable(name string) bool {
	return name == p5LinkDatabase || (strings.HasPrefix(name, "perf_") && !strings.Contains(name, "/"))
}

func p5LinkOK(t testing.TB, err error, operation string) {
	t.Helper()
	if err != nil {
		// Never render DSNs or SQL parameters.
		t.Fatalf("%s failed: error_type=%T", operation, err)
	}
}

func p5LinkService(db *gorm.DB, cfg insightlink.Config) *insightlink.Service {
	return insightlink.NewService(NewRepository(db), cfg, zerolog.Nop())
}

func p5LinkRun(t testing.TB, svc *insightlink.Service) insightlink.Stats {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	stats, err := svc.RunOnce(ctx)
	p5LinkOK(t, err, "run insights link tick")
	return stats
}

type p5LinkUsageRow struct {
	Org                 *uint
	User                string
	Key, Client, UA     string
	Session, Launch     string
	Upstream, RequestID string
	Model, Source       string
	Prompt, Completion  int
	Cost                string
	At                  time.Time
}

func p5LinkNull(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func p5LinkOrg(id uint) *uint { return &id }

func p5LinkUsage(t testing.TB, db *gorm.DB, u p5LinkUsageRow) int64 {
	t.Helper()
	if u.User == "" {
		u.User = fmt.Sprint(p5LinkUserOne)
	}
	if u.Source == "" {
		u.Source = "proxy"
	}
	if u.Model == "" {
		u.Model = "synthetic-model"
	}
	if u.Cost == "" {
		u.Cost = "0"
	}
	var org interface{}
	if u.Org != nil {
		org = *u.Org
	}
	var id int64
	p5LinkOK(t, db.Raw(`INSERT INTO token_usage (user_id, organization_id, api_key_id, client_name, user_agent, client_session_id, launch_id,
	 upstream_request_id, request_id, model, provider, source, prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd, created_at)
	 VALUES (?, ?, ?::uuid, ?, ?, ?, ?, ?, ?, ?, 'synthetic', ?, ?, ?, ?, ?::numeric, ?) RETURNING id`,
		u.User, org, p5LinkNull(u.Key), p5LinkNull(u.Client), p5LinkNull(u.UA), p5LinkNull(u.Session), p5LinkNull(u.Launch),
		p5LinkNull(u.Upstream), p5LinkNull(u.RequestID), u.Model, u.Source, u.Prompt, u.Completion, u.Prompt+u.Completion, u.Cost, u.At).Scan(&id).Error, "seed synthetic usage")
	if id == 0 {
		t.Fatal("synthetic usage row was not inserted")
	}
	return id
}

func p5LinkSession(t testing.TB, db *gorm.DB, org, user uint, key, sessionID, launch string, start, last time.Time) string {
	t.Helper()
	id := clientsessions.RowID(org, user, sessionID)
	p5LinkOK(t, db.Exec(`INSERT INTO client_sessions (id, organization_id, user_id, api_key_id, client_name, session_id, started_at, last_seen_at, launch_id, source)
	 VALUES (?, ?, ?, ?, 'claude-code', ?, ?, ?, ?, 'otel')`, id, org, user, p5LinkNull(key), sessionID, start, last, p5LinkNull(launch)).Error, "seed telemetry session")
	return id
}

func p5LinkEvent(t testing.TB, db *gorm.DB, org, user uint, sessionID, requestRef string, at time.Time) {
	t.Helper()
	sum := sha256.Sum256([]byte(fmt.Sprintf("p5-link|%d|%d|%s|%s|%d", org, user, sessionID, requestRef, at.UnixNano())))
	p5LinkOK(t, db.Exec(`INSERT INTO client_telemetry_events (id, organization_id, user_id, signal, client_name, name, operation, model, occurred_at, session_id, request_ref, kind)
	 VALUES (?, ?, ?, 'logs', 'claude-code', 'claude_code.api_request', 'chat', 'synthetic-model', ?, ?, ?, 'api_request')`,
		hex.EncodeToString(sum[:]), org, user, at, sessionID, requestRef).Error, "seed telemetry event")
}

type p5LinkRowLink struct {
	TokenUsageID   int64
	OrganizationID uint
	SessionRowID   *string
	Tier           string
}

func p5LinkLinks(t testing.TB, db *gorm.DB) map[int64]p5LinkRowLink {
	t.Helper()
	var rows []p5LinkRowLink
	p5LinkOK(t, db.Raw(`SELECT token_usage_id, organization_id, session_row_id, tier FROM session_usage_links`).Scan(&rows).Error, "read links")
	out := map[int64]p5LinkRowLink{}
	for _, r := range rows {
		out[r.TokenUsageID] = r
	}
	return out
}

func (l p5LinkRowLink) target() string {
	if l.SessionRowID == nil {
		return ""
	}
	return *l.SessionRowID
}

type p5LinkSessionRow struct {
	ID, SessionID, Source, LinkQuality, ClientName string
	OrganizationID, UserID                         uint
	APIKeyID, LaunchID                             *string
	MeteredRequests, MeteredInputTokens            int64
	MeteredTotalTokens                             int64
	MeteredCostUSD                                 string
	StartedAt, LastSeenAt                          time.Time
}

func p5LinkSessionByID(t testing.TB, db *gorm.DB, id string) (p5LinkSessionRow, bool) {
	t.Helper()
	var row p5LinkSessionRow
	res := db.Raw(`SELECT id, session_id, source, link_quality, client_name, organization_id, user_id, api_key_id, launch_id,
	 metered_requests, metered_input_tokens, metered_total_tokens, metered_cost_usd::text AS metered_cost_usd, started_at, last_seen_at
	 FROM client_sessions WHERE id = ?`, id).Scan(&row)
	p5LinkOK(t, res.Error, "read session")
	return row, res.RowsAffected == 1
}

func p5LinkCount(t testing.TB, db *gorm.DB, sql string, args ...interface{}) int64 {
	t.Helper()
	var n int64
	p5LinkOK(t, db.Raw(sql, args...).Scan(&n).Error, "count fixture rows")
	return n
}

func p5LinkState(t testing.TB, db *gorm.DB, sql string) string {
	t.Helper()
	var s string
	p5LinkOK(t, db.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r.k)::text, '[]') FROM (`+sql+`) r`).Scan(&s).Error, "snapshot state")
	return s
}

// Decisions and rollups without timestamps the writer refreshes.
const (
	p5LinkDecisionsSQL = `SELECT token_usage_id::text AS k, organization_id, session_row_id, tier, usage_created_at FROM session_usage_links`
	p5LinkLinksFullSQL = `SELECT token_usage_id::text AS k, organization_id, session_row_id, tier, usage_created_at, linked_at FROM session_usage_links`
	p5LinkSessionsSQL  = `SELECT id AS k, organization_id, user_id, api_key_id, session_id, source, link_quality, launch_id, client_name, models,
	 started_at, last_seen_at, metered_requests, metered_input_tokens, metered_output_tokens, metered_total_tokens, metered_cost_usd FROM client_sessions`
	p5LinkSessionsFullSQL = `SELECT id AS k, to_jsonb(cs) AS row FROM client_sessions cs`
	p5LinkUsageSQL        = `SELECT id::text AS k, to_jsonb(tu) AS row FROM token_usage tu`
)

// p5LinkAssertScope checks the invariant every tier must hold: a link and its
// target session belong to the request's own organization and user.
func p5LinkAssertScope(t testing.TB, db *gorm.DB) {
	t.Helper()
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM session_usage_links l
	 JOIN token_usage tu ON tu.id = l.token_usage_id AND tu.created_at = l.usage_created_at
	 LEFT JOIN client_sessions cs ON cs.id = l.session_row_id
	 WHERE l.organization_id <> tu.organization_id
	    OR (cs.id IS NOT NULL AND (cs.organization_id <> tu.organization_id OR cs.user_id::text <> tu.user_id))`); n != 0 {
		t.Fatalf("%d links cross organization or user scope", n)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM session_usage_links l LEFT JOIN token_usage tu ON tu.id = l.token_usage_id AND tu.created_at = l.usage_created_at WHERE tu.id IS NULL`); n != 0 {
		t.Fatalf("%d links point at no usage row", n)
	}
}

type p5LinkTierFixture struct {
	ids                map[string]int64
	otel, conv, launch string
	excluded           []int64
}

// p5LinkSeedTiers seeds one request per tier plus rows the reader must skip.
func p5LinkSeedTiers(t testing.TB, db *gorm.DB) p5LinkTierFixture {
	t.Helper()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	one := p5LinkOrg(p5LinkOrgOne)
	f := p5LinkTierFixture{ids: map[string]int64{}}
	f.otel = p5LinkSession(t, db, p5LinkOrgOne, p5LinkUserOne, p5LinkKeyOne, "sess-otel", "L-otel", base, base.Add(30*time.Minute))
	p5LinkEvent(t, db, p5LinkOrgOne, p5LinkUserOne, "sess-otel", "req-up-1", base.Add(time.Minute))
	add := func(name string, u p5LinkUsageRow) { f.ids[name] = p5LinkUsage(t, db, u) }
	add("request", p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", Upstream: "req-up-1", Session: "other-sess", Prompt: 10, Completion: 5, Cost: "0.01", At: base.Add(time.Minute)})
	add("session", p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", Session: "sess-otel", Prompt: 20, Completion: 10, Cost: "0.02", At: base.Add(2 * time.Minute)})
	add("session-api", p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "codex-cli", Session: "conv-new", Model: "gpt-x", Prompt: 1, At: base.Add(3 * time.Minute)})
	add("launch", p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "pi", Launch: "L-otel", Prompt: 40, Cost: "0.04", At: base.Add(40 * time.Minute)})
	add("launch-api", p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "pi", Launch: "L-none", Prompt: 1, At: base.Add(41 * time.Minute)})
	add("window", p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", Prompt: 50, Cost: "0.05", At: base.Add(10 * time.Minute)})
	add("gap-1", p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "droid", Prompt: 3, At: base.Add(60 * time.Minute)})
	add("gap-2", p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "droid", Prompt: 4, At: base.Add(70 * time.Minute)})
	add("none-unknown", p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, UA: "python-requests/2.31", At: base.Add(80 * time.Minute)})
	add("none-nokey", p5LinkUsageRow{Org: one, Client: "claude-code", At: base.Add(90 * time.Minute)})
	// Never read: wrong source, non-numeric user, no organization, opted out.
	f.excluded = []int64{
		p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", Source: "otlp", At: base.Add(5 * time.Minute)}),
		p5LinkUsage(t, db, p5LinkUsageRow{Org: one, User: "svc-account", Key: p5LinkKeyOne, Client: "claude-code", At: base.Add(5 * time.Minute)}),
		p5LinkUsage(t, db, p5LinkUsageRow{Key: p5LinkKeyOne, Client: "claude-code", At: base.Add(5 * time.Minute)}),
		p5LinkUsage(t, db, p5LinkUsageRow{Org: p5LinkOrg(p5LinkOrgOff), Key: p5LinkKeyOne, Client: "claude-code", Upstream: "req-up-1", At: base.Add(time.Minute)}),
	}
	f.conv = clientsessions.RowID(p5LinkOrgOne, p5LinkUserOne, "conv-new")
	f.launch = clientsessions.RowID(p5LinkOrgOne, p5LinkUserOne, insightlink.LaunchSessionPrefix+"L-none")
	return f
}

func TestP5LinkTiersAndRollupPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	f := p5LinkSeedTiers(t, db)
	usageBefore := p5LinkState(t, db, p5LinkUsageSQL)

	stats := p5LinkRun(t, p5LinkService(db, insightlink.Config{}))
	if stats.Linked != 10 || stats.Reevaluated != 0 || stats.Swept != 0 {
		t.Fatalf("stats: %+v", stats)
	}
	wantTiers := map[insightlink.Tier]int{insightlink.TierRequest: 1, insightlink.TierSession: 2, insightlink.TierLaunch: 2, insightlink.TierWindow: 3, insightlink.TierNone: 2}
	for tier, n := range wantTiers {
		if stats.ByTier[tier] != n {
			t.Fatalf("tiers: %+v", stats.ByTier)
		}
	}
	links := p5LinkLinks(t, db)
	if len(links) != 10 {
		t.Fatalf("link rows: %d", len(links))
	}
	for _, id := range f.excluded {
		if _, ok := links[id]; ok {
			t.Fatalf("excluded usage row %d was linked", id)
		}
	}
	gapTarget := links[f.ids["gap-1"]].target()
	want := map[string]struct {
		tier, target string
	}{
		"request": {"request", f.otel}, "session": {"session", f.otel}, "session-api": {"session", f.conv},
		"launch": {"launch", f.otel}, "launch-api": {"launch", f.launch}, "window": {"window", f.otel},
		"gap-1": {"window", gapTarget}, "gap-2": {"window", gapTarget}, "none-unknown": {"none", ""}, "none-nokey": {"none", ""},
	}
	for name, w := range want {
		l := links[f.ids[name]]
		if l.Tier != w.tier || l.target() != w.target || l.OrganizationID != p5LinkOrgOne {
			t.Errorf("%s: %+v want %s→%s", name, l, w.tier, w.target)
		}
	}
	if gapTarget == "" || gapTarget == f.otel {
		t.Fatalf("gap target: %q", gapTarget)
	}
	otel, ok := p5LinkSessionByID(t, db, f.otel)
	// request + session + launch + window = 10+15 / 20+10 / 40 / 50.
	if !ok || otel.Source != "mixed" || otel.LinkQuality != "request" || otel.MeteredRequests != 4 || otel.MeteredInputTokens != 120 || otel.MeteredTotalTokens != 135 || otel.MeteredCostUSD != "0.12000000" {
		t.Fatalf("telemetry session rollup: %+v", otel)
	}
	conv, ok := p5LinkSessionByID(t, db, f.conv)
	if !ok || conv.Source != "api" || conv.LinkQuality != "session" || conv.ClientName != "codex-cli" || conv.MeteredRequests != 1 {
		t.Fatalf("session-tier api row: %+v", conv)
	}
	launch, ok := p5LinkSessionByID(t, db, f.launch)
	if !ok || launch.Source != "api" || launch.LinkQuality != "launch" || launch.LaunchID == nil || *launch.LaunchID != "L-none" || launch.SessionID != "launch:L-none" {
		t.Fatalf("launch api row: %+v", launch)
	}
	gap, ok := p5LinkSessionByID(t, db, gapTarget)
	if !ok || gap.Source != "api" || gap.LinkQuality != "window" || gap.MeteredRequests != 2 || len(gap.SessionID) != 28 || gap.SessionID[:4] != insightlink.GapSessionPrefix ||
		gap.APIKeyID == nil || *gap.APIKeyID != p5LinkKeyTwo || gap.ClientName != "droid" || gap.LastSeenAt.Sub(gap.StartedAt) != 10*time.Minute {
		t.Fatalf("gap api row: %+v", gap)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM client_sessions WHERE source = 'api'`); n != 3 {
		t.Fatalf("api sessions: %d", n)
	}
	p5LinkAssertScope(t, db)
	if after := p5LinkState(t, db, p5LinkUsageSQL); after != usageBefore {
		t.Fatal("the reconciler changed token_usage")
	}
}

func TestP5LinkIdempotentRerunAndReevaluationPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	p5LinkSeedTiers(t, db)
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	links, sessions := p5LinkState(t, db, p5LinkLinksFullSQL), p5LinkState(t, db, p5LinkSessionsFullSQL)
	decisions, rollups := p5LinkState(t, db, p5LinkDecisionsSQL), p5LinkState(t, db, p5LinkSessionsSQL)

	// Immediate re-run: nothing unlinked, nothing decided before now−interval.
	probe := newP5LinkProbe(t, db)
	probe.start()
	stats := p5LinkRun(t, svc)
	got := probe.stop()
	if stats.Linked != 0 || stats.Reevaluated != 0 || stats.Swept != 0 {
		t.Fatalf("re-run stats: %+v", stats)
	}
	// A quiet tick is six statements: the single-owner lock and its release,
	// the scan state (cursor and frontier), Unlinked, Stale and the Sweep
	// DELETE (which runs, and opens a transaction, even with nothing to
	// delete). A cursor that did not move is not rewritten.
	if got.total() != 6 || got.reads != 5 || got.writes != 1 || got.writeStmts["session_usage_links"] != 1 || got.rowsWritten != 0 {
		t.Fatalf("quiet tick statements: %s", got)
	}
	if p5LinkState(t, db, p5LinkLinksFullSQL) != links || p5LinkState(t, db, p5LinkSessionsFullSQL) != sessions {
		t.Fatal("a quiet re-run rewrote links or sessions")
	}

	// Age every decision past the interval: the weak ones are re-evaluated
	// and decided identically.
	p5LinkOK(t, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
	probe.start()
	stats = p5LinkRun(t, svc)
	got = probe.stop()
	// session-api and launch-api (request-derived targets), window, gap-1, gap-2 (window), two none.
	if stats.Linked != 0 || stats.Reevaluated != 7 || stats.Unchanged != 7 {
		t.Fatalf("re-evaluation stats: %+v", stats)
	}
	if p5LinkState(t, db, p5LinkDecisionsSQL) != decisions || p5LinkState(t, db, p5LinkSessionsSQL) != rollups {
		t.Fatal("re-evaluation changed decisions or rollups for unchanged evidence")
	}
	// The decision time still advances (the rotation moves on), but nothing
	// else is written: not one client_sessions row, not even its timestamps.
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM session_usage_links WHERE linked_at > now() - interval '5 minutes'`); n != 7 {
		t.Fatalf("re-evaluated link rows re-stamped: %d, want 7", n)
	}
	if p5LinkState(t, db, p5LinkSessionsFullSQL) != sessions {
		t.Fatal("re-evaluation of unchanged evidence rewrote client_sessions rows")
	}
	if got.rowsByTable["client_sessions"] != 0 || got.rowsByTable["session_usage_links"] != 7 {
		t.Fatalf("re-evaluation of 7 unchanged weak links wrote: %s", got)
	}
	t.Logf("re-evaluation of 7 unchanged weak links: %s", got)
	p5LinkAssertScope(t, db)
}

func TestP5LinkLookbackRetentionAndSweepPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	one := p5LinkOrg(p5LinkOrgOne)
	old := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", At: now.Add(-94 * 24 * time.Hour)})
	mid := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", At: now.Add(-72 * time.Hour)})
	recent := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", At: now.Add(-time.Hour)})
	// An aged-out request already linked to a telemetry session that carries its figures.
	sweptAt := now.Add(-95 * 24 * time.Hour)
	swept := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "claude-code", Prompt: 9, At: sweptAt})
	aged := p5LinkSession(t, db, p5LinkOrgOne, p5LinkUserOne, p5LinkKeyTwo, "aged", "", sweptAt, sweptAt.Add(time.Minute))
	p5LinkOK(t, db.Exec(`UPDATE client_sessions SET source = 'mixed', metered_requests = 1, metered_input_tokens = 9, link_quality = 'window' WHERE id = ?`, aged).Error, "seed aged rollup")
	p5LinkOK(t, db.Exec(`INSERT INTO session_usage_links (token_usage_id, usage_created_at, organization_id, session_row_id, tier) VALUES (?, ?, ?, ?, 'window')`,
		swept, sweptAt, p5LinkOrgOne, aged).Error, "seed aged link")

	svc := p5LinkService(db, insightlink.Config{})
	stats := p5LinkRun(t, svc)
	if stats.Linked != 2 || stats.Swept != 1 {
		t.Fatalf("first tick: %+v", stats)
	}
	links := p5LinkLinks(t, db)
	if _, ok := links[old]; ok {
		t.Fatal("a request older than the retention was linked")
	}
	if _, ok := links[swept]; ok {
		t.Fatal("the aged-out link survived the sweep")
	}
	if a, _ := p5LinkSessionByID(t, db, aged); a.Source != "otel" || a.MeteredRequests != 0 || a.MeteredInputTokens != 0 || a.LinkQuality != "none" {
		t.Fatalf("swept session not reset: %+v", a)
	}
	midGap, recentGap := links[mid].target(), links[recent].target()
	if links[mid].Tier != "window" || links[recent].Tier != "window" || midGap == "" || recentGap == "" || midGap == recentGap {
		t.Fatalf("gap links: %+v %+v", links[mid], links[recent])
	}

	// Late telemetry covering both requests: only the one inside the lookback moves.
	tel := p5LinkSession(t, db, p5LinkOrgOne, p5LinkUserOne, p5LinkKeyOne, "late", "", now.Add(-73*time.Hour), now)
	p5LinkOK(t, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
	stats = p5LinkRun(t, svc)
	if stats.Reevaluated != 1 || stats.Linked != 0 {
		t.Fatalf("re-evaluation inside lookback: %+v", stats)
	}
	links = p5LinkLinks(t, db)
	if links[recent].target() != tel || links[recent].Tier != "window" {
		t.Fatalf("recent request not moved to late telemetry: %+v", links[recent])
	}
	if links[mid].target() != midGap {
		t.Fatalf("request outside the lookback was re-linked: %+v", links[mid])
	}
	if _, ok := p5LinkSessionByID(t, db, recentGap); ok {
		t.Fatal("emptied request-derived session was not dropped")
	}
	if _, ok := p5LinkSessionByID(t, db, midGap); !ok {
		t.Fatal("request-derived session outside the lookback disappeared")
	}
	if s, _ := p5LinkSessionByID(t, db, tel); s.Source != "mixed" || s.MeteredRequests != 1 || s.LinkQuality != "window" {
		t.Fatalf("late telemetry rollup: %+v", s)
	}
	p5LinkAssertScope(t, db)
}

func TestP5LinkScopeIsolationPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	one, two, off := p5LinkOrg(p5LinkOrgOne), p5LinkOrg(p5LinkOrgTwo), p5LinkOrg(p5LinkOrgOff)
	u1, u2 := fmt.Sprint(p5LinkUserOne), fmt.Sprint(p5LinkUserTwo)
	// Evidence exists only for organization one / user one.
	shared := p5LinkSession(t, db, p5LinkOrgOne, p5LinkUserOne, p5LinkKeyOne, "shared-sess", "L-shared", base, base.Add(time.Hour))
	p5LinkEvent(t, db, p5LinkOrgOne, p5LinkUserOne, "shared-sess", "req-shared", base.Add(5*time.Minute))
	ids := map[string]int64{
		"own":           p5LinkUsage(t, db, p5LinkUsageRow{Org: one, User: u1, Key: p5LinkKeyOne, Client: "claude-code", Upstream: "req-shared", At: base.Add(5 * time.Minute)}),
		"org2-ref-sess": p5LinkUsage(t, db, p5LinkUsageRow{Org: two, User: u1, Key: p5LinkKeyOne, Client: "claude-code", Upstream: "req-shared", Session: "shared-sess", At: base.Add(5 * time.Minute)}),
		"user2-sess":    p5LinkUsage(t, db, p5LinkUsageRow{Org: one, User: u2, Key: p5LinkKeyOne, Client: "claude-code", Session: "shared-sess", At: base.Add(6 * time.Minute)}),
		"org2-launch":   p5LinkUsage(t, db, p5LinkUsageRow{Org: two, User: u1, Key: p5LinkKeyOne, Client: "claude-code", Launch: "L-shared", At: base.Add(7 * time.Minute)}),
		"org2-window":   p5LinkUsage(t, db, p5LinkUsageRow{Org: two, User: u1, Key: p5LinkKeyOne, Client: "claude-code", At: base.Add(8 * time.Minute)}),
		"user2-window":  p5LinkUsage(t, db, p5LinkUsageRow{Org: one, User: u2, Key: p5LinkKeyOne, Client: "claude-code", At: base.Add(9 * time.Minute)}),
	}
	optedOut := p5LinkUsage(t, db, p5LinkUsageRow{Org: off, User: u1, Key: p5LinkKeyOne, Client: "claude-code", Upstream: "req-shared", At: base.Add(5 * time.Minute)})

	svc := p5LinkService(db, insightlink.Config{})
	if stats := p5LinkRun(t, svc); stats.Linked != len(ids) {
		t.Fatalf("stats: %+v", stats)
	}
	links := p5LinkLinks(t, db)
	want := map[string]struct{ tier, target string }{
		"own":           {"request", shared},
		"org2-ref-sess": {"session", clientsessions.RowID(p5LinkOrgTwo, p5LinkUserOne, "shared-sess")},
		"user2-sess":    {"session", clientsessions.RowID(p5LinkOrgOne, p5LinkUserTwo, "shared-sess")},
		"org2-launch":   {"launch", clientsessions.RowID(p5LinkOrgTwo, p5LinkUserOne, insightlink.LaunchSessionPrefix+"L-shared")},
	}
	for name, w := range want {
		if l := links[ids[name]]; l.Tier != w.tier || l.target() != w.target {
			t.Errorf("%s: %+v want %s→%s", name, l, w.tier, w.target)
		}
	}
	for _, name := range []string{"org2-window", "user2-window"} {
		if l := links[ids[name]]; l.Tier != "window" || l.target() == shared || l.target() == "" {
			t.Errorf("%s joined another scope's telemetry window: %+v", name, l)
		}
	}
	if _, ok := links[optedOut]; ok {
		t.Fatal("an opted-out organization's request was linked")
	}
	if s, _ := p5LinkSessionByID(t, db, shared); s.MeteredRequests != 1 {
		t.Fatalf("shared telemetry session absorbed other scopes: %+v", s)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM client_sessions WHERE organization_id = ?`, p5LinkOrgOff); n != 0 {
		t.Fatalf("sessions built for an opted-out organization: %d", n)
	}
	p5LinkAssertScope(t, db)
	// Re-evaluation keeps the same walls.
	p5LinkOK(t, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
	p5LinkRun(t, svc)
	p5LinkAssertScope(t, db)
	if s, _ := p5LinkSessionByID(t, db, shared); s.MeteredRequests != 1 {
		t.Fatalf("re-evaluation leaked into the shared session: %+v", s)
	}
}

func TestP5LinkBacklogOrderAndGapContinuityPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	base := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
	one, two := p5LinkOrg(p5LinkOrgOne), p5LinkOrg(p5LinkOrgTwo)
	for i := 0; i < 25; i++ {
		p5LinkUsage(t, db, p5LinkUsageRow{Org: one, User: fmt.Sprint(p5LinkUserOne), Key: p5LinkKeyOne, Client: "claude-code", Prompt: 1, At: base.Add(time.Duration(i) * time.Minute)})
	}
	b := p5LinkUsage(t, db, p5LinkUsageRow{Org: two, User: fmt.Sprint(p5LinkUserTwo), Key: p5LinkKeyTwo, Client: "claude-code", At: base.Add(30 * time.Minute)})
	svc := p5LinkService(db, insightlink.Config{Batch: 5, MaxPasses: 2})
	var perTick []int
	firstB := 0
	for tick := 1; tick <= 4; tick++ {
		perTick = append(perTick, p5LinkRun(t, svc).Linked)
		if _, ok := p5LinkLinks(t, db)[b]; ok && firstB == 0 {
			firstB = tick
		}
	}
	// OBSERVED: one global oldest-first queue capped at Batch×MaxPasses rows per tick.
	if fmt.Sprint(perTick) != "[10 10 6 0]" || firstB != 3 {
		t.Fatalf("per tick %v; other owner first linked on tick %d", perTick, firstB)
	}
	// Five passes over three ticks still built exactly one gap session.
	var rows []struct {
		MeteredRequests int64
	}
	p5LinkOK(t, db.Raw(`SELECT metered_requests FROM client_sessions WHERE source = 'api' AND organization_id = ?`, p5LinkOrgOne).Scan(&rows).Error, "read gap sessions")
	if len(rows) != 1 || rows[0].MeteredRequests != 25 {
		t.Fatalf("gap continuity across passes: %+v", rows)
	}
	p5LinkAssertScope(t, db)
}

// Unlinked and Stale admit the same organizations: once an organization
// switches Insights off its links are left exactly as they are (the sweep ages
// them out) — neither re-evaluated nor its request-derived sessions rewritten.
func TestP5LinkStaleReevaluationAfterOptOutPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	one := p5LinkOrg(p5LinkOrgOne)
	first := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", At: base})
	svc := p5LinkService(db, insightlink.Config{})
	if stats := p5LinkRun(t, svc); stats.Linked != 1 {
		t.Fatalf("opted-in tick: %+v", stats)
	}
	p5LinkOK(t, db.Exec(`UPDATE organizations SET enabled_features = enabled_features || '{"insights": false}'::jsonb WHERE id = ?`, p5LinkOrgOne).Error, "opt out")
	later := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "claude-code", At: base.Add(time.Minute)})
	p5LinkOK(t, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
	links, sessions := p5LinkState(t, db, p5LinkLinksFullSQL), p5LinkState(t, db, p5LinkSessionsFullSQL)
	stats := p5LinkRun(t, svc)
	if _, ok := p5LinkLinks(t, db)[later]; ok || stats.Linked != 0 {
		t.Fatalf("a new request of an opted-out organization was linked: %+v", stats)
	}
	if stats.Reevaluated != 0 {
		t.Fatalf("weak links of an opted-out organization were re-evaluated: %+v", stats)
	}
	if p5LinkState(t, db, p5LinkLinksFullSQL) != links || p5LinkState(t, db, p5LinkSessionsFullSQL) != sessions {
		t.Fatal("an opted-out organization's links or sessions were rewritten")
	}
	if l := p5LinkLinks(t, db)[first]; l.Tier != "window" {
		t.Fatalf("the opted-out link was dropped instead of left for the sweep: %+v", l)
	}
	// Switching back on resumes both passes.
	p5LinkOK(t, db.Exec(`UPDATE organizations SET enabled_features = enabled_features || '{"insights": true}'::jsonb WHERE id = ?`, p5LinkOrgOne).Error, "opt in")
	if stats := p5LinkRun(t, svc); stats.Linked != 1 || stats.Reevaluated != 1 {
		t.Fatalf("opted back in: %+v", stats)
	}
}

// p5LinkHold takes the reconciler's tick lock on a connection of its own, the
// way another core replica mid-tick holds it.
func p5LinkHold(t testing.TB, db *gorm.DB) (release func()) {
	t.Helper()
	sqlDB, err := db.DB()
	p5LinkOK(t, err, "get fixture pool")
	conn, err := sqlDB.Conn(context.Background())
	p5LinkOK(t, err, "pin holder connection")
	var ok bool
	p5LinkOK(t, conn.QueryRowContext(context.Background(), `SELECT pg_try_advisory_lock(`+tickLockKey+`)`).Scan(&ok), "hold tick lock")
	if !ok {
		t.Fatal("the tick lock was already held")
	}
	return func() {
		var released bool
		p5LinkOK(t, conn.QueryRowContext(context.Background(), `SELECT pg_advisory_unlock(`+tickLockKey+`)`).Scan(&released), "release tick lock")
		_ = conn.Close()
		if !released {
			t.Fatal("holder did not hold the tick lock")
		}
	}
}

// p5LinkLockFree reports whether nobody holds the tick lock now, by taking
// and releasing it from a session of its own.
func p5LinkLockFree(t testing.TB, db *gorm.DB) bool {
	t.Helper()
	sqlDB, err := db.DB()
	p5LinkOK(t, err, "get fixture pool")
	conn, err := sqlDB.Conn(context.Background())
	p5LinkOK(t, err, "pin probe connection")
	defer func() { _ = conn.Close() }()
	var ok bool
	p5LinkOK(t, conn.QueryRowContext(context.Background(), `SELECT pg_try_advisory_lock(`+tickLockKey+`)`).Scan(&ok), "probe tick lock")
	if ok {
		p5LinkOK(t, conn.QueryRowContext(context.Background(), `SELECT pg_advisory_unlock(`+tickLockKey+`)`).Scan(&ok), "release probe lock")
	}
	return ok
}

func TestP5LinkTickIsSingleOwnerPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	f := p5LinkSeedTiers(t, db)
	svc := p5LinkService(db, insightlink.Config{})

	// Another replica mid-tick: this one reads and writes nothing.
	release := p5LinkHold(t, db)
	probe := newP5LinkProbe(t, db)
	probe.start()
	stats := p5LinkRun(t, svc)
	got := probe.stop()
	if !stats.Skipped || stats.Linked != 0 || len(p5LinkLinks(t, db)) != 0 {
		t.Fatalf("tick ran while another process held it: %+v", stats)
	}
	if got.total() != 1 || got.writes != 0 {
		t.Fatalf("a skipped tick ran more than the lock attempt: %s", got)
	}
	release()

	// Through Exclusive itself: a tick started while one is in progress skips.
	repo := NewRepository(db)
	var inner insightlink.Stats
	ran, err := repo.Exclusive(context.Background(), func(insightlink.Repository) error {
		inner = p5LinkRun(t, svc)
		return nil
	})
	if err != nil || !ran || !inner.Skipped {
		t.Fatalf("nested tick: ran=%v err=%v inner=%+v", ran, err, inner)
	}
	if !p5LinkLockFree(t, db) {
		t.Fatal("the lock outlived Exclusive")
	}

	// A failing or panicking tick still releases the lock.
	boom := errors.New("boom")
	if _, err := repo.Exclusive(context.Background(), func(insightlink.Repository) error { return boom }); err == nil {
		t.Fatal("tick error was swallowed")
	}
	if !p5LinkLockFree(t, db) {
		t.Fatal("a failed tick left the lock held")
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = repo.Exclusive(context.Background(), func(insightlink.Repository) error { panic("tick panic") })
	}()
	if !p5LinkLockFree(t, db) {
		t.Fatal("a panicking tick left the lock held")
	}

	// Cancellation can discard the connection instead of confirming an unlock.
	// Client close does not wait for the backend to process the disconnect, so
	// observe bounded release from a session pinned before the tick starts.
	observer := p5LinkLockObserver(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	_, _ = repo.Exclusive(ctx, func(pinned insightlink.Repository) error {
		cancel()
		_, err := pinned.Unlinked(ctx, time.Now().Add(-time.Hour), 0, 1)
		return err
	})
	if !p5LinkLockReleasedWithin(t, observer, 2*time.Second) {
		t.Fatal("a cancelled tick left the lock held after the backend teardown deadline")
	}

	// Free again: the tick runs and links everything.
	if stats := p5LinkRun(t, svc); stats.Skipped || stats.Linked != len(f.ids) {
		t.Fatalf("free tick: %+v", stats)
	}
	p5LinkAssertScope(t, db)
}

// Concurrent replicas (smoke): of several ticks started together, those that
// overlap skip and every row is linked once. Whether the goroutines actually
// overlap is up to the scheduler; TestP5LinkTickIsSingleOwnerPostgres is the
// deterministic proof of the exclusion.
func TestP5LinkConcurrentReplicasPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	f := p5LinkSeedTiers(t, db)
	const replicas = 3
	results := make(chan insightlink.Stats, replicas)
	start := make(chan struct{})
	for i := 0; i < replicas; i++ {
		svc := p5LinkService(db, insightlink.Config{})
		go func() {
			<-start
			stats, err := svc.RunOnce(context.Background())
			if err != nil {
				stats.Linked = -1
			}
			results <- stats
		}()
	}
	close(start)
	linked := 0
	for i := 0; i < replicas; i++ {
		s := <-results
		if s.Linked < 0 {
			t.Fatal("a replica tick failed")
		}
		if s.Skipped && s.Linked != 0 {
			t.Fatalf("skipped tick linked: %+v", s)
		}
		linked += s.Linked
	}
	if linked != len(f.ids) || len(p5LinkLinks(t, db)) != len(f.ids) {
		t.Fatalf("replicas linked %d rows in total, want each row once (%d)", linked, len(f.ids))
	}
	p5LinkAssertScope(t, db)
}

// A request that extends a request-derived session still widens it and rolls
// it up; the guarded upsert only skips rows it would leave unchanged.
func TestP5LinkGuardedWritesStillExtendPostgres(t *testing.T) {
	db := p5LinkTestDB(t)
	f := p5LinkSeedTiers(t, db)
	svc := p5LinkService(db, insightlink.Config{})
	p5LinkRun(t, svc)
	gapTarget := p5LinkLinks(t, db)[f.ids["gap-1"]].target()
	gapBefore, _ := p5LinkSessionByID(t, db, gapTarget)
	convBefore, _ := p5LinkSessionByID(t, db, f.conv)
	one := p5LinkOrg(p5LinkOrgOne)
	gap3 := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyTwo, Client: "droid", Prompt: 5, At: gapBefore.LastSeenAt.Add(5 * time.Minute)})
	conv2 := p5LinkUsage(t, db, p5LinkUsageRow{Org: one, Key: p5LinkKeyOne, Client: "codex-cli", Session: "conv-new", Model: "gpt-y", Prompt: 2, At: convBefore.LastSeenAt.Add(time.Minute)})
	if stats := p5LinkRun(t, svc); stats.Linked != 2 {
		t.Fatalf("stats: %+v", stats)
	}
	links := p5LinkLinks(t, db)
	if links[gap3].target() != gapTarget || links[conv2].target() != f.conv {
		t.Fatalf("new requests did not join their sessions: %+v %+v", links[gap3], links[conv2])
	}
	gap, _ := p5LinkSessionByID(t, db, gapTarget)
	if gap.MeteredRequests != 3 || gap.MeteredInputTokens != 12 || !gap.LastSeenAt.Equal(gapBefore.LastSeenAt.Add(5*time.Minute)) {
		t.Fatalf("gap session not extended: %+v", gap)
	}
	conv, _ := p5LinkSessionByID(t, db, f.conv)
	if conv.MeteredRequests != 2 || !conv.LastSeenAt.Equal(convBefore.LastSeenAt.Add(time.Minute)) {
		t.Fatalf("session-tier api row not extended: %+v", conv)
	}
	if n := p5LinkCount(t, db, `SELECT COUNT(*) FROM client_sessions WHERE id = ? AND models = ARRAY['gpt-x','gpt-y']::text[]`, f.conv); n != 1 {
		t.Fatal("session-tier api row models not unioned")
	}
	// Every touched session is still recomputed under unchanged links; only
	// the write is skipped when nothing differs. A rollup that disagrees with
	// the ledger (here forced; in production a figure that moved after the
	// link) is rewritten by the next re-evaluation.
	p5LinkOK(t, db.Exec(`UPDATE client_sessions SET metered_requests = 99, metered_cost_usd = 9 WHERE id = ?`, gapTarget).Error, "corrupt a rollup")
	p5LinkOK(t, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
	if stats := p5LinkRun(t, svc); stats.Reevaluated == 0 || stats.Unchanged != stats.Reevaluated {
		t.Fatalf("re-evaluation: %+v", stats)
	}
	if gap, _ = p5LinkSessionByID(t, db, gapTarget); gap.MeteredRequests != 3 || gap.MeteredCostUSD != "0.00000000" {
		t.Fatalf("rollup not restored from the ledger under unchanged links: %+v", gap)
	}
	p5LinkAssertScope(t, db)
}
