package usagereportrepo

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagereport"
)

// Statement-count baseline for one usage-reports job tick. Baseline only: it
// records what one tick costs today and does not tune cadence or batch sizes.

// p5ReportStatementProbe counts statements that reached PostgreSQL. Repository
// Raw(...).Scan goes through GORM's Row callback and Exec through the Raw
// callback; both are registered after the database operation.
type p5ReportStatementProbe struct {
	mu     sync.Mutex
	active bool
	counts map[string]int
}

func newP5ReportStatementProbe(t testing.TB, db *gorm.DB) *p5ReportStatementProbe {
	t.Helper()
	p := &p5ReportStatementProbe{counts: map[string]int{}}
	p5ReportOK(t, db.Callback().Row().After("gorm:row").Register("p5_report_probe_row", p.observe), "register row probe")
	p5ReportOK(t, db.Callback().Raw().After("gorm:raw").Register("p5_report_probe_raw", p.observe), "register raw probe")
	t.Cleanup(func() {
		p5ReportOK(t, db.Callback().Row().Remove("p5_report_probe_row"), "remove row probe")
		p5ReportOK(t, db.Callback().Raw().Remove("p5_report_probe_raw"), "remove raw probe")
	})
	return p
}

func (p *p5ReportStatementProbe) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.counts = map[string]int{}
	p.active = true
}

func (p *p5ReportStatementProbe) stop() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active = false
	out := p.counts
	p.counts = map[string]int{}
	return out
}

func (p *p5ReportStatementProbe) observe(tx *gorm.DB) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return
	}
	p.counts[p5ReportStatementKind(tx.Statement.SQL.String())]++
}

// p5ReportStatementKind labels a statement by verb and first table, e.g.
// "update org_usage_reports" or "select token_usage".
func p5ReportStatementKind(sql string) string {
	fields := strings.Fields(strings.ToLower(sql))
	if len(fields) == 0 {
		return "empty"
	}
	verb := fields[0]
	if verb == "with" {
		verb = "select"
	}
	for i, w := range fields {
		if (w == "from" || w == "into" || w == "update") && i+1 < len(fields) {
			return verb + " " + strings.Trim(fields[i+1], "(),")
		}
	}
	return verb
}

func p5ReportTotal(counts map[string]int) int {
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

func p5ReportFormat(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%d; ", k, counts[k])
	}
	return b.String()
}

// p5ReportTick is one iteration of usagereport.Job's loop: on a periodic tick
// ScheduleOnce then NotifyOnce, then RunOnce until the queue is empty.
func p5ReportTick(ctx context.Context, t testing.TB, svc *usagereport.Service, periodic bool) int {
	t.Helper()
	if periodic {
		_, err := svc.ScheduleOnce(ctx)
		p5ReportOK(t, err, "schedule")
		_, err = svc.NotifyOnce(ctx)
		p5ReportOK(t, err, "notify")
	}
	built := 0
	for svc.RunOnce(ctx) {
		built++
	}
	return built
}

// Logs the statements of each tick shape. Two organizations are scheduled.
func TestP5ReportTickStatementBaseline(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	probe := newP5ReportStatementProbe(t, f.db)
	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, &p5ReportMail{}, p5ReportAt(now))

	probe.start()
	p5ReportTick(ctx, t, svc, false)
	idle := probe.stop()
	t.Logf("idle tick (nothing queued): total=%d %s", p5ReportTotal(idle), p5ReportFormat(idle))
	require.Equal(t, map[string]int{"update org_usage_reports": 1}, idle, "an idle non-periodic tick is one claim")

	probe.start()
	built := p5ReportTick(ctx, t, svc, true)
	first := probe.stop()
	require.Equal(t, 2, built)
	t.Logf("periodic tick scheduling and building 2 reports: total=%d %s", p5ReportTotal(first), p5ReportFormat(first))

	probe.start()
	p5ReportTick(ctx, t, svc, true)
	announce := probe.stop()
	t.Logf("periodic tick announcing 2 reports (3 recipients): total=%d %s", p5ReportTotal(announce), p5ReportFormat(announce))

	probe.start()
	p5ReportTick(ctx, t, svc, true)
	quiet := probe.stop()
	t.Logf("periodic tick with nothing due: total=%d %s", p5ReportTotal(quiet), p5ReportFormat(quiet))

	// One manual report over a month of synthetic usage.
	for day := 1; day <= 30; day++ {
		f.usage(t, p5ReportOrgOne, p5ReportOwnerOne, time.Date(2026, 9, day, 12, 0, 0, 0, time.UTC), "synthetic/model-a", "0.125000")
	}
	_, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, true, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "request")
	probe.start()
	p5ReportTick(ctx, t, svc, false)
	one := probe.stop()
	t.Logf("non-periodic tick building 1 report (30 usage rows): total=%d %s", p5ReportTotal(one), p5ReportFormat(one))
}

// BenchmarkP5ReportGenerateTick queues one month-to-date report per iteration
// (never deduplicated) and runs one non-periodic tick; statements/op is the
// per-report statement cost including the empty claim that ends the drain.
func BenchmarkP5ReportGenerateTick(b *testing.B) {
	f := p5ReportTestDB(b)
	ctx := context.Background()
	probe := newP5ReportStatementProbe(b, f.db)
	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))
	oct := usagereport.Month{Year: 2026, Month: time.October}
	for day := 1; day <= 30; day++ {
		f.usage(b, p5ReportOrgOne, p5ReportOwnerOne, time.Date(2026, 9, day, 12, 0, 0, 0, time.UTC), "synthetic/model-a", "0.125000")
	}
	f.usage(b, p5ReportOrgOne, p5ReportOwnerOne, time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC), "synthetic/model-a", "0.125000")
	statements := 0
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, err := svc.Request(ctx, p5ReportOrgOne, oct, false, nil, usagereport.TriggerManual)
		p5ReportOK(b, err, "request")
		probe.start()
		b.StartTimer()
		if p5ReportTick(ctx, b, svc, false) != 1 {
			b.Fatal("tick did not build exactly one report")
		}
		b.StopTimer()
		statements += p5ReportTotal(probe.stop())
		b.StartTimer()
	}
	b.ReportMetric(float64(statements)/float64(b.N), "statements/op")
}
