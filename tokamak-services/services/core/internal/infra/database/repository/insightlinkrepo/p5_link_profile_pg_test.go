package insightlinkrepo

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/insightlink"
)

// Baseline: what one RunOnce tick costs the database at fixed
// synthetic sizes, by statement class and table. Measurement only — cadence,
// lookback, batch size and SQL are deliberately untouched.

// p5LinkTables are the relations the reconciler reads or writes.
var p5LinkTables = []string{"token_usage", "session_usage_links", "client_sessions", "client_telemetry_events", "organizations", "insights_link_cursor"}

var (
	p5LinkWriteRE = regexp.MustCompile(`\b(?:insert\s+into|delete\s+from|update)\s+([a-z_][a-z0-9_]*)`)
	p5LinkSpaceRE = regexp.MustCompile(`\s+`)
	p5LinkTableRE = func() map[string]*regexp.Regexp {
		out := map[string]*regexp.Regexp{}
		for _, table := range p5LinkTables {
			out[table] = regexp.MustCompile(`\b` + table + `\b`)
		}
		return out
	}()
)

// p5LinkClassify reports the tables a statement writes (INSERT/UPDATE/DELETE
// targets, including inside a CTE) and the known tables it mentions. A
// statement with no write target is a read.
func p5LinkClassify(sql string) (writes, mentions []string) {
	s := p5LinkSpaceRE.ReplaceAllString(strings.ToLower(sql), " ")
	known := map[string]bool{}
	for _, table := range p5LinkTables {
		known[table] = true
	}
	seen := map[string]bool{}
	for _, m := range p5LinkWriteRE.FindAllStringSubmatch(s, -1) {
		if known[m[1]] && !seen[m[1]] {
			seen[m[1]] = true
			writes = append(writes, m[1])
		}
	}
	for _, table := range p5LinkTables {
		if p5LinkTableRE[table].MatchString(s) {
			mentions = append(mentions, table)
		}
	}
	return writes, mentions
}

type p5LinkProbeStats struct {
	reads, writes int
	readStmts     map[string]int // read statements mentioning the table
	writeStmts    map[string]int // write statements targeting the table
	rowsWritten   int64          // RowsAffected of Exec writes (CTE writes via Scan report 0)
	rowsByTable   map[string]int64
}

func (s p5LinkProbeStats) total() int { return s.reads + s.writes }

func (s p5LinkProbeStats) String() string {
	var parts []string
	for _, table := range p5LinkTables {
		if s.readStmts[table]+s.writeStmts[table] > 0 {
			parts = append(parts, fmt.Sprintf("%s r=%d w=%d rows_w=%d", table, s.readStmts[table], s.writeStmts[table], s.rowsByTable[table]))
		}
	}
	return fmt.Sprintf("stmts=%d reads=%d writes=%d rows_written=%d [%s]", s.total(), s.reads, s.writes, s.rowsWritten, strings.Join(parts, "; "))
}

type p5LinkProbe struct {
	active bool
	stats  p5LinkProbeStats
}

// Same mechanism as clienttelemetryrepo's p5CaptureWriteProbe: Raw(...).Scan
// runs through the Row callback and Exec through the Raw callback; hooking
// both after execution counts statements that reached PostgreSQL. BEGIN and
// COMMIT of Apply/Sweep transactions do not pass through these callbacks.
func newP5LinkProbe(t testing.TB, db *gorm.DB) *p5LinkProbe {
	t.Helper()
	probe := &p5LinkProbe{}
	p5LinkOK(t, db.Callback().Row().After("gorm:row").Register("p5_link_probe_row", probe.observe), "register row probe")
	p5LinkOK(t, db.Callback().Raw().After("gorm:raw").Register("p5_link_probe_raw", probe.observe), "register raw probe")
	t.Cleanup(func() {
		_ = db.Callback().Row().Remove("p5_link_probe_row")
		_ = db.Callback().Raw().Remove("p5_link_probe_raw")
	})
	return probe
}

func (p *p5LinkProbe) start() {
	p.stats = p5LinkProbeStats{readStmts: map[string]int{}, writeStmts: map[string]int{}, rowsByTable: map[string]int64{}}
	p.active = true
}

func (p *p5LinkProbe) stop() p5LinkProbeStats {
	p.active = false
	return p.stats
}

func (p *p5LinkProbe) observe(tx *gorm.DB) {
	if !p.active || tx.Error != nil {
		return
	}
	writes, mentions := p5LinkClassify(tx.Statement.SQL.String())
	if len(writes) == 0 {
		p.stats.reads++
		for _, table := range mentions {
			p.stats.readStmts[table]++
		}
		return
	}
	p.stats.writes++
	// Raw(...).Scan writes (data-modifying CTEs) report RowsAffected -1:
	// unknown, not a negative count. Only Exec writes are counted.
	affected := max(tx.RowsAffected, 0)
	p.stats.rowsWritten += affected
	for _, table := range writes {
		p.stats.writeStmts[table]++
		p.stats.rowsByTable[table] += affected
	}
}

// p5LinkCountingRepo counts repository calls and the rows each returns, so
// "rows returned" is exact without parsing result sets in the probe.
type p5LinkCountingRepo struct {
	inner insightlink.Repository
	calls map[string]int
	rows  map[string]int // rows returned (lookups) or rows submitted (Apply)
}

func newP5LinkCountingRepo(inner insightlink.Repository) *p5LinkCountingRepo {
	return &p5LinkCountingRepo{inner: inner, calls: map[string]int{}, rows: map[string]int{}}
}

func (c *p5LinkCountingRepo) reset() { c.calls, c.rows = map[string]int{}, map[string]int{} }

func (c *p5LinkCountingRepo) note(name string, n int) { c.calls[name]++; c.rows[name] += n }

func (c *p5LinkCountingRepo) Exclusive(ctx context.Context, fn func(insightlink.Repository) error) (bool, error) {
	ran, err := c.inner.Exclusive(ctx, func(pinned insightlink.Repository) error {
		return fn(&p5LinkCountingRepo{inner: pinned, calls: c.calls, rows: c.rows})
	})
	c.note("exclusive", 0)
	return ran, err
}
func (c *p5LinkCountingRepo) ScanState(ctx context.Context) (insightlink.ScanCursor, insightlink.ScanFrontier, error) {
	cur, front, err := c.inner.ScanState(ctx)
	c.note("scan_state", 1)
	return cur, front, err
}
func (c *p5LinkCountingRepo) SaveScanCursor(ctx context.Context, cur insightlink.ScanCursor) error {
	c.note("save_cursor", 1)
	return c.inner.SaveScanCursor(ctx, cur)
}
func (c *p5LinkCountingRepo) Unlinked(ctx context.Context, since time.Time, afterID int64, limit int) ([]insightlink.Request, error) {
	out, err := c.inner.Unlinked(ctx, since, afterID, limit)
	c.note("unlinked", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) Stale(ctx context.Context, since, before time.Time, limit int) ([]insightlink.Request, error) {
	out, err := c.inner.Stale(ctx, since, before, limit)
	c.note("stale", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) RequestMatches(ctx context.Context, reqs []insightlink.Request) (map[int64]string, error) {
	out, err := c.inner.RequestMatches(ctx, reqs)
	c.note("request_matches", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) SessionSources(ctx context.Context, ids []string) (map[string]string, error) {
	out, err := c.inner.SessionSources(ctx, ids)
	c.note("session_sources", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) LaunchMatches(ctx context.Context, reqs []insightlink.Request) (map[int64]string, error) {
	out, err := c.inner.LaunchMatches(ctx, reqs)
	c.note("launch_matches", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) WindowMatches(ctx context.Context, reqs []insightlink.Request, slack time.Duration) (map[int64]string, error) {
	out, err := c.inner.WindowMatches(ctx, reqs, slack)
	c.note("window_matches", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) APISessions(ctx context.Context, owners []insightlink.Owner, since time.Time) ([]insightlink.APISession, error) {
	out, err := c.inner.APISessions(ctx, owners, since)
	c.note("api_sessions", len(out))
	return out, err
}
func (c *p5LinkCountingRepo) Apply(ctx context.Context, res insightlink.Resolution) error {
	c.note("apply", len(res.Links))
	c.rows["apply_sessions"] += len(res.Sessions)
	c.rows["apply_touched"] += len(res.Touched)
	return c.inner.Apply(ctx, res)
}
func (c *p5LinkCountingRepo) Sweep(ctx context.Context, before time.Time) (int64, error) {
	n, err := c.inner.Sweep(ctx, before)
	c.note("sweep", int(n))
	return n, err
}

// p5LinkTupleStats is a best-effort pg_stat_user_tables snapshot (rows read
// by sequential and index scans, per table group). It needs PostgreSQL 15+
// (pg_stat_force_next_flush) and a single pooled connection so the backend
// that ran the tick is the one whose pending counters are flushed.
type p5LinkTupleStats map[string][2]int64 // table → {seq_tup_read+idx_tup_fetch, seq_scan}

func p5LinkTuples(db *gorm.DB) (p5LinkTupleStats, bool) {
	if err := db.Exec(`SELECT pg_stat_force_next_flush()`).Error; err != nil {
		return nil, false
	}
	var rows []struct {
		Grp           string
		Tuples, Scans int64
	}
	err := db.Raw(`SELECT CASE WHEN relname = 'token_usage' OR relname = 'token_usage_default' OR relname ~ '^token_usage_y[0-9]{4}m[0-9]{2}$' THEN 'token_usage' ELSE relname END AS grp,
	 SUM(COALESCE(seq_tup_read,0) + COALESCE(idx_tup_fetch,0))::bigint AS tuples, SUM(COALESCE(seq_scan,0))::bigint AS scans
	 FROM pg_stat_user_tables WHERE schemaname = current_schema()
	   AND (relname IN ('token_usage','token_usage_default','session_usage_links','client_sessions','client_telemetry_events','organizations') OR relname ~ '^token_usage_y[0-9]{4}m[0-9]{2}$')
	 GROUP BY 1`).Scan(&rows).Error
	if err != nil {
		return nil, false
	}
	out := p5LinkTupleStats{}
	for _, r := range rows {
		out[r.Grp] = [2]int64{r.Tuples, r.Scans}
	}
	return out, true
}

type p5LinkProfileShape struct {
	requests, owners int
}

// p5LinkSeedProfile seeds `requests` metered rows over `owners` owners in two
// Insights-enabled organizations, spread over six hours with one 45-minute
// silence, and per owner one telemetry session over the first 90 minutes.
// Per ten requests: 1 request-ref (with its telemetry event), 2 session ids,
// 1 launch id with telemetry, 1 launch id without, 3 plain keyed, 1 unknown
// client, 1 without key.
func p5LinkSeedProfile(t testing.TB, db *gorm.DB, shape p5LinkProfileShape) {
	t.Helper()
	base := time.Now().UTC().Add(-7 * time.Hour).Truncate(time.Second)
	p5LinkOK(t, db.Exec(`INSERT INTO users(id,issuer,subject,email,name)
	 SELECT 920100 + g, 'synthetic', 'p5-link-profile-' || g, 'p5-link-profile-' || g || '@example.invalid', 'Synthetic Profile'
	 FROM generate_series(0, ?::int - 1) g`, shape.owners).Error, "seed profile principals")
	p5LinkOK(t, db.Exec(`INSERT INTO client_sessions (id, organization_id, user_id, api_key_id, client_name, session_id, started_at, last_seen_at, launch_id, source)
	 SELECT encode(sha256(convert_to((910061 + g % 2)::text || '|' || (920100 + g)::text || '|' || ('p5-otel-' || g), 'UTF8')), 'hex'),
	        910061 + g % 2, 920100 + g, '11000000-0000-4000-8000-' || lpad(g::text, 12, '0'), 'claude-code', 'p5-otel-' || g,
	        ?::timestamptz, ?::timestamptz + interval '90 minutes', 'p5l-' || g, 'otel'
	 FROM generate_series(0, ?::int - 1) g`, base, base, shape.owners).Error, "seed profile telemetry sessions")
	step := (6 * time.Hour).Seconds() / float64(shape.requests)
	p5LinkOK(t, db.Exec(`INSERT INTO token_usage (user_id, organization_id, api_key_id, client_name, user_agent, client_session_id, launch_id,
	  upstream_request_id, model, provider, source, prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd, created_at)
	 SELECT (920100 + o)::text, 910061 + o % 2,
	        CASE WHEN m = 9 THEN NULL ELSE ('11000000-0000-4000-8000-' || lpad(o::text, 12, '0'))::uuid END,
	        CASE WHEN m = 8 THEN NULL ELSE 'claude-code' END,
	        CASE WHEN m = 8 THEN 'python-requests/2.31' ELSE NULL END,
	        CASE WHEN m IN (1, 2) THEN 'p5s-' || o || '-' || (i / 100) ELSE NULL END,
	        CASE WHEN m = 3 THEN 'p5l-' || o WHEN m = 4 THEN 'p5x-' || o ELSE NULL END,
	        CASE WHEN m = 0 THEN 'p5r-' || i ELSE NULL END,
	        'synthetic-model', 'synthetic', 'proxy', 100, 20, 120, 0.001,
	        ?::timestamptz + make_interval(secs => i * ?::double precision) + CASE WHEN i >= ?::int / 2 THEN interval '45 minutes' ELSE interval '0' END
	 FROM (SELECT i, i % ?::int AS o, i % 10 AS m FROM generate_series(0, ?::int - 1) i) s`,
		base, step, shape.requests, shape.owners, shape.requests).Error, "seed profile usage")
	p5LinkOK(t, db.Exec(`INSERT INTO client_telemetry_events (id, organization_id, user_id, signal, client_name, name, operation, model, occurred_at, session_id, request_ref, kind)
	 SELECT encode(sha256(convert_to('p5-link-profile-event-' || tu.id, 'UTF8')), 'hex'), tu.organization_id, tu.user_id::bigint, 'logs', 'claude-code',
	        'claude_code.api_request', 'chat', 'synthetic-model', tu.created_at, 'p5-otel-' || (tu.user_id::bigint - 920100), tu.upstream_request_id, 'api_request'
	 FROM token_usage tu WHERE tu.upstream_request_id LIKE 'p5r-%'`).Error, "seed profile telemetry events")
	for _, table := range []string{"token_usage", "client_sessions", "client_telemetry_events", "session_usage_links", "organizations"} {
		p5LinkOK(t, db.Exec("ANALYZE "+table).Error, "analyze profile table")
	}
}

// p5LinkResetProfile returns the fixture to "nothing linked yet".
func p5LinkResetProfile(t testing.TB, db *gorm.DB) {
	t.Helper()
	p5LinkOK(t, db.Exec(`DELETE FROM session_usage_links`).Error, "reset links")
	p5LinkOK(t, db.Exec(`DELETE FROM insights_link_cursor`).Error, "reset scan cursor")
	p5LinkOK(t, db.Exec(`DELETE FROM client_sessions WHERE source = 'api'`).Error, "reset request-derived sessions")
	p5LinkOK(t, db.Exec(`UPDATE client_sessions SET source = 'otel', link_quality = 'none', linked_at = NULL, metered_requests = 0, metered_input_tokens = 0,
	 metered_output_tokens = 0, metered_cache_read_tokens = 0, metered_cache_creation_tokens = 0, metered_total_tokens = 0, metered_cost_usd = 0`).Error, "reset rollups")
}

// BenchmarkP5LinkRunOnceProfile records one tick per phase:
//
//	cold       — nothing linked: the backfill passes, re-evaluation and sweep;
//	steady     — immediately after a cold tick: nothing new, nothing stale,
//	             and the scan floor not yet promoted (still 0);
//	quiet      — nothing new with the scan floor at the ceiling (the commit
//	             slack elapsed and a later tick promoted it): the steady state
//	             of a deployment between full rescans;
//	rescan     — quiet, but the periodic full rescan is due;
//	reevaluate — every decision aged past the interval: the weak-link pass.
//
// Run with -benchtime=1x; with larger counts each op re-prepares its phase
// outside the timer.
func BenchmarkP5LinkRunOnceProfile(b *testing.B) {
	for _, shape := range []p5LinkProfileShape{{1000, 2}, {1000, 200}, {10000, 2}, {10000, 200}} {
		b.Run(fmt.Sprintf("requests=%d/owners=%d", shape.requests, shape.owners), func(b *testing.B) {
			db := p5LinkTestDB(b)
			p5LinkSeedProfile(b, db, shape)
			sqlDB, err := db.DB()
			p5LinkOK(b, err, "get profile connection")
			sqlDB.SetMaxOpenConns(1) // one backend, so pg_stat counters can be flushed and attributed
			sqlDB.SetMaxIdleConns(1)
			counting := newP5LinkCountingRepo(NewRepository(db))
			svc := insightlink.NewService(counting, insightlink.Config{}, zerolog.Nop())
			probe := newP5LinkProbe(b, db)
			for _, phase := range []string{"cold", "steady", "quiet", "rescan", "reevaluate"} {
				b.Run("phase="+phase, func(b *testing.B) {
					var agg p5LinkProbeStats
					agg.readStmts, agg.writeStmts, agg.rowsByTable = map[string]int{}, map[string]int{}, map[string]int64{}
					calls, rows := map[string]int{}, map[string]int{}
					tuples := p5LinkTupleStats{}
					tuplesOK := true
					var linked, reevaluated int
					if b.N > 10 {
						b.Fatal("each op re-seeds its phase outside the timer; run with -benchtime=1x (or a small Nx)")
					}
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						b.StopTimer()
						p5LinkResetProfile(b, db)
						if phase != "cold" {
							if st := p5LinkRun(b, svc); st.Linked != shape.requests {
								b.Fatalf("preparation linked %d of %d", st.Linked, shape.requests)
							}
						}
						if phase == "quiet" || phase == "rescan" {
							// The slack elapses; the next tick promotes the floor.
							p5LinkOK(b, db.Exec(`UPDATE insights_link_cursor SET pending_at = pending_at - interval '1 hour'`).Error, "age pending floor")
							if st := p5LinkRun(b, svc); st.Linked != 0 || st.FullScan {
								b.Fatalf("promotion tick: %+v", st)
							}
						}
						if phase == "rescan" {
							p5LinkOK(b, db.Exec(`UPDATE insights_link_cursor SET full_scan_at = full_scan_at - interval '1 hour'`).Error, "age full scan")
						}
						if phase == "reevaluate" {
							p5LinkOK(b, db.Exec(`UPDATE session_usage_links SET linked_at = linked_at - interval '10 minutes'`).Error, "age link decisions")
						}
						before, ok := p5LinkTuples(db)
						tuplesOK = tuplesOK && ok
						counting.reset()
						probe.start()
						b.StartTimer()
						stats, err := svc.RunOnce(context.Background())
						b.StopTimer()
						got := probe.stop()
						p5LinkOK(b, err, "profile tick")
						after, ok := p5LinkTuples(db)
						tuplesOK = tuplesOK && ok
						if phase == "cold" && stats.Linked != shape.requests {
							b.Fatalf("cold tick linked %d of %d", stats.Linked, shape.requests)
						}
						if want := phase == "cold" || phase == "rescan"; stats.FullScan != want {
							b.Fatalf("phase %s: full scan %v", phase, stats.FullScan)
						}
						linked += stats.Linked
						reevaluated += stats.Reevaluated
						agg.reads += got.reads
						agg.writes += got.writes
						agg.rowsWritten += got.rowsWritten
						for k, v := range got.readStmts {
							agg.readStmts[k] += v
						}
						for k, v := range got.writeStmts {
							agg.writeStmts[k] += v
						}
						for k, v := range got.rowsByTable {
							agg.rowsByTable[k] += v
						}
						for k, v := range counting.calls {
							calls[k] += v
						}
						for k, v := range counting.rows {
							rows[k] += v
						}
						if ok {
							for k, v := range after {
								d := tuples[k]
								d[0] += v[0] - before[k][0]
								d[1] += v[1] - before[k][1]
								tuples[k] = d
							}
						}
						b.StartTimer()
					}
					b.StopTimer()
					n := float64(b.N)
					b.ReportMetric(float64(agg.total())/n, "stmts/op")
					b.ReportMetric(float64(agg.reads)/n, "read_stmts/op")
					b.ReportMetric(float64(agg.writes)/n, "write_stmts/op")
					b.ReportMetric(float64(agg.rowsWritten)/n, "rows_written/op")
					b.ReportMetric(float64(linked)/n, "linked/op")
					b.ReportMetric(float64(reevaluated)/n, "reevaluated/op")
					for _, table := range p5LinkTables {
						b.ReportMetric(float64(agg.readStmts[table])/n, "r_"+table+"/op")
						b.ReportMetric(float64(agg.writeStmts[table])/n, "w_"+table+"/op")
						b.ReportMetric(float64(agg.rowsByTable[table])/n, "wrows_"+table+"/op")
					}
					keys := make([]string, 0, len(calls))
					for k := range calls {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						b.ReportMetric(float64(calls[k])/n, "calls_"+k+"/op")
						b.ReportMetric(float64(rows[k])/n, "rows_"+k+"/op")
					}
					b.ReportMetric(float64(rows["apply_sessions"])/n, "rows_apply_sessions/op")
					b.ReportMetric(float64(rows["apply_touched"])/n, "rows_apply_touched/op")
					if tuplesOK {
						for _, table := range p5LinkTables {
							b.ReportMetric(float64(tuples[table][0])/n, "tup_read_"+table+"/op")
							b.ReportMetric(float64(tuples[table][1])/n, "seq_scan_"+table+"/op")
						}
					} else {
						b.Log("pg_stat tuple counters unavailable (needs PostgreSQL 15+); statement and row metrics only")
					}
				})
			}
		})
	}
}
