package database

import (
	"context"
	"testing"
)

// RunMigrationsOn applies every migration on the one session it is given.
func TestRunMigrationsOnPinnedSession(t *testing.T) {
	db, schema, quoted := openEmptySchema(t)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := RunMigrationsOn(ctx, conn, schema); err != nil {
		t.Fatalf("migrate on session: %v", err)
	}
	if got := mustInt(t, db, quoted, `SELECT count(*) FROM {{S}}.schema_migrations`); got != 2 {
		t.Fatalf("schema_migrations rows = %d, want 2", got)
	}
	if got := tableCount(t, db, schema); got != allMigrationTables {
		t.Fatalf("tables = %d, want %d", got, allMigrationTables)
	}
	// Idempotent on the same session.
	if err := RunMigrationsOn(ctx, conn, schema); err != nil {
		t.Fatalf("rerun: %v", err)
	}
}

// When the session (and with it any session lock its caller holds) is lost,
// the migration fails: nothing runs on another connection.
func TestRunMigrationsOnFailsWhenTheSessionIsLost(t *testing.T) {
	db, schema, _ := openEmptySchema(t)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var pid int
	if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrationsOn(ctx, conn, schema); err == nil {
		t.Fatal("a lost session must fail the migration")
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil || exists {
		t.Fatalf("nothing may be applied elsewhere: schema exists=%v %v", exists, err)
	}
}
