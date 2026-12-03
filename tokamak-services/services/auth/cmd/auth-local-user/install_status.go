package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver

	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/contract/dbutil"
)

// Install states printed by install-status, and claim results printed by
// claim-keyring.
const (
	installFresh       = "fresh"
	installInitialized = "initialized"
	keyringClaimed     = "claimed"
	keyringMismatch    = "mismatch"
)

// maxKeyringFingerprint bounds the stored fingerprint (a hash, not a secret).
const maxKeyringFingerprint = 256

// openAuthDB connects with the DSN and schema alone: these launcher commands
// need no encryption secret and run no migrations. It returns the schema as
// a quoted identifier.
func openAuthDB(dsn, schema string) (*sql.DB, string, string, error) {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		schema = "tokamak_auth"
	}
	if !dbutil.PgIdentRE.MatchString(schema) {
		return nil, "", "", fmt.Errorf("invalid TOKAMAK_AUTH_DB_SCHEMA %q", schema)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, "", "", fmt.Errorf("open auth database: %w", err)
	}
	return db, schema, `"` + strings.ReplaceAll(schema, `"`, `""`) + `"`, nil
}

// installStatusCmd prints exactly one line, "fresh" or "initialized", for the
// installer to decide whether this database has ever been set up. It writes
// nothing.
func installStatusCmd(ctx context.Context, dsn, schema string, stdout io.Writer) error {
	state, err := installStatus(ctx, dsn, schema)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, state)
	return nil
}

// installStatus is "fresh" when the auth schema does not exist, or exists
// with no users, no first-administrator bootstrap record and no installation
// claim (tables that do not exist yet count as empty); otherwise
// "initialized".
func installStatus(ctx context.Context, dsn, schema string) (string, error) {
	db, name, quoted, err := openAuthDB(dsn, schema)
	if err != nil {
		return "", err
	}
	defer db.Close()

	var schemaExists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, name).Scan(&schemaExists); err != nil {
		return "", fmt.Errorf("check auth schema: %w", err)
	}
	if !schemaExists {
		return installFresh, nil
	}
	for _, table := range []string{"users", "local_bootstrap", "local_install"} {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+"."+table).Scan(&exists); err != nil {
			return "", fmt.Errorf("check %s: %w", table, err)
		}
		if !exists {
			continue
		}
		var hasRows bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoted+`.`+table+`)`).Scan(&hasRows); err != nil {
			return "", fmt.Errorf("read %s: %w", table, err)
		}
		if hasRows {
			return installInitialized, nil
		}
	}
	return installFresh, nil
}

// claimKeyringCmd binds the database to the launcher's keyring fingerprint,
// once: it prints "claimed" when the claim now holds the fingerprint (just
// written, or written earlier with the same value) and "mismatch" when
// another installation claimed it; both exit 0. It must run after migrate.
// It holds the same installation advisory lock as migrate-and-claim, so a
// "mismatch" from migrate-and-claim means nothing was migrated.
func claimKeyringCmd(ctx context.Context, args []string, dsn, schema string, stdout io.Writer) error {
	fs := flag.NewFlagSet("claim-keyring", flag.ContinueOnError)
	raw := fs.String("fingerprint", "", "fingerprint of the launcher's keyring")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	fingerprint := strings.TrimSpace(*raw)
	if fingerprint == "" || len(fingerprint) > maxKeyringFingerprint {
		return fmt.Errorf("--fingerprint is required (1-%d characters)", maxKeyringFingerprint)
	}
	result, err := claimKeyring(ctx, dsn, schema, fingerprint)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, result)
	return nil
}

// checkKeyringCmd reports, without writing, how the installation claim
// relates to fingerprint F: "match" (the claim holds F), "mismatch" (it holds
// another fingerprint), "none" (the table exists, unclaimed) or "absent" (no
// local_install table: no schema or not migrated); exit 0. It reads inside a
// READ ONLY transaction.
func checkKeyringCmd(ctx context.Context, args []string, dsn, schema string, stdout io.Writer) error {
	fs := flag.NewFlagSet("check-keyring", flag.ContinueOnError)
	raw := fs.String("fingerprint", "", "fingerprint of the launcher's keyring")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	fingerprint := strings.TrimSpace(*raw)
	if fingerprint == "" || len(fingerprint) > maxKeyringFingerprint {
		return fmt.Errorf("--fingerprint is required (1-%d characters)", maxKeyringFingerprint)
	}
	result, err := checkKeyring(ctx, dsn, schema, fingerprint)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, result)
	return nil
}

// Results printed by check-keyring.
const (
	keyringMatch = "match"
	keyringNone  = "none"
	// keyringAbsent: there is no local_install table (no schema, or not
	// migrated yet), so nothing can have claimed the database.
	keyringAbsent = "absent"
)

func checkKeyring(ctx context.Context, dsn, schema, fingerprint string) (string, error) {
	db, _, quoted, err := openAuthDB(dsn, schema)
	if err != nil {
		return "", err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("begin read-only check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+".local_install").Scan(&exists); err != nil {
		return "", fmt.Errorf("check local_install: %w", err)
	}
	if !exists {
		// No schema or not migrated yet: nothing has claimed it.
		return keyringAbsent, nil
	}
	var held string
	switch err := tx.QueryRowContext(ctx, `SELECT keyring_fingerprint FROM `+quoted+`.local_install WHERE id = 1`).Scan(&held); {
	case errors.Is(err, sql.ErrNoRows):
		return keyringNone, nil
	case err != nil:
		return "", fmt.Errorf("read installation claim: %w", err)
	case held == fingerprint:
		return keyringMatch, nil
	default:
		return keyringMismatch, nil
	}
}

func claimKeyring(ctx context.Context, dsn, schema, fingerprint string) (string, error) {
	var result string
	err := withInstallLock(ctx, dsn, schema, func(conn *sql.Conn, _, quoted string) error {
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+".local_install").Scan(&exists); err != nil {
			return fmt.Errorf("check local_install: %w", err)
		}
		if !exists {
			return errors.New("the auth schema is not migrated (no local_install table); run `auth-local-user migrate` first")
		}
		var err error
		result, err = claimOn(ctx, conn, quoted, fingerprint)
		return err
	})
	return result, err
}

// claimOn writes the claim if the slot is empty (an earlier claim wins and is
// never overwritten) and reports whether it now holds fingerprint. The
// caller holds the installation lock on conn.
func claimOn(ctx context.Context, conn *sql.Conn, quoted, fingerprint string) (string, error) {
	stmt := "INSERT INTO " + quoted + ".local_install (id, keyring_fingerprint) VALUES (1, $1) ON CONFLICT (id) DO NOTHING" //nolint:gosec // G202: quoted is the validated, quoted schema identifier, never request input
	if _, err := conn.ExecContext(ctx, stmt, fingerprint); err != nil {
		return "", fmt.Errorf("claim installation: %w", err)
	}
	held, err := heldFingerprint(ctx, conn, quoted)
	if err != nil {
		return "", err
	}
	if held == fingerprint {
		return keyringClaimed, nil
	}
	return keyringMismatch, nil
}

// withInstallLock runs fn on one dedicated session holding the schema's
// installation advisory lock (session level), the lock every claim and every
// migrate-and-claim takes, so a claim never interleaves with another
// installer's check, migration and claim. The lock is released explicitly;
// if that fails the session is discarded, which releases it.
func withInstallLock(ctx context.Context, dsn, schema string, fn func(conn *sql.Conn, name, quoted string) error) error {
	db, name, quoted, err := openAuthDB(dsn, schema)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(`+installLockKey+`)`, name); err != nil {
		return fmt.Errorf("lock installation: %w", err)
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, uerr := conn.ExecContext(uctx, `SELECT pg_advisory_unlock(`+installLockKey+`)`, name); uerr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn(conn, name, quoted)
}

// migrateAndClaimCmd migrates the auth schema and claims it for fingerprint
// F in one process, serialised with every other migrate-and-claim on the
// same schema by a session-level advisory lock. A database that another
// installation has already claimed is left exactly as it is: "mismatch" is
// printed WITHOUT migrating. Otherwise the migrations run, the claim is
// written if absent, and "claimed" is printed. Both exit 0.
func migrateAndClaimCmd(ctx context.Context, args []string, dsn, schema string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate-and-claim", flag.ContinueOnError)
	raw := fs.String("fingerprint", "", "fingerprint of the launcher's keyring")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	fingerprint := strings.TrimSpace(*raw)
	if fingerprint == "" || len(fingerprint) > maxKeyringFingerprint {
		return fmt.Errorf("--fingerprint is required (1-%d characters)", maxKeyringFingerprint)
	}
	result, err := migrateAndClaim(ctx, dsn, schema, fingerprint)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, result)
	return nil
}

// installLockKey is the session advisory lock migrate-and-claim holds; it
// is namespaced by schema so two auth schemas never wait on each other.
const installLockKey = `hashtextextended('tokamak-auth:local-install:' || $1, 0)`

func migrateAndClaim(ctx context.Context, dsn, schema, fingerprint string) (string, error) {
	var result string
	err := withInstallLock(ctx, dsn, schema, func(conn *sql.Conn, name, quoted string) error {
		held, err := heldFingerprint(ctx, conn, quoted)
		if err != nil {
			return err
		}
		if held != "" && held != fingerprint {
			result = keyringMismatch
			return nil
		}
		// On the locked session itself: if that session is lost, the next
		// migration statement fails instead of running unlocked elsewhere.
		if err := authdatabase.RunMigrationsOn(ctx, conn, name); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		result, err = claimOn(ctx, conn, quoted, fingerprint)
		return err
	})
	return result, err
}

// heldFingerprint returns the claimed fingerprint, or "" when the schema,
// the table or the row does not exist.
func heldFingerprint(ctx context.Context, conn *sql.Conn, quoted string) (string, error) {
	var exists bool
	if err := conn.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+".local_install").Scan(&exists); err != nil {
		return "", fmt.Errorf("check local_install: %w", err)
	}
	if !exists {
		return "", nil
	}
	var held string
	switch err := conn.QueryRowContext(ctx, `SELECT keyring_fingerprint FROM `+quoted+`.local_install WHERE id = 1`).Scan(&held); {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read installation claim: %w", err)
	}
	return held, nil
}
