// Package migrationtest provides a test harness that applies real migration
// files from services/migrations against a live PostgreSQL database, so the
// down-migration audit from the Tokamak Brain plan (Appendix D) can run as
// regular Go tests in CI.
//
// Each test calls New(t) to get a Harness on its own clean schema, then drives
// the migrator forward and back via MigrateTo / MigrateDown, asserting on the
// resulting database state.
//
// Tests skip cleanly when TOKAMAK_TEST_DATABASE_URL is unset, mirroring the
// existing repository-level integration-test convention.
package migrationtest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	iofs "github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/lib/pq" // postgres driver

	"tokamak/contract/dbutil"
	"tokamak/core/internal/infra/database"
	"tokamak/core/migrations"
)

// baselineVersion is the one and only migration version: 000001_baseline is
// the squash of the former migration chain, so every test that wants "the
// current schema" migrates to it.
const baselineVersion uint = 1

// DSNEnv is the environment variable that holds the test-database DSN.
// It must point at an isolated database — the harness drops and recreates
// the target schema on every New().
const DSNEnv = "TOKAMAK_TEST_DATABASE_URL"

// SchemaEnv lets a test environment override the schema the harness
// installs into. Defaults to the production schema name so existing tests
// keep working without ceremony.
const SchemaEnv = "TOKAMAK_CORE_DB_SCHEMA"

// SchemaName is the schema used by the application and managed by the
// migrate driver's MigrationsTable. Sourced from $TOKAMAK_CORE_DB_SCHEMA
// when set so the same harness exercises a non-default schema in CI.
var SchemaName = func() string {
	v := strings.TrimSpace(os.Getenv(SchemaEnv))
	if v == "" {
		return "llm_api"
	}
	if !dbutil.PgIdentRE.MatchString(v) {
		panic(fmt.Sprintf("%s=%q is not a valid Postgres identifier", SchemaEnv, v))
	}
	return v
}()

// SkipIfNoDSN skips the calling test when DSNEnv is unset and returns the
// DSN otherwise.
func SkipIfNoDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(DSNEnv))
	if dsn == "" {
		t.Skipf("%s is not set; skipping migration test", DSNEnv)
	}
	return dsn
}

// BoundDSN returns the test DSN with the harness's schema bound into its
// search_path, skipping the test when no DSN is configured.
//
// Five repository suites open their OWN *gorm.DB against the same database, and
// each has to bind the schema the same way New() does. The search_path travels
// in the DSN rather than in a SET statement because gorm pools connections: a
// SET on one of them does not bind the others, and an unqualified table name
// then resolves differently depending on which connection served the query.
//
// It is a helper rather than five copies because WithSearchPath REFUSES a schema
// name it cannot safely interpolate, and an error return handled five times is
// four more places for the handling to differ.
func BoundDSN(t *testing.T) string {
	t.Helper()
	bound, err := dbutil.WithSearchPath(SkipIfNoDSN(t), SchemaName)
	if err != nil {
		t.Fatalf("bind search_path: %v", err)
	}
	return bound
}

// Harness owns the *sql.DB and *migrate.Migrate for a single test. The
// schema is reset to empty on construction so tests start from a known
// version=0 state.
type Harness struct {
	DB *sql.DB
	M  *migrate.Migrate
	// Conn is the ONE connection every migration runs on, handed to the
	// migrate driver by New. It is exposed so a test can set a session GUC on
	// the connection the migrator will use (a database-level ALTER DATABASE SET
	// would not reach it, because it started before the setting existed).
	Conn *sql.Conn
}

// New opens a connection to the test database, drops + recreates the
// llm_api schema (so version=0), and returns a ready Harness. Cleanup
// closes both the migrate driver and the underlying *sql.DB.
func New(t *testing.T) *Harness {
	t.Helper()
	dsn := SkipIfNoDSN(t)

	bound, err := dbutil.WithSearchPath(dsn, SchemaName)
	if err != nil {
		t.Fatalf("bind search_path: %v", err)
	}
	db, err := sql.Open("postgres", bound)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}

	if _, err := db.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", SchemaName)); err != nil {
		_ = db.Close()
		t.Fatalf("drop schema: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), fmt.Sprintf("CREATE SCHEMA %s", SchemaName)); err != nil {
		_ = db.Close()
		t.Fatalf("create schema: %v", err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		t.Fatalf("conn: %v", err)
	}
	// Bind the migration connection to the target schema so unqualified
	// table references inside migration SQL resolve to {{SCHEMA}}.
	if _, err := conn.ExecContext(context.Background(),
		fmt.Sprintf("SET search_path TO %s, public", SchemaName)); err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatalf("set search_path: %v", err)
	}
	// This harness owns an isolated, reset database and explicitly authorizes
	// maintenance upgrades. Gate tests override this on the same connection.
	if _, err := conn.ExecContext(context.Background(), "SET tokamak.usage_identity_maintenance = 'on'"); err != nil {
		t.Fatalf("enable isolated migration maintenance: %v", err)
	}
	drv, err := postgres.WithConnection(context.Background(), conn, &postgres.Config{
		MigrationsTable: "schema_migrations",
		SchemaName:      SchemaName,
	})
	if err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatalf("driver: %v", err)
	}
	src, err := iofs.New(database.SchemaTemplateFS{Base: migrations.FS, Schema: SchemaName}, ".")
	if err != nil {
		_ = drv.Close()
		_ = db.Close()
		t.Fatalf("source: %v", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", drv)
	if err != nil {
		_ = drv.Close()
		_ = db.Close()
		t.Fatalf("migrate: %v", err)
	}

	h := &Harness{DB: db, M: m, Conn: conn}
	t.Cleanup(func() {
		// migrate.Close() closes the underlying driver (and thus the
		// dedicated conn) and the source.
		srcErr, dbErr := m.Close()
		if srcErr != nil {
			t.Logf("close migrate source: %v", srcErr)
		}
		if dbErr != nil {
			t.Logf("close migrate driver: %v", dbErr)
		}
		_ = db.Close()
	})
	return h
}

// MigrateTo applies up migrations until the database is at the requested
// version. ErrNoChange is treated as success.
func (h *Harness) MigrateTo(t *testing.T, version uint) {
	t.Helper()
	if err := h.M.Migrate(version); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrate to %d: %v", version, err)
	}
}

// MigrateDown rolls back exactly one migration step.
func (h *Harness) MigrateDown(t *testing.T) {
	t.Helper()
	if err := h.M.Steps(-1); err != nil {
		t.Fatalf("migrate down one step: %v", err)
	}
}

// MigrateDownExpectError rolls back one step and asserts the resulting
// error contains `want`. The migration runner sets the schema_migrations
// row dirty when a down fails, so callers that want to retry must call
// Force(...) themselves.
func (h *Harness) MigrateDownExpectError(t *testing.T, want string) error {
	t.Helper()
	err := h.M.Steps(-1)
	if err == nil {
		t.Fatalf("migrate down: expected error containing %q, got nil", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("migrate down: error %q did not contain %q", err.Error(), want)
	}
	return err
}

// Force sets the migrate driver's recorded version, clearing the dirty bit.
// Use after MigrateDownExpectError when the test wants to continue stepping.
func (h *Harness) Force(t *testing.T, version int) {
	t.Helper()
	if err := h.M.Force(version); err != nil {
		t.Fatalf("force version %d: %v", version, err)
	}
}

// Version returns the current applied version, or 0 if no migrations have
// been applied.
func (h *Harness) Version(t *testing.T) uint {
	t.Helper()
	v, _, err := h.M.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0
	}
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	return v
}

// Exec runs a single SQL statement against the test database.
func (h *Harness) Exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.DB.ExecContext(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// ExecExpectError runs a statement that MUST fail, and asserts the failure names
// `want`.
//
// It exists because the interesting half of a CHECK, a trigger or a unique index
// is what it REFUSES, and a test that only inserts legal rows proves nothing about
// it. Matching on a substring of the message rather than merely on "an error
// happened" is what stops the test passing for the wrong reason — a typo in the
// column list also produces an error.
func (h *Harness) ExecExpectError(t *testing.T, sql, want string, args ...any) {
	t.Helper()
	_, err := h.DB.ExecContext(context.Background(), sql, args...)
	if err == nil {
		t.Fatalf("exec %q succeeded; expected a failure naming %q", sql, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("exec %q failed with %v; expected the error to name %q", sql, err, want)
	}
}

// Stmt is one statement inside a multi-statement transaction. See ExecTx.
type Stmt struct {
	SQL  string
	Args []any
}

// S builds a Stmt. Sugar, so a transaction reads as a list of statements rather
// than as a list of struct literals.
func S(sql string, args ...any) Stmt { return Stmt{SQL: sql, Args: args} }

// ExecTx runs several statements inside ONE transaction and commits it.
//
// It exists because statement-at-a-time autocommit cannot express an invariant that
// spans statements, and the schema adds one: a settlement resolution requires exactly one
// SEALED token_usage row, enforced by a DEFERRABLE INITIALLY DEFERRED constraint
// trigger. The real settle transaction writes the resolution FIRST and seals the usage
// row after it, which is legal because the check runs at COMMIT. Run those same two
// statements through Exec and each becomes its own transaction, so the check fires at
// the end of the first one and correctly refuses a resolution nothing has settled.
//
// A test that seeds a settlement therefore has to seed it the way the system writes
// it. That is not test ceremony — it is the test agreeing with the rule.
func (h *Harness) ExecTx(t *testing.T, stmts ...Stmt) {
	t.Helper()
	if err := h.execTx(stmts); err != nil {
		t.Fatalf("tx: %v", err)
	}
}

// ExecTxExpectError runs a transaction that MUST fail, and asserts the failure names
// `want`. The failure may come from a statement or from COMMIT — a DEFERRED constraint
// speaks only at COMMIT, and a test that could not observe that would be blind to the
// half of the guard that matters.
func (h *Harness) ExecTxExpectError(t *testing.T, want string, stmts ...Stmt) {
	t.Helper()
	err := h.execTx(stmts)
	if err == nil {
		t.Fatalf("transaction committed; expected a failure naming %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("transaction failed with %v; expected the error to name %q", err, want)
	}
}

func (h *Harness) execTx(stmts []Stmt) error {
	tx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(context.Background(), s.SQL, s.Args...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec %q: %w", s.SQL, err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// QueryInt runs a query that returns a single int column and returns its
// value. Used by the seeded-down tests to count rows before/after.
func (h *Harness) QueryInt(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := h.DB.QueryRowContext(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return n
}

// QueryStr runs a query that returns a single text column and returns its
// value, or "(missing)" when the query matched no row.
//
// A distinguishable sentinel rather than a Fatalf: half the assertions that want
// a rendered value ("which day did this bucket land on") are meaningful when
// there is NO bucket, and t.Fatalf inside a helper reports the helper's line
// rather than the missing bucket.
func (h *Harness) QueryStr(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	err := h.DB.QueryRowContext(context.Background(), query, args...).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "(missing)"
	}
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return s
}

// SetMigrationSetting applies a session-level SET to the connection the
// migrator runs on, so a migration that reads the GUC sees it. See Harness.Conn
// for why this cannot be done with ALTER DATABASE.
//
// The name is checked against the identifier pattern because it is
// interpolated: a GUC name is not a parameter position.
func (h *Harness) SetMigrationSetting(t *testing.T, name, value string) {
	t.Helper()
	for _, part := range strings.Split(name, ".") {
		if !dbutil.PgIdentRE.MatchString(part) {
			t.Fatalf("%q is not a settable parameter name", name)
		}
	}
	if _, err := h.Conn.ExecContext(context.Background(),
		fmt.Sprintf("SET %s = %s", name, quoteSQLLiteral(value))); err != nil {
		t.Fatalf("set %s: %v", name, err)
	}
}

// quoteSQLLiteral renders a string as a single-quoted SQL literal.
func quoteSQLLiteral(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// HasColumn reports whether the given column exists on the given table in
// the llm_api schema.
func (h *Harness) HasColumn(t *testing.T, table, column string) bool {
	t.Helper()
	return h.QueryInt(t, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND column_name = $3`,
		SchemaName, table, column) > 0
}

// HasTable reports whether the given table exists in the llm_api schema.
func (h *Harness) HasTable(t *testing.T, table string) bool {
	t.Helper()
	return h.QueryInt(t, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = $1 AND table_name = $2`,
		SchemaName, table) > 0
}

// HasIndex reports whether the given index exists in the llm_api schema.
func (h *Harness) HasIndex(t *testing.T, index string) bool {
	t.Helper()
	return h.QueryInt(t, `
		SELECT COUNT(*) FROM pg_indexes
		WHERE schemaname = $1 AND indexname = $2`,
		SchemaName, index) > 0
}

// IsNullable returns information_schema.columns.is_nullable for the column.
func (h *Harness) IsNullable(t *testing.T, table, column string) string {
	t.Helper()
	var s string
	err := h.DB.QueryRowContext(context.Background(), `
		SELECT is_nullable FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND column_name = $3`,
		SchemaName, table, column).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "(missing)"
	}
	if err != nil {
		t.Fatalf("is_nullable: %v", err)
	}
	return s
}

// SchemaSnapshot returns a deterministic, line-oriented fingerprint of the
// columns, indexes, constraints, and enum labels that live in the llm_api
// schema. Used by up_down_up tests to assert the schema converges.
//
// The snapshot intentionally excludes oids and other volatile identifiers
// so two runs against the same schema produce byte-identical output.
func (h *Harness) SchemaSnapshot(t *testing.T) string {
	t.Helper()
	var b strings.Builder

	dump := func(header, q string, args ...any) {
		b.WriteString(header)
		b.WriteString("\n")
		rows, err := h.DB.QueryContext(context.Background(), q, args...)
		if err != nil {
			t.Fatalf("snapshot query %q: %v", header, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("snapshot scan: %v", err)
			}
			parts := make([]string, len(cols))
			for i, c := range cols {
				parts[i] = fmt.Sprintf("%s=%v", c, vals[i])
			}
			b.WriteString("  ")
			b.WriteString(strings.Join(parts, ","))
			b.WriteString("\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("snapshot rows: %v", err)
		}
	}

	dump("-- columns --", `
		SELECT table_name, column_name, data_type, is_nullable, column_default
		FROM information_schema.columns
		WHERE table_schema = $1
		ORDER BY table_name, column_name`, SchemaName)

	dump("-- indexes --", `
		SELECT tablename, indexname, indexdef
		FROM pg_indexes
		WHERE schemaname = $1
		ORDER BY tablename, indexname`, SchemaName)

	dump("-- constraints --", `
		SELECT conrelid::regclass::text AS table_name, conname, pg_get_constraintdef(oid) AS def
		FROM pg_constraint
		WHERE connamespace = ($1::text)::regnamespace
		ORDER BY table_name, conname`, SchemaName)

	dump("-- enums --", `
		SELECT n.nspname AS schema, t.typname AS type, e.enumlabel AS label
		FROM pg_type t
		JOIN pg_enum e ON t.oid = e.enumtypid
		JOIN pg_namespace n ON n.oid = t.typnamespace
		WHERE n.nspname = $1
		ORDER BY t.typname, e.enumsortorder`, SchemaName)

	return b.String()
}

// DeriveRollups builds the 5-minute and daily buckets for every token_usage row
// that has none, the way CreateBatchWithRollups does in production.
//
// It exists because the schema RETIRED the AFTER INSERT rollup triggers. Before that,
// a raw `INSERT INTO token_usage` in a test produced its buckets as a side effect,
// and a great many tests in this package were written against that. After it, the
// buckets are the Go batch writer's job — so a raw insert leaves a row with no
// bucket, and every guard that requires one (the settlement cost-correction, most
// of the schema seals) fails on a condition production never reaches.
//
// The alternative was to reshape every seed into the batch writer's exact
// statement, which would couple these migration tests to a repository they are not
// testing. This does what the retired triggers did, under the declaration the schema
// requires, and leaves each test's seed readable as the row it means.
//
// IT GROUPS ON ALL EIGHT KEY COLUMNS, api_key_id included. Grouping on seven —
// which it did until the schema widened uk_token_usage_5min — collapsed rows that the
// real schema keeps apart, so a test seeding two api keys got ONE bucket and any
// assertion about per-key behaviour was answered by a shape production never has.
// A helper that derives a different key than the table it derives into is worse
// than no helper.
func (h *Harness) DeriveRollups(t *testing.T) {
	t.Helper()

	// THE HELPER FOLLOWS THE SCHEMA IT IS CALLED AGAINST. api_key_id joined the
	// rollup key in the schema, and this is called by tests pinned both before and
	// after that — so the column list is decided by asking the catalog rather than
	// by assuming a version. Hard-coding it either way breaks half the callers:
	// with the column, everything below the schema fails "column does not exist";
	// without it, everything above collapses rows the real key keeps apart, which
	// is the quieter and worse failure.
	var keyed bool
	if err := h.DB.QueryRowContext(context.Background(), `
		SELECT EXISTS (
		    SELECT 1 FROM information_schema.columns
		     WHERE table_schema = $1 AND table_name = 'token_usage_5min'
		       AND column_name = 'api_key_id')`, SchemaName).Scan(&keyed); err != nil {
		t.Fatalf("derive rollups: probe api_key_id: %v", err)
	}
	keyCol, keyExpr, groupBy := "", "", "GROUP BY 1, 2, 3, 4, 5, 6, 7"
	if keyed {
		keyCol = "api_key_id,"
		keyExpr = "COALESCE(u.api_key_id, '00000000-0000-0000-0000-000000000000'::uuid),"
		groupBy = "GROUP BY 1, 2, 3, 4, 5, 6, 7, 8"
	}

	tx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("derive rollups: begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(), `SET LOCAL TIME ZONE 'UTC'; SET LOCAL tokamak.usage_rollup_write = 'on'`); err != nil {
		t.Fatalf("derive rollups: declare: %v", err)
	}
	derive := fmt.Sprintf(`
INSERT INTO token_usage_5min (
    bucket_time, user_id, project_id, model, provider, organization_id, team_id,
    %s
    total_prompt_tokens, total_completion_tokens, total_tokens,
    request_count, estimated_cost_usd, updated_at)
SELECT date_trunc('hour', u.created_at)
           + (floor(extract(minute FROM u.created_at) / 5) * interval '5 minutes'),
       u.user_id, COALESCE(u.project_id, ''), u.model, u.provider,
       COALESCE(u.organization_id, 0), COALESCE(u.team_id, 0),
       %s
       SUM(u.prompt_tokens), SUM(u.completion_tokens), SUM(u.total_tokens),
       COUNT(*), SUM(COALESCE(u.estimated_cost_usd, 0)), NOW()
FROM token_usage u
%s
ON CONFLICT DO NOTHING;

INSERT INTO token_usage_daily (
    usage_date, user_id, project_id, model, provider, organization_id, team_id,
    %s
    total_prompt_tokens, total_completion_tokens, total_tokens,
    request_count, estimated_cost_usd, updated_at)
SELECT DATE(u.created_at), u.user_id, COALESCE(u.project_id, ''), u.model, u.provider,
       COALESCE(u.organization_id, 0), COALESCE(u.team_id, 0),
       %s
       SUM(u.prompt_tokens), SUM(u.completion_tokens), SUM(u.total_tokens),
       COUNT(*), SUM(COALESCE(u.estimated_cost_usd, 0)), NOW()
FROM token_usage u
%s
ON CONFLICT DO NOTHING;`, keyCol, keyExpr, groupBy, keyCol, keyExpr, groupBy)
	if _, err := tx.ExecContext(context.Background(), derive); err != nil {
		t.Fatalf("derive rollups: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("derive rollups: commit: %v", err)
	}
}
