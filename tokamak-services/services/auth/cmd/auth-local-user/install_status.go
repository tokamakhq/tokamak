package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver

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
// another fingerprint) or "none" (unclaimed); exit 0. It fails when the
// schema is not migrated. It reads inside a READ ONLY transaction.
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
		return "", errors.New("the auth schema is not migrated (no local_install table); run `auth-local-user migrate` first")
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
	db, _, quoted, err := openAuthDB(dsn, schema)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, quoted+".local_install").Scan(&exists); err != nil {
		return "", fmt.Errorf("check local_install: %w", err)
	}
	if !exists {
		return "", errors.New("the auth schema is not migrated (no local_install table); run `auth-local-user migrate` first")
	}
	// One statement claims an empty slot; a concurrent or earlier claim wins
	// and is never overwritten. The read-back decides the answer.
	if _, err := db.ExecContext(ctx, `INSERT INTO `+quoted+`.local_install (id, keyring_fingerprint) VALUES (1, $1)
ON CONFLICT (id) DO NOTHING`, fingerprint); err != nil {
		return "", fmt.Errorf("claim installation: %w", err)
	}
	var held string
	if err := db.QueryRowContext(ctx, `SELECT keyring_fingerprint FROM `+quoted+`.local_install WHERE id = 1`).Scan(&held); err != nil {
		return "", fmt.Errorf("read installation claim: %w", err)
	}
	if held == fingerprint {
		return keyringClaimed, nil
	}
	return keyringMismatch, nil
}
