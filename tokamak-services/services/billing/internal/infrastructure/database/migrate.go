// Package database owns the tokamak-billing schema lifecycle: the embedded
// SQL migration runner, and the schema-initialization check behind /readyz.
//
// Mirrors services/auth/internal/infrastructure/database so the two peer
// services keep identical migration semantics (search_path-bound
// connection, {{SCHEMA}} templating, one transaction per file, versions
// recorded in <schema>.schema_migrations). It diverges from auth in one
// deliberate way: auth's readiness is a connection ping and an empty DSN is
// a silent pass, because auth has a DB-less core-compat mode. Billing has
// none, so an empty DSN is an error and readiness additionally proves the
// configured schema was migrated (see CheckReady).
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"tokamak/billing/migrations"
	"tokamak/contract/dbutil"
)

// DefaultSchema is the schema tokamak-billing owns when
// TOKAMAK_BILLING_DB_SCHEMA is unset.
const DefaultSchema = "tokamak_billing"

// migrationTable is the per-schema ledger of applied versions. Its
// presence is what readiness treats as "this schema is initialized".
const migrationTable = "schema_migrations"

type Config struct {
	DSN    string
	Schema string
}

// migrationAdvisoryLockKey is the cluster-wide key the migration runner
// serialises on. Chosen once and never changed: two processes computing
// different keys for the same schema would each think they held the lock.
//
// It is a session-level `pg_advisory_lock`, not a transaction-level one, because
// the sequence it guards spans MANY transactions (one per file) plus the reads
// between them, and a transaction-scoped lock would be released after the first
// file.
const migrationAdvisoryLockKey int64 = 7268140502110001

// RunMigrations applies every embedded .up.sql not yet recorded in
// <schema>.schema_migrations, one transaction per file, under a cluster-wide
// advisory lock.
//
// The lock is the B1 review's ruling, delivered here because B2 is the PR that
// makes it necessary. Without it, two replicas booting concurrently both read
// `schema_migrations`, both see version N as unapplied, and both try to apply it.
// For B1's single bootstrap file that was survivable: the per-file transaction
// plus the `schema_migrations` primary key meant the loser failed its INSERT and
// the process exited non-zero rather than corrupting anything. It stops being
// survivable the moment a migration carries a data backfill over a money table,
// where a partially applied duplicate is not self-correcting — so the lock lands
// in the same PR as the first financial migration, not after it.
func RunMigrations(ctx context.Context, cfg Config) error {
	if strings.TrimSpace(cfg.DSN) == "" {
		return fmt.Errorf("billing db dsn is required")
	}
	schema, err := normalizeIdentifier(cfg.Schema, DefaultSchema)
	if err != nil {
		return err
	}

	// Bind the migration connection to the target schema via search_path
	// so unqualified table refs inside migration SQL resolve correctly. An
	// unbindable DSN is refused rather than opened: a migration run whose
	// search_path silently did not stick creates the money tables in `public`.
	bound, berr := dbutil.WithSearchPath(cfg.DSN, schema)
	if berr != nil {
		return berr
	}
	db, err := sql.Open("pgx", bound)
	if err != nil {
		return fmt.Errorf("open billing db: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping billing db: %w", err)
	}

	// The lock is taken on ONE dedicated connection held for the whole sequence.
	// Taking it through the pool would be wrong twice over: `pg_advisory_lock` is
	// session-scoped, so a pool that handed the unlock to a different connection
	// would leave the lock held until the process exited, and a pool that
	// reassigned the connection mid-sequence would run part of the migration
	// without it.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire billing migration connection: %w", err)
	}
	defer func() {
		// Unlock explicitly rather than relying on the connection closing:
		// db.Conn returns the connection to the pool, where the session — and
		// therefore the lock — would survive.
		if _, uerr := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockKey); uerr != nil {
			// Not fatal: the session ends with the process, and the lock with it.
			_ = uerr
		}
		_ = conn.Close()
	}()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLockKey); err != nil {
		return fmt.Errorf("take billing migration advisory lock: %w", err)
	}

	return applySQLMigrations(ctx, conn, schema)
}

// CheckReady is the readiness probe's backing check. A bare connection
// ping is not enough: billing that can reach Postgres but whose schema was
// never migrated would report ready and then fail every real query. So the
// check is deliberately three-part —
//
//  1. a DSN must be configured at all (an empty DSN is a failure, never a
//     silent pass — billing has no meaningful DB-less mode),
//  2. the connection must be live,
//  3. <schema>.schema_migrations must exist AND carry at least one applied
//     version, which is only true after the boot migrations have run
//     against the schema this process is configured for. That also catches
//     the misconfiguration where TOKAMAK_BILLING_DB_SCHEMA points at a
//     schema nobody migrated.
func CheckReady(ctx context.Context, cfg Config) error {
	if strings.TrimSpace(cfg.DSN) == "" {
		return errors.New("billing db dsn is not configured")
	}
	schema, err := normalizeIdentifier(cfg.Schema, DefaultSchema)
	if err != nil {
		return err
	}
	bound, berr := dbutil.WithSearchPath(cfg.DSN, schema)
	if berr != nil {
		return berr
	}
	db, err := sql.Open("pgx", bound)
	if err != nil {
		return fmt.Errorf("open billing db: %w", err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping billing db: %w", err)
	}
	return checkSchemaInitialized(ctx, db, schema)
}

// checkSchemaInitialized verifies the migration ledger exists in the
// configured schema and records at least one applied version.
//
// Existence and row count are two round-trips on purpose. Folding them into
// one statement (e.g. `CASE WHEN to_regclass(...) IS NULL THEN ... ELSE
// (SELECT count(*) FROM <table>) END`) does not work: PostgreSQL resolves
// every relation in the statement at parse/plan time, so a missing table
// raises "relation does not exist" before the CASE is ever evaluated. The
// guard has to complete before the count is even submitted.
func checkSchemaInitialized(ctx context.Context, db *sql.DB, schema string) error {
	// Existence comes from the catalog rather than to_regclass('schema.table').
	// to_regclass parses its argument as an SQL identifier, so an unquoted
	// mixed-case name is down-folded: PgIdentRE permits uppercase, and the
	// migration runner creates the schema quoted (case-preserving), so a
	// schema like "Billing_X" would exist as Billing_X while to_regclass
	// looked for billing_x and returned NULL — migrations succeeding while
	// readiness stayed 503 forever. pg_namespace.nspname / pg_class.relname
	// hold the exact stored names and are compared here as literal
	// parameters, so no folding happens.
	var exists bool
	if err := db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1
    AND c.relname = $2
    AND c.relkind IN ('r', 'p')
)`, schema, migrationTable).Scan(&exists); err != nil {
		return fmt.Errorf("inspect billing schema %q: %w", schema, err)
	}
	if !exists {
		return fmt.Errorf("billing schema %q has no %s table; migrations have not run", schema, migrationTable)
	}
	// Safe to interpolate: normalizeIdentifier validated the schema against
	// PgIdentRE and migrationTable is a package constant; both are quoted.
	var applied int
	if err := db.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT count(*) FROM %s.%s", quoteIdent(schema), quoteIdent(migrationTable),
	)).Scan(&applied); err != nil {
		return fmt.Errorf("count applied billing migrations in %q: %w", schema, err)
	}
	if applied == 0 {
		return fmt.Errorf("billing schema %q records no applied migrations", schema)
	}
	return nil
}

func applySQLMigrations(ctx context.Context, db *sql.Conn, schema string) error {
	quotedSchema := quoteIdent(schema)
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+quotedSchema); err != nil {
		return fmt.Errorf("create billing schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s.schema_migrations (
  version TEXT PRIMARY KEY,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`, quotedSchema)); err != nil {
		return fmt.Errorf("create billing schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("read billing migrations: %w", err)
	}
	for _, name := range migrationNames(entries) {
		applied, err := migrationApplied(ctx, db, quotedSchema, name)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read billing migration %s: %w", name, err)
		}
		sqlBody := strings.ReplaceAll(string(body), "{{SCHEMA}}", quotedSchema)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin billing migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, sqlBody); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply billing migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s.schema_migrations (version) VALUES ($1)", quotedSchema), name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record billing migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit billing migration %s: %w", name, err)
		}
	}
	return nil
}

func migrationApplied(ctx context.Context, db *sql.Conn, quotedSchema, name string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s.schema_migrations WHERE version = $1)", quotedSchema),
		name,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check billing migration %s: %w", name, err)
	}
	return exists, nil
}

func migrationNames(entries []fs.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".up.sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

func normalizeIdentifier(value, fallback string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	if !dbutil.PgIdentRE.MatchString(value) {
		return "", fmt.Errorf("invalid postgres identifier %q", value)
	}
	return value, nil
}

func quoteIdent(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}
