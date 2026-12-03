package database

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"tokamak/auth/migrations"
	"tokamak/contract/dbutil"
)

type Config struct {
	DSN    string
	Schema string
}

func RunMigrations(ctx context.Context, cfg Config) error {
	if strings.TrimSpace(cfg.DSN) == "" {
		return fmt.Errorf("auth db dsn is required")
	}
	schema, err := normalizeIdentifier(cfg.Schema, "tokamak_auth")
	if err != nil {
		return err
	}

	// Bind the migration connection to the target schema via search_path
	// so unqualified table refs inside migration SQL resolve correctly. A DSN
	// that cannot carry the option is refused here rather than opened unbound:
	// migrating into `public` because the schema silently did not stick is the
	// failure this returns instead of.
	bound, berr := dbutil.WithSearchPath(cfg.DSN, schema)
	if berr != nil {
		return berr
	}
	db, err := sql.Open("pgx", bound)
	if err != nil {
		return fmt.Errorf("open auth db: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping auth db: %w", err)
	}
	return applySQLMigrations(ctx, db, schema)
}

func Ping(ctx context.Context, dsn string) error {
	if strings.TrimSpace(dsn) == "" {
		return nil
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open auth db: %w", err)
	}
	defer db.Close()
	return db.PingContext(ctx)
}

// migrationExecutor is what the runner needs: a pool (*sql.DB, the service
// boot path) or one pinned session (*sql.Conn, RunMigrationsOn).
type migrationExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// RunMigrationsOn applies the auth migrations on one pinned session: every
// statement, transaction and check runs on conn, never on another
// connection. A caller that holds a session-level advisory lock on conn
// (auth-local-user migrate-and-claim) therefore migrates only while it holds
// that lock: if the session is lost, the next statement fails and nothing
// further is applied (each migration commits atomically with its
// schema_migrations row, so a lost session never leaves one half-applied).
// conn's search_path is set to the schema, as RunMigrations binds its
// connections, and left set.
func RunMigrationsOn(ctx context.Context, conn *sql.Conn, schemaName string) error {
	if conn == nil {
		return fmt.Errorf("auth migrations: no connection")
	}
	schema, err := normalizeIdentifier(schemaName, "tokamak_auth")
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "SET search_path TO "+quoteIdent(schema)); err != nil {
		return fmt.Errorf("bind auth migration session to schema: %w", err)
	}
	return applySQLMigrations(ctx, conn, schema)
}

func applySQLMigrations(ctx context.Context, db migrationExecutor, schema string) error {
	quotedSchema := quoteIdent(schema)
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+quotedSchema); err != nil {
		return fmt.Errorf("create auth schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s.schema_migrations (
  version TEXT PRIMARY KEY,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`, quotedSchema)); err != nil {
		return fmt.Errorf("create auth schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("read auth migrations: %w", err)
	}
	names := migrationNames(entries)
	for _, name := range names {
		applied, err := migrationApplied(ctx, db, quotedSchema, name)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read auth migration %s: %w", name, err)
		}
		sqlBody := strings.ReplaceAll(string(body), "{{SCHEMA}}", quotedSchema)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin auth migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, sqlBody); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply auth migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s.schema_migrations (version) VALUES ($1)", quotedSchema), name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record auth migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit auth migration %s: %w", name, err)
		}
	}
	return nil
}

func migrationApplied(ctx context.Context, db migrationExecutor, quotedSchema, name string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s.schema_migrations WHERE version = $1)", quotedSchema),
		name,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check auth migration %s: %w", name, err)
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
