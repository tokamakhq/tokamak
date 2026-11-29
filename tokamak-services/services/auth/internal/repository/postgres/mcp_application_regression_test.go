package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/mcpgrant"
)

func TestApplicationMCPTokenLiveEnablementAndIssuanceRace(t *testing.T) {
	store := openTestStore(t)
	c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	org := seedOrg(t, store, "mcp-app-race", false)
	actor := verifiedHuman(t, store, "mcp-app-actor", "actor@app.example.test")
	seedMembership(t, store, org, actor, "active")
	if _, err := store.SetMCPOrganizationSettings(c, actor, org, true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetApplicationEnabled(c, org, "example-app", true, actor); err != nil {
		t.Fatal(err)
	}
	token := func(app string) mcpgrant.ServiceToken {
		now := time.Now().UTC()
		return mcpgrant.ServiceToken{ID: uuid.NewString(), OrganizationID: org, ApplicationID: app,
			Name: "regression", Scopes: []string{"tokamak.usage.read"}, TokenHash: uuid.NewString(), CreatedBy: actor,
			CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	}
	appToken, plainToken := token("example-app"), token("")
	for _, in := range []mcpgrant.ServiceToken{appToken, plainToken} {
		if _, err := store.CreateMCPServiceToken(c, in); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ResolveMCPServiceToken(c, in.TokenHash, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// An operator-side enablement deletion must fail closed even without the
	// service's revocation sweep. Keep the deleting transaction open so a new
	// issuance demonstrably waits for it and must re-read after the lock wait.
	disable, err := store.db.BeginTx(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disable.Rollback() }()
	if _, err := disable.ExecContext(c, "SELECT id FROM organizations WHERE id = $1 FOR UPDATE", org); err != nil {
		t.Fatal(err)
	}
	if _, err := disable.ExecContext(c, "DELETE FROM organization_applications WHERE organization_id = $1", org); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := store.CreateMCPServiceToken(c, token("example-app")); done <- err }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := store.db.QueryRowContext(c, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity a
   WHERE a.wait_event_type = 'Lock' AND a.query LIKE '%UPDATE OF o%'
    AND EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = a.pid AND l.relation = 'organizations'::regclass))`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("issuance did not wait for disable: %v", err)
		case <-c.Done():
			t.Fatal(c.Err())
		case <-ticker.C:
		}
	}
	if err := disable.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, mcpgrant.ErrForbidden) {
			t.Fatalf("issuance across disable: %v", err)
		}
	case <-c.Done():
		t.Fatal(c.Err())
	}
	if _, err := store.ResolveMCPServiceToken(c, appToken.TokenHash, time.Now()); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("app token resolved with application disabled: %v", err)
	}
	if _, err := store.ResolveMCPServiceToken(c, plainToken.TokenHash, time.Now()); err != nil {
		t.Fatalf("unbound service token changed semantics: %v", err)
	}
	var count int
	if err := store.db.QueryRowContext(c, "SELECT count(*) FROM mcp_service_tokens WHERE organization_id = $1", org).Scan(&count); err != nil || count != 2 {
		t.Fatalf("racing issuance wrote a token: count=%d err=%v", count, err)
	}
	// The supported disable path permanently revokes only app-bound tokens.
	if err := store.SetApplicationEnabled(c, org, "example-app", false, actor); err != nil {
		t.Fatal(err)
	}
	if err := store.SetApplicationEnabled(c, org, "example-app", true, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveMCPServiceToken(c, appToken.TokenHash, time.Now()); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("app token resurrected after re-enable: %v", err)
	}
	if _, err := store.ResolveMCPServiceToken(c, plainToken.TokenHash, time.Now()); err != nil {
		t.Fatal(err)
	}
}
