package usagereportrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/usagereport"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/transaction"
)

// P5 usage-report pipeline fixtures. Opt-in, serial and database-local: the
// DSN must name the disposable tokamak_perf531_tests database, the actual
// database is verified before AutoMigrate or any mutation, every test runs in
// a random schema dropped on cleanup, every id is synthetic, and no role is
// created. Run them only with TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1.

const (
	p5ReportDatabase = "tokamak_perf531_tests"

	p5ReportOrgOne      uint = 910131 // feature on, emails admins
	p5ReportOrgTwo      uint = 910132 // feature on, separate tenant
	p5ReportOrgOff      uint = 910133 // feature off
	p5ReportOrgArchived uint = 910134 // feature on, archived
	p5ReportOrgManual   uint = 910135 // feature on, monthly_auto off
	p5ReportOrgNew      uint = 910136 // feature on, created after September

	p5ReportOwnerOne  uint = 920131
	p5ReportAdminOne  uint = 920132
	p5ReportMemberOne uint = 920133
	p5ReportOwnerTwo  uint = 920134
	p5ReportGoneAdmin uint = 920135 // soft-deleted admin of org one
)

var p5ReportSep = usagereport.Month{Year: 2026, Month: time.September}

// p5ReportSettled is the first instant September 2026 counts as final.
var p5ReportSettled = p5ReportSep.End().Add(usagereport.SettleLag)

type p5ReportFixture struct {
	db   *gorm.DB
	repo *Repository
}

func p5ReportTestDB(t testing.TB) p5ReportFixture {
	t.Helper()
	if os.Getenv("TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES") != "1" {
		t.Skip("set TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1 for the disposable usage-report fixture")
	}
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || !p5ReportDisposable(strings.TrimPrefix(u.Path, "/")) {
		t.Fatal("usage-report fixtures require a PostgreSQL URL targeting tokamak_perf531_tests or a perf_* database")
	}
	raw := make([]byte, 6)
	_, err = rand.Read(raw)
	p5ReportOK(t, err, "generate isolated schema suffix")
	schema := "p5_report_" + hex.EncodeToString(raw)
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("lock_timeout", "5000")
	query.Set("statement_timeout", "30000")
	u.RawQuery = query.Encode()
	db, err := database.Connect(database.Config{
		DatabaseURL: u.String(), MaxIdle: 2, MaxOpen: 8, LogLevel: gormlogger.Silent,
	})
	p5ReportOK(t, err, "connect usage-report fixture")
	connection, err := db.DB()
	p5ReportOK(t, err, "get usage-report fixture connection")
	t.Cleanup(func() { _ = connection.Close() })
	var actual string
	p5ReportOK(t, db.Raw("SELECT current_database()").Scan(&actual).Error, "verify fixture database")
	if "/"+actual != u.Path {
		t.Fatal("usage-report fixture database identity mismatch; no mutations performed")
	}
	t.Cleanup(func() {
		p5ReportOK(t, db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)).Error, "drop isolated usage-report schema")
	})
	p5ReportOK(t, database.AutoMigrate(db, schema), "migrate isolated usage-report schema")

	p5ReportOK(t, db.Exec(`INSERT INTO organizations(id, public_id, name, slug, enabled_features, created_at, archived_at) VALUES
	 (910131, 'org_p5_report_one',      'Synthetic Report One',      'p5-report-one',      '{"usage_reports": true}'::jsonb,  '2025-01-01T00:00:00Z', NULL),
	 (910132, 'org_p5_report_two',      'Synthetic Report Two',      'p5-report-two',      '{"usage_reports": true}'::jsonb,  '2025-01-01T00:00:00Z', NULL),
	 (910133, 'org_p5_report_off',      'Synthetic Report Off',      'p5-report-off',      '{"usage_reports": false}'::jsonb, '2025-01-01T00:00:00Z', NULL),
	 (910134, 'org_p5_report_archived', 'Synthetic Report Archived', 'p5-report-archived', '{"usage_reports": true}'::jsonb,  '2025-01-01T00:00:00Z', '2026-06-01T00:00:00Z'),
	 (910135, 'org_p5_report_manual',   'Synthetic Report Manual',   'p5-report-manual',   '{"usage_reports": true}'::jsonb,  '2025-01-01T00:00:00Z', NULL),
	 (910136, 'org_p5_report_new',      'Synthetic Report New',      'p5-report-new',      '{"usage_reports": true}'::jsonb,  '2026-10-01T00:00:00Z', NULL)`).Error,
		"seed synthetic organizations")
	p5ReportOK(t, db.Exec(`INSERT INTO users(id, issuer, subject, email, name) VALUES
	 (920131, 'synthetic', 'p5-report-owner-one',  'p5-report-owner-one@example.invalid',  'Synthetic Owner One'),
	 (920132, 'synthetic', 'p5-report-admin-one',  'P5-Report-Admin-One@Example.invalid',  'Synthetic Admin One'),
	 (920133, 'synthetic', 'p5-report-member-one', 'p5-report-member-one@example.invalid', 'Synthetic Member One'),
	 (920134, 'synthetic', 'p5-report-owner-two',  'p5-report-owner-two@example.invalid',  'Synthetic Owner Two'),
	 (920135, 'synthetic', 'p5-report-gone-admin', 'p5-report-gone-admin@example.invalid', 'Synthetic Gone Admin')`).Error,
		"seed synthetic principals")
	p5ReportOK(t, db.Exec(`UPDATE users SET deleted_at = '2026-08-01T00:00:00Z' WHERE id = 920135`).Error, "soft-delete synthetic admin")
	// The owner of org two is also a plain member of org one: membership in
	// another tenant must never make them a recipient of org one's report.
	p5ReportOK(t, db.Exec(`INSERT INTO organization_members(public_id, organization_id, user_id, role) VALUES
	 ('mem_p5_report_1', 910131, 920131, 'owner'),
	 ('mem_p5_report_2', 910131, 920132, 'admin'),
	 ('mem_p5_report_3', 910131, 920133, 'member'),
	 ('mem_p5_report_4', 910131, 920134, 'member'),
	 ('mem_p5_report_5', 910131, 920135, 'admin'),
	 ('mem_p5_report_6', 910132, 920134, 'owner')`).Error, "seed synthetic memberships")
	p5ReportOK(t, db.Exec(`INSERT INTO org_usage_report_settings(organization_id, monthly_auto, email_admins) VALUES
	 (910131, true, true), (910132, true, true), (910135, false, true)`).Error, "seed report settings")
	return p5ReportFixture{db: db, repo: NewRepository(transaction.NewDatabase(db))}
}

// p5ReportDisposable admits only the databases kept for these fixtures: the shared
// tokamak_perf531_tests database, or a dedicated disposable perf_* one.
func p5ReportDisposable(name string) bool {
	return name == p5ReportDatabase || (strings.HasPrefix(name, "perf_") && !strings.Contains(name, "/"))
}

func p5ReportOK(t testing.TB, err error, operation string) {
	t.Helper()
	if err != nil {
		// Do not render DSNs or SQL parameters.
		t.Fatalf("%s failed: error_type=%T", operation, err)
	}
}

// queue inserts a queued report with an explicit created_at (claim order).
func (f p5ReportFixture) queue(t testing.TB, org uint, m usagereport.Month, partial bool, trigger usagereport.Trigger, createdAt time.Time) usagereport.Report {
	t.Helper()
	r := usagereport.Report{ID: uuid.NewString(), OrganizationID: org, Month: m, State: usagereport.StateQueued, Partial: partial,
		Trigger: trigger, SchemaVersion: usagereport.SchemaVersion, CreatedAt: createdAt}
	p5ReportOK(t, f.repo.Create(context.Background(), r), "queue synthetic report")
	return r
}

// row reads the stored row directly (no organization scope), for assertions.
func (f p5ReportFixture) row(t testing.TB, id string) reportRow {
	t.Helper()
	var rows []reportRow
	p5ReportOK(t, f.db.Raw(`SELECT `+listColumns+`, snapshot FROM org_usage_reports WHERE id = ?`, id).Scan(&rows).Error, "read report row")
	if len(rows) != 1 {
		t.Fatalf("report row count = %d, want 1", len(rows))
	}
	return rows[0]
}

func (f p5ReportFixture) count(t testing.TB, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	p5ReportOK(t, f.db.Raw(sql, args...).Scan(&n).Error, "count rows")
	return n
}

// usage inserts one synthetic metered request. cost is an exact decimal string.
func (f p5ReportFixture) usage(t testing.TB, org, user uint, at time.Time, model, cost string) {
	t.Helper()
	p5ReportOK(t, f.db.Exec(`INSERT INTO token_usage (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		estimated_cost_usd, organization_id, created_at) VALUES (?, ?, 'synthetic', 10, 5, 15, ?::numeric, ?, ?)`,
		fmt.Sprint(user), model, cost, org, at).Error, "seed synthetic usage")
}

type p5ReportFeatures map[string]bool

func (f p5ReportFeatures) FeatureEnabled(_ context.Context, _ uint, key string) (bool, error) {
	return f[key], nil
}

// service is the real Service over the real repository; reliability and
// routing readers are absent, so the build reads only this repository.
func (f p5ReportFixture) service(store usagereport.Store, notifier usagereport.Notifier, now func() time.Time) *usagereport.Service {
	if store == nil {
		store = f.repo
	}
	builder := usagereport.NewBuilder(f.repo, nil, nil, p5ReportFeatures{})
	return usagereport.NewService(store, builder, f.repo, notifier, "https://app.example.invalid", zerolog.Nop()).WithClock(now)
}

func p5ReportAt(t time.Time) func() time.Time { return func() time.Time { return t } }

// p5ReportMail captures announcements; nothing is delivered anywhere.
type p5ReportMail struct{ sent map[string]int }

func (m *p5ReportMail) Notify(_ context.Context, to, _, _ string) error {
	if m.sent == nil {
		m.sent = map[string]int{}
	}
	m.sent[to]++
	return nil
}
