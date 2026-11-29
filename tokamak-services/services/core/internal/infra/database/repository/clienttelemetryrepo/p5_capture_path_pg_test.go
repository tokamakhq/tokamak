package clienttelemetryrepo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/clienttelemetry"
	"tokamak/core/internal/infra/database"
)

const (
	p5CaptureDatabase       = "tokamak_perf531_tests"
	p5CaptureMaxEvents      = 200
	p5CaptureOrgOne    uint = 910051
	p5CaptureOrgTwo    uint = 910052
	p5CaptureUserOne   uint = 920051
	p5CaptureUserTwo   uint = 920052
)

var p5CaptureTime = time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)

// These fixtures are deliberately opt-in, serial and database-local. Verify the
// actual database before AutoMigrate or any fixture mutation; never create roles.
func p5CaptureTestDB(t testing.TB) *gorm.DB {
	t.Helper()
	if os.Getenv("TOKAMAK_TEST_ALLOW_CAPTURE_FIXTURES") != "1" {
		t.Skip("set TOKAMAK_TEST_ALLOW_CAPTURE_FIXTURES=1 for the disposable capture fixture")
	}
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Path != "/"+p5CaptureDatabase {
		t.Fatal("capture fixtures require a PostgreSQL URL targeting tokamak_perf531_tests")
	}
	raw := make([]byte, 6)
	p5CaptureOK(t, randFill(raw), "generate isolated schema suffix")
	schema := "p5_capture_" + hex.EncodeToString(raw)
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("lock_timeout", "5000")
	query.Set("statement_timeout", "30000")
	u.RawQuery = query.Encode()
	db, err := database.Connect(database.Config{
		DatabaseURL: u.String(), MaxIdle: 2, MaxOpen: 4, LogLevel: gormlogger.Silent,
	})
	p5CaptureOK(t, err, "connect capture fixture")
	connection, err := db.DB()
	p5CaptureOK(t, err, "get capture fixture connection")
	t.Cleanup(func() { _ = connection.Close() })
	var actual string
	p5CaptureOK(t, db.Raw("SELECT current_database()").Scan(&actual).Error, "verify fixture database")
	if actual != p5CaptureDatabase {
		t.Fatal("capture fixture database identity mismatch; no mutations performed")
	}
	t.Cleanup(func() {
		p5CaptureOK(t, db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)).Error, "drop isolated capture schema")
	})
	p5CaptureOK(t, database.AutoMigrate(db, schema), "migrate isolated capture schema")
	p5CaptureOK(t, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES
	 (910051,'org_p5_capture_one','Synthetic One','p5-capture-one'),
	 (910052,'org_p5_capture_two','Synthetic Two','p5-capture-two')`).Error, "seed synthetic organizations")
	p5CaptureOK(t, db.Exec(`INSERT INTO users(id,issuer,subject,email,name) VALUES
	 (920051,'synthetic','p5-capture-one','p5-capture-one@example.invalid','Synthetic One'),
	 (920052,'synthetic','p5-capture-two','p5-capture-two@example.invalid','Synthetic Two')`).Error, "seed synthetic principals")
	return db
}

func randFill(raw []byte) error {
	_, err := rand.Read(raw)
	return err
}

func p5CaptureOK(t testing.TB, err error, operation string) {
	t.Helper()
	if err != nil {
		// Do not render DSNs, SQL parameters, prompt text or PostgreSQL row details.
		t.Fatalf("%s failed: error_type=%T", operation, err)
	}
}

func p5CaptureScope(org, user uint, key string, team uint) clienttelemetry.Scope {
	scope := clienttelemetry.Scope{OrganizationID: &org, UserID: user}
	if key != "" {
		scope.APIKeyID = &key
	}
	if team != 0 {
		scope.TeamID = &team
	}
	return scope
}

func p5CaptureDefaultScope() clienttelemetry.Scope {
	return p5CaptureScope(p5CaptureOrgOne, p5CaptureUserOne, "11000000-0000-4000-8000-000000000001", 930051)
}

type p5CapturePolicy map[uint]bool

func (p p5CapturePolicy) PromptCaptureEnabled(_ context.Context, org uint) bool { return p[org] }

func p5CaptureService(db *gorm.DB, policy p5CapturePolicy) *clienttelemetry.Service {
	return clienttelemetry.NewServiceWithCapture(NewRepository(db), policy)
}

type p5CaptureWriteStats struct {
	Events, Sessions, Captures, Pending int
	Injected                            bool
}

type p5CaptureWriteProbe struct {
	db     *gorm.DB
	active bool
	stage  string
	stats  p5CaptureWriteStats
}

// GORM executes repository Raw(...).Scan writes through the Row callback and
// repository Exec writes through the Raw callback. Registering both after the
// database operation counts statements that actually reached PostgreSQL and
// lets the fixture inject an error after a stage write, without changing
// Repository or production SQL. The callback is active only around one ingest.
func newP5CaptureWriteProbe(t testing.TB, db *gorm.DB) *p5CaptureWriteProbe {
	t.Helper()
	probe := &p5CaptureWriteProbe{db: db}
	p5CaptureOK(t, db.Callback().Row().After("gorm:row").Register("p5_capture_write_probe_row", probe.observe), "register row write probe")
	p5CaptureOK(t, db.Callback().Raw().After("gorm:raw").Register("p5_capture_write_probe_raw", probe.observe), "register raw write probe")
	t.Cleanup(func() {
		p5CaptureOK(t, db.Callback().Row().Remove("p5_capture_write_probe_row"), "remove row write probe")
		p5CaptureOK(t, db.Callback().Raw().Remove("p5_capture_write_probe_raw"), "remove raw write probe")
	})
	return probe
}

func (p *p5CaptureWriteProbe) start(stage string) {
	p.stats = p5CaptureWriteStats{}
	p.stage = stage
	p.active = true
}

func (p *p5CaptureWriteProbe) stop() p5CaptureWriteStats {
	p.active = false
	return p.stats
}

func (p *p5CaptureWriteProbe) observe(tx *gorm.DB) {
	if !p.active || tx.Error != nil {
		return
	}
	sql := strings.ToLower(strings.TrimSpace(tx.Statement.SQL.String()))
	kind := ""
	switch {
	case strings.HasPrefix(sql, "insert into client_telemetry_events"):
		p.stats.Events++
		kind = "events"
	case strings.HasPrefix(sql, "insert into client_sessions"):
		p.stats.Sessions++
		kind = "sessions"
	case strings.HasPrefix(sql, "insert into client_prompt_captures"):
		p.stats.Captures++
		kind = "captures"
	case strings.HasPrefix(sql, "update client_session_summaries"):
		p.stats.Pending++
		kind = "pending"
	}
	if kind == p.stage && !p.stats.Injected {
		p.stats.Injected = true
		tx.AddError(fmt.Errorf("synthetic p5 capture failure at %s write", kind))
	}
}

func p5CaptureEvent(index int, session string, prompt bool) clienttelemetry.Event {
	e := clienttelemetry.Event{
		ID: fmt.Sprintf("p5-capture-event-%03d", index), Signal: "logs", Client: "claude-code",
		Name: "claude_code.api_request", Kind: clienttelemetry.KindAPIRequest, Operation: "chat",
		Model: "synthetic-model", OccurredAt: p5CaptureTime.Add(time.Duration(index) * time.Second),
		Data: json.RawMessage(`{}`), SessionID: session,
		Attrs: map[string]string{"terminal_type": "synthetic-terminal"},
	}
	if prompt {
		e.Name, e.Kind = "claude_code.user_prompt", clienttelemetry.KindUserPrompt
		e.PromptText = fmt.Sprintf("Synthetic capture fixture prompt %03d", index)
	}
	return e
}

func p5CaptureIngest(t testing.TB, service *clienttelemetry.Service, scope clienttelemetry.Scope, events []clienttelemetry.Event) {
	t.Helper()
	if len(events) > p5CaptureMaxEvents {
		t.Fatal("capture fixture exceeds 200 input events")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p5CaptureOK(t, service.Ingest(ctx, scope, events), "ingest synthetic capture export")
}

func p5CaptureOwnedID(t testing.TB, scope clienttelemetry.Scope, e clienttelemetry.Event) string {
	t.Helper()
	identity, err := json.Marshal(struct {
		Scope      clienttelemetry.Scope
		Signal, ID string
	}{scope, e.Signal, e.ID})
	p5CaptureOK(t, err, "encode synthetic event identity")
	hash := sha256.Sum256(identity)
	return hex.EncodeToString(hash[:])
}

func p5CaptureSeedSession(t testing.TB, db *gorm.DB, scope clienttelemetry.Scope, session string, pending int64) string {
	t.Helper()
	id := clientsessions.RowID(*scope.OrganizationID, scope.UserID, session)
	p5CaptureOK(t, db.Exec(`INSERT INTO client_sessions
	 (id,organization_id,user_id,team_id,api_key_id,client_name,session_id,started_at,last_seen_at)
	 VALUES (?,?,?,?,?,'unknown',?,?,?)`, id, *scope.OrganizationID, scope.UserID, scope.TeamID, scope.APIKeyID, session, p5CaptureTime, p5CaptureTime).Error, "seed existing session")
	p5CaptureOK(t, db.Exec(`INSERT INTO client_session_summaries
	 (session_row_id,organization_id,user_id,summary,prompts_covered,prompts_pending,model)
	 VALUES (?,?,?,'Synthetic existing summary',2,?,'synthetic-model')`, id, *scope.OrganizationID, scope.UserID, pending).Error, "seed existing summary")
	return id
}

func p5CaptureSeedPrompt(t testing.TB, db *gorm.DB, scope clienttelemetry.Scope, e clienttelemetry.Event, prompt string) {
	t.Helper()
	id := clientsessions.RowID(*scope.OrganizationID, scope.UserID, e.SessionID)
	p5CaptureOK(t, db.Exec(`INSERT INTO client_prompt_captures
	 (event_id,organization_id,user_id,session_row_id,occurred_at,prompt) VALUES (?,?,?,?,?,?)`,
		p5CaptureOwnedID(t, scope, e), *scope.OrganizationID, scope.UserID, id, e.OccurredAt, prompt).Error, "seed existing capture conflict")
}

func p5CaptureCount(t testing.TB, db *gorm.DB, sql string, args ...interface{}) int64 {
	t.Helper()
	var n int64
	p5CaptureOK(t, db.Raw(sql, args...).Scan(&n).Error, "read synthetic fixture count")
	return n
}

func p5CaptureAssertTotals(t testing.TB, db *gorm.DB, events, sessions, captures int64) {
	t.Helper()
	for _, check := range []struct {
		table string
		want  int64
	}{{"client_telemetry_events", events}, {"client_sessions", sessions}, {"client_prompt_captures", captures}} {
		if got := p5CaptureCount(t, db, "SELECT COUNT(*) FROM "+check.table); got != check.want {
			t.Fatalf("table=%s rows=%d want=%d", check.table, got, check.want)
		}
	}
	if p5CaptureCount(t, db, `SELECT COUNT(*) FROM client_prompt_captures c
	 JOIN client_sessions s ON s.id=c.session_row_id
	 WHERE c.organization_id<>s.organization_id OR c.user_id<>s.user_id`) != 0 {
		t.Fatal("capture scope disagrees with its authoritative session")
	}
}

func p5CaptureAssertSession(t testing.TB, db *gorm.DB, scope clienttelemetry.Scope, session string, events, prompts, api, pending int64) {
	t.Helper()
	id := clientsessions.RowID(*scope.OrganizationID, scope.UserID, session)
	var row struct {
		OrganizationID, UserID                       uint
		TeamID                                       *uint
		APIKeyID                                     *string
		Events, Prompts, APIRequests, PromptsPending int64
		ClientName, TerminalType                     string
	}
	result := db.Raw(`SELECT s.organization_id,s.user_id,s.team_id,s.api_key_id,s.events,s.prompts,s.api_requests,
	 s.client_name,s.terminal_type,z.prompts_pending FROM client_sessions s
	 JOIN client_session_summaries z ON z.session_row_id=s.id WHERE s.id=?`, id).Scan(&row)
	p5CaptureOK(t, result.Error, "read session and pending counters")
	if result.RowsAffected != 1 || row.OrganizationID != *scope.OrganizationID || row.UserID != scope.UserID {
		t.Fatal("session identity or scope mismatch")
	}
	if row.Events != events || row.Prompts != prompts || row.APIRequests != api || row.PromptsPending != pending {
		t.Fatalf("session counters events=%d prompts=%d api=%d pending=%d; want=%d/%d/%d/%d", row.Events, row.Prompts, row.APIRequests, row.PromptsPending, events, prompts, api, pending)
	}
	if row.ClientName != "claude-code" || row.TerminalType != "synthetic-terminal" {
		t.Fatal("session metadata changed unexpectedly")
	}
	if (scope.TeamID == nil) != (row.TeamID == nil) || (scope.APIKeyID == nil) != (row.APIKeyID == nil) {
		t.Fatal("session credential metadata nullability mismatch")
	}
	if scope.TeamID != nil && *scope.TeamID != *row.TeamID {
		t.Fatal("session team metadata mismatch")
	}
	if scope.APIKeyID != nil && *scope.APIKeyID != *row.APIKeyID {
		t.Fatal("session key metadata mismatch")
	}
}

// Snapshot complete rows, not just totals: a rollback must also restore time,
// metadata and summaries. Never print the serialized rows in diagnostics.
func p5CaptureSnapshot(t testing.TB, db *gorm.DB) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, table := range []string{"client_telemetry_events", "client_sessions", "client_prompt_captures", "client_session_summaries"} {
		key := "id"
		if table == "client_session_summaries" {
			key = "session_row_id"
		}
		var serialized string
		p5CaptureOK(t, db.Raw("SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r."+key+"),'[]'::jsonb)::text FROM "+table+" r").Scan(&serialized).Error, "snapshot "+table)
		state[table] = serialized
	}
	return state
}

func p5CaptureAssertSnapshot(t testing.TB, db *gorm.DB, before map[string]string) {
	t.Helper()
	for table, after := range p5CaptureSnapshot(t, db) {
		if before[table] != after {
			t.Fatalf("table=%s changed across replay or rolled-back operation", table)
		}
	}
}

func TestP5CaptureAcceptedReplayPostgres(t *testing.T) {
	db := p5CaptureTestDB(t)
	scope := p5CaptureDefaultScope()
	service := p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true})
	p5CaptureSeedSession(t, db, scope, "capture-a", 3)
	p5CaptureSeedSession(t, db, scope, "capture-b", 7)
	batch := []clienttelemetry.Event{
		p5CaptureEvent(1, "capture-a", true), p5CaptureEvent(2, "capture-a", false),
		p5CaptureEvent(3, "capture-b", true), p5CaptureEvent(4, "", true),
	}
	batch[0].Scope = p5CaptureScope(p5CaptureOrgTwo, p5CaptureUserTwo, "", 0) // untrusted input is overwritten
	// Identical duplicates only. Different-payload, same-ID trace enrichment is
	// a separate pre-existing byID-selection risk, not part of this baseline.
	batch = append(batch, batch[0])
	p5CaptureIngest(t, service, scope, batch)
	p5CaptureAssertTotals(t, db, 4, 2, 2)
	p5CaptureAssertSession(t, db, scope, "capture-a", 2, 1, 1, 4)
	p5CaptureAssertSession(t, db, scope, "capture-b", 1, 1, 0, 8)
	if p5CaptureCount(t, db, "SELECT COUNT(*) FROM client_telemetry_events WHERE organization_id<>? OR user_id<>?", *scope.OrganizationID, scope.UserID) != 0 {
		t.Fatal("caller-declared event scope survived authenticated ingestion")
	}
	before := p5CaptureSnapshot(t, db)
	probe := newP5CaptureWriteProbe(t, db)
	probe.start("")
	p5CaptureIngest(t, service, scope, batch)
	stats := probe.stop()
	if stats.Events != 1 || stats.Sessions != 0 || stats.Captures != 0 || stats.Pending != 0 {
		t.Fatalf("full replay performed projection/capture writes: %+v", stats)
	}
	p5CaptureAssertSnapshot(t, db, before)
	mixed := []clienttelemetry.Event{batch[0], batch[1], p5CaptureEvent(5, "capture-a", true), p5CaptureEvent(6, "capture-b", true)}
	p5CaptureIngest(t, service, scope, mixed)
	p5CaptureAssertTotals(t, db, 6, 2, 4)
	p5CaptureAssertSession(t, db, scope, "capture-a", 3, 2, 1, 5)
	p5CaptureAssertSession(t, db, scope, "capture-b", 2, 2, 0, 9)
	if batch[0].Scope.UserID != p5CaptureUserTwo || batch[0].PromptText == "" {
		t.Fatal("ingest mutated the caller's synthetic export")
	}
}

func TestP5CaptureScopesPostgres(t *testing.T) {
	db := p5CaptureTestDB(t)
	scopes := []clienttelemetry.Scope{
		p5CaptureDefaultScope(),
		p5CaptureScope(p5CaptureOrgOne, p5CaptureUserTwo, "", 0),
		p5CaptureScope(p5CaptureOrgTwo, p5CaptureUserOne, "11000000-0000-4000-8000-000000000002", 930052),
	}
	service := p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true, p5CaptureOrgTwo: true})
	event := p5CaptureEvent(1, "same-client-session", true)
	for i, scope := range scopes {
		p5CaptureSeedSession(t, db, scope, event.SessionID, int64(2+2*i))
		p5CaptureIngest(t, service, scope, []clienttelemetry.Event{event})
	}
	rotated := p5CaptureScope(p5CaptureOrgOne, p5CaptureUserOne, "11000000-0000-4000-8000-000000000002", 930052)
	p5CaptureIngest(t, service, rotated, []clienttelemetry.Event{event})
	p5CaptureAssertTotals(t, db, 4, 3, 4)
	for i, scope := range scopes {
		n := int64(1)
		if i == 0 {
			n = 2
		}
		p5CaptureAssertSession(t, db, scope, event.SessionID, n, n, 0, int64(2+2*i)+n)
	}
	for _, scope := range append(scopes, rotated) {
		id := p5CaptureOwnedID(t, scope, event)
		if p5CaptureCount(t, db, `SELECT COUNT(*) FROM client_prompt_captures c
	 JOIN client_telemetry_events e ON e.id=c.event_id WHERE c.event_id=?
	 AND c.organization_id=? AND c.user_id=? AND e.organization_id=c.organization_id AND e.user_id=c.user_id`, id, *scope.OrganizationID, scope.UserID) != 1 {
			t.Fatal("authenticated event/capture scope identity collided or escaped")
		}
	}
}

func TestP5CaptureExistingConflictPostgres(t *testing.T) {
	db := p5CaptureTestDB(t)
	scope := p5CaptureDefaultScope()
	p5CaptureSeedSession(t, db, scope, "capture-conflict", 9)
	event := p5CaptureEvent(1, "capture-conflict", true)
	p5CaptureSeedPrompt(t, db, scope, event, "Synthetic pre-existing capture")
	before := p5CaptureSnapshot(t, db)
	p5CaptureIngest(t, p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true}), scope, []clienttelemetry.Event{event})
	p5CaptureAssertTotals(t, db, 1, 1, 1)
	p5CaptureAssertSession(t, db, scope, event.SessionID, 1, 1, 0, 9)
	if p5CaptureSnapshot(t, db)["client_prompt_captures"] != before["client_prompt_captures"] {
		t.Fatal("capture conflict overwrote or recreated an existing capture")
	}
}

func TestP5CaptureOptInAndConsumedReplayPostgres(t *testing.T) {
	db := p5CaptureTestDB(t)
	scope := p5CaptureDefaultScope()
	policy := p5CapturePolicy{p5CaptureOrgOne: false}
	service := p5CaptureService(db, policy)
	rowID := p5CaptureSeedSession(t, db, scope, "capture-opt-in", 0)
	off, on := p5CaptureEvent(1, "capture-opt-in", true), p5CaptureEvent(2, "capture-opt-in", true)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{off})
	policy[p5CaptureOrgOne] = true
	before := p5CaptureSnapshot(t, db)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{off})
	p5CaptureAssertSnapshot(t, db, before) // opt-in is never retroactive
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{on})
	p5CaptureAssertTotals(t, db, 2, 1, 1)
	p5CaptureAssertSession(t, db, scope, on.SessionID, 2, 2, 0, 1)
	// Simulate consumed capture state without invoking a model or summary code.
	p5CaptureOK(t, db.Exec("DELETE FROM client_prompt_captures WHERE event_id=?", p5CaptureOwnedID(t, scope, on)).Error, "consume synthetic capture")
	p5CaptureOK(t, db.Exec("UPDATE client_session_summaries SET prompts_pending=0,prompts_covered=3 WHERE session_row_id=?", rowID).Error, "seed post-consumption summary state")
	before = p5CaptureSnapshot(t, db)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{on})
	p5CaptureAssertSnapshot(t, db, before)
	policy[p5CaptureOrgOne] = false
	offAgain := p5CaptureEvent(3, "capture-opt-in", true)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{offAgain})
	policy[p5CaptureOrgOne] = true
	newOn := p5CaptureEvent(4, "capture-opt-in", true)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{off, on, offAgain, newOn})
	p5CaptureAssertTotals(t, db, 4, 1, 1)
	p5CaptureAssertSession(t, db, scope, on.SessionID, 4, 4, 0, 1)
	for _, event := range []clienttelemetry.Event{off, on, offAgain} {
		if p5CaptureCount(t, db, "SELECT COUNT(*) FROM client_prompt_captures WHERE event_id=?", p5CaptureOwnedID(t, scope, event)) != 0 {
			t.Fatal("replay retroactively captured or resurrected consumed prompt text")
		}
	}
}

func TestP5CaptureAtomicFailurePostgres(t *testing.T) {
	db := p5CaptureTestDB(t)
	scope := p5CaptureDefaultScope()
	service := p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true})
	p5CaptureSeedSession(t, db, scope, "capture-rollback-a", 5)
	p5CaptureSeedSession(t, db, scope, "capture-rollback-b", 11)
	p5CaptureIngest(t, service, scope, []clienttelemetry.Event{p5CaptureEvent(1, "capture-rollback-a", true)})
	probe := newP5CaptureWriteProbe(t, db)
	for i, stage := range []string{"sessions", "captures", "pending"} {
		t.Run(stage, func(t *testing.T) {
			batch := []clienttelemetry.Event{p5CaptureEvent(100+2*i, "capture-rollback-a", true), p5CaptureEvent(101+2*i, "capture-rollback-b", true)}
			before := p5CaptureSnapshot(t, db)
			probe.start(stage)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := service.Ingest(ctx, scope, batch)
			cancel()
			stats := probe.stop()
			if err == nil || !stats.Injected || stats.Events != 1 {
				t.Fatalf("stage=%s did not inject after accepted-event persistence: %+v", stage, stats)
			}
			if stage != "sessions" && stats.Sessions == 0 {
				t.Fatal("failure occurred before projection writes completed")
			}
			if stage == "pending" && stats.Captures == 0 {
				t.Fatal("failure occurred before capture writes completed")
			}
			p5CaptureAssertSnapshot(t, db, before)
			p5CaptureIngest(t, service, scope, batch) // rollback leaves the export retryable
		})
	}
	p5CaptureAssertTotals(t, db, 7, 2, 7)
	p5CaptureAssertSession(t, db, scope, "capture-rollback-a", 4, 4, 0, 9)
	p5CaptureAssertSession(t, db, scope, "capture-rollback-b", 3, 3, 0, 14)
}

func p5CaptureBenchBatch(iteration int) []clienttelemetry.Event {
	const eventsPerBatch = 64
	batch := make([]clienttelemetry.Event, eventsPerBatch)
	for i := range batch {
		e := p5CaptureEvent(iteration*eventsPerBatch+i, fmt.Sprintf("bench-session-%d", i%4), i%2 == 0)
		e.ID = fmt.Sprintf("p5-capture-bench-%06d-%03d", iteration, i)
		batch[i] = e
	}
	return batch
}

// BenchmarkP5CapturePathPostgres is intentionally opt-in and paired-capable:
// run the same selector before and after an authorized runtime change. The
// callback reports statement classes rather than claiming a latency result.
func BenchmarkP5CapturePathPostgres(b *testing.B) {
	db := p5CaptureTestDB(b)
	scope := p5CaptureDefaultScope()
	for i := 0; i < 4; i++ {
		p5CaptureSeedSession(b, db, scope, fmt.Sprintf("bench-session-%d", i), 0)
	}
	service := p5CaptureService(db, p5CapturePolicy{p5CaptureOrgOne: true})
	probe := newP5CaptureWriteProbe(b, db)
	var totals p5CaptureWriteStats
	b.ReportMetric(64, "input-events/op")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		probe.start("")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := service.Ingest(ctx, scope, p5CaptureBenchBatch(i))
		cancel()
		if err != nil {
			b.Fatalf("benchmark ingest failed: error_type=%T", err)
		}
		stats := probe.stop()
		totals.Events += stats.Events
		totals.Sessions += stats.Sessions
		totals.Captures += stats.Captures
		totals.Pending += stats.Pending
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totals.Events)/float64(b.N), "event-inserts/op")
		b.ReportMetric(float64(totals.Sessions)/float64(b.N), "session-upserts/op")
		b.ReportMetric(float64(totals.Captures)/float64(b.N), "capture-inserts/op")
		b.ReportMetric(float64(totals.Pending)/float64(b.N), "pending-updates/op")
	}
}

func TestP5CaptureFixtureGuard(t *testing.T) {
	// Pure fixture geometry guard; no database or subprocess calls.
	if p5CaptureMaxEvents > clienttelemetry.MaxRecords || p5CaptureMaxEvents > 200 {
		t.Fatal("capture fixture exceeds its approved event bound")
	}
	if strings.Contains(p5CaptureDatabase, "restore") {
		t.Fatal("capture fixture must never target the protected restored database")
	}
}
