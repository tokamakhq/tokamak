package postgres

import (
	"context"
	"testing"
)

func TestSignInOverridesRoundTrip(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	got, err := store.ListSignInOverrides(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("a fresh database has no overrides: %v %v", got, err)
	}
	if err := store.SetSignInOverrides(ctx, map[string]bool{"password": false, "email_code": true}, "ops@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSignInOverrides(ctx, map[string]bool{"password": true}, "ops@example.com"); err != nil {
		t.Fatal(err)
	}
	got, _ = store.ListSignInOverrides(ctx)
	if len(got) != 2 || got["password"] != true || got["email_code"] != true {
		t.Fatalf("upsert keeps one row per switch: %v", got)
	}
	var by string
	if err := store.db.QueryRowContext(ctx, `SELECT updated_by FROM signin_settings WHERE key = 'password'`).Scan(&by); err != nil || by != "ops@example.com" {
		t.Fatalf("who changed it is recorded: %q %v", by, err)
	}

	if err := store.SetSignInOverrides(ctx, map[string]bool{"admin": true}, "x"); err == nil {
		t.Fatal("an unknown switch must be refused")
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO signin_settings (key, enabled) VALUES ('rbac', true)`); err == nil {
		t.Fatal("the table itself only accepts the three switches")
	}

	if err := store.ClearSignInOverrides(ctx, "password"); err != nil {
		t.Fatal(err)
	}
	got, _ = store.ListSignInOverrides(ctx)
	if len(got) != 1 || got["email_code"] != true {
		t.Fatalf("clearing one switch resets only it: %v", got)
	}
	if err := store.ClearSignInOverrides(ctx, "nope"); err == nil {
		t.Fatal("unknown key on clear")
	}
	if err := store.ClearSignInOverrides(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.ListSignInOverrides(ctx); len(got) != 0 {
		t.Fatalf("clearing everything: %v", got)
	}
}
