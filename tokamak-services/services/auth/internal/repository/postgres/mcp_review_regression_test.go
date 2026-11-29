package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

// Regressions for standard MCP clients. Each test
// orders two writers through the server's own lock state (advisory gates and
// pg_stat_activity), never through sleeps.

// mcpGate holds an advisory lock on its own connection; a trigger the test
// installs waits on it, pausing a writer at a chosen point in its transaction.
type mcpGate struct {
	conn *sql.Conn
	key  int64
}

func holdMCPGate(t *testing.T, ctx context.Context, db *sql.DB, key int64) *mcpGate {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	gate := &mcpGate{conn: conn, key: key}
	t.Cleanup(func() { gate.release(); _ = conn.Close() })
	return gate
}

func (g *mcpGate) release() {
	if g.conn != nil {
		_, _ = g.conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock_all()`)
	}
}

// waitForMCPLockWait polls until a backend waits on a lock matching where, or
// fails when a watched call finished first.
func waitForMCPLockWait(t *testing.T, ctx context.Context, db *sql.DB, where string, done <-chan error) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity a WHERE a.pid <> pg_backend_pid() AND a.wait_event_type = 'Lock' AND `+where+`)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("finished before waiting (%s): %v", where, err)
		case <-ctx.Done():
			t.Fatalf("never waited (%s): %v", where, ctx.Err())
		case <-ticker.C:
		}
	}
}

func receiveMCP(t *testing.T, ctx context.Context, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

func mcpTokenInput(orgID, actorID int64) application.MCPServiceTokenInput {
	return application.MCPServiceTokenInput{OrganizationID: orgID, ActorID: actorID, Name: "laptop", Scopes: []string{insightsaccess.UsageRead}, Permissions: insightsaccess.ServicePermissions([]string{insightsaccess.UsageRead})}
}

// repeatableMCPStore opens a second store on the same schema whose
// connections default to REPEATABLE READ, so only an MCP transaction's own
// explicit READ COMMITTED keeps it on statement snapshots.
func repeatableMCPStore(t *testing.T, ctx context.Context, store *mcpSQLStore) (*postgres.Store, *application.MCPService) {
	t.Helper()
	parsed, err := url.Parse(store.dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("default_transaction_isolation", "repeatable read")
	parsed.RawQuery = query.Encode()
	repeatable, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: parsed.String(), Schema: store.schema, JWTSecret: "test-signing-secret", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repeatable.Close() })
	service, err := application.NewMCPService(repeatable, application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	return repeatable, service
}

// a disable that writes a personal organization's first settings
// row wins over a first token issuance waiting for the organization lock. The
// gate pauses the disable after its insert, still holding the lock; issuance
// queues behind it and, once the disable commits, must read the row it wrote.
// The same order also runs with a REPEATABLE READ database default,
// which only issuance's explicit READ COMMITTED survives.
func TestMCPDisableWinsBeforeFirstToken(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	if _, err := store.db.Exec(`CREATE FUNCTION mcp_test_disable_gate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NOT NEW.enabled THEN PERFORM pg_advisory_xact_lock(9311); END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER mcp_test_disable_gate AFTER INSERT ON mcp_organization_settings FOR EACH ROW EXECUTE FUNCTION mcp_test_disable_gate()`); err != nil {
		t.Fatal(err)
	}
	type mcpSwitch interface {
		SetMCPOrganizationSettings(context.Context, int64, int64, bool) (mcpgrant.OrganizationSettings, error)
	}
	for _, run := range []struct {
		name  string
		orgID int64
		open  func(context.Context) (mcpSwitch, *application.MCPService)
	}{
		{"read committed default", 931, func(context.Context) (mcpSwitch, *application.MCPService) { return store, service }},
		{"repeatable read default", 935, func(ctx context.Context) (mcpSwitch, *application.MCPService) {
			repeatable, repeatableService := repeatableMCPStore(t, ctx, store)
			return repeatable, repeatableService
		}},
	} {
		t.Run(run.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			owner := mcpOrganization(t, store, run.orgID, true, "disable-race-owner-"+strings.ReplaceAll(run.name, " ", "-"))
			switcher, issuer := run.open(ctx)
			gate := holdMCPGate(t, ctx, store.db, 9311)
			disabled := make(chan error, 1)
			go func() {
				_, err := switcher.SetMCPOrganizationSettings(ctx, owner.ID, run.orgID, false)
				disabled <- err
			}()
			waitForMCPLockWait(t, ctx, store.db, `a.wait_event = 'advisory'`, disabled)
			issued := make(chan error, 1)
			go func() { _, _, err := issuer.CreateServiceToken(ctx, mcpTokenInput(run.orgID, owner.ID)); issued <- err }()
			waitForMCPLockWait(t, ctx, store.db, `a.wait_event <> 'advisory' AND a.query LIKE '%UPDATE OF o%'`, issued)
			gate.release()
			if err := receiveMCP(t, ctx, disabled); err != nil {
				t.Fatalf("disable: %v", err)
			}
			if err := receiveMCP(t, ctx, issued); !errors.Is(err, mcpgrant.ErrDisabled) {
				t.Fatalf("issuance after disable: %v", err)
			}
			var tokens int
			var enabled bool
			if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mcp_service_tokens WHERE organization_id = $1), (SELECT enabled FROM mcp_organization_settings WHERE organization_id = $1)`, run.orgID).Scan(&tokens, &enabled); err != nil || tokens != 0 || enabled {
				t.Fatalf("tokens=%d enabled=%v err=%v", tokens, enabled, err)
			}
		})
	}
}

// The inverse order: a first issuance holds the organization lock
// and has written the default settings row; a disable on a REPEATABLE READ
// default connection queues on the organization. Once issuance commits, the
// disable must succeed and revoke the new token. Without the switch's
// explicit READ COMMITTED its snapshot predates the settings row and the
// token, and it fails with a serialization error (40001).
func TestMCPDisableAfterFirstIssueAtRepeatableReadDefault(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner := mcpOrganization(t, store, 934, true, "issue-then-disable-owner")
	if _, err := store.db.ExecContext(ctx, `CREATE FUNCTION mcp_test_token_gate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM pg_advisory_xact_lock(9341); RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER mcp_test_token_gate AFTER INSERT ON mcp_service_tokens FOR EACH ROW EXECUTE FUNCTION mcp_test_token_gate()`); err != nil {
		t.Fatal(err)
	}
	repeatable, _ := repeatableMCPStore(t, ctx, store)
	gate := holdMCPGate(t, ctx, store.db, 9341)
	issued := make(chan error, 1)
	go func() { _, _, err := service.CreateServiceToken(ctx, mcpTokenInput(934, owner.ID)); issued <- err }()
	waitForMCPLockWait(t, ctx, store.db, `a.wait_event = 'advisory'`, issued)
	disabled := make(chan error, 1)
	go func() { _, err := repeatable.SetMCPOrganizationSettings(ctx, owner.ID, 934, false); disabled <- err }()
	waitForMCPLockWait(t, ctx, store.db, `a.wait_event <> 'advisory' AND a.query LIKE '%FOR UPDATE OF o%'`, disabled)
	gate.release()
	if err := receiveMCP(t, ctx, issued); err != nil {
		t.Fatalf("first issuance: %v", err)
	}
	if err := receiveMCP(t, ctx, disabled); err != nil {
		t.Fatalf("disable after first issuance: %v", err)
	}
	var tokens, live int
	var enabled bool
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mcp_service_tokens WHERE organization_id = 934), (SELECT count(*) FROM mcp_service_tokens WHERE organization_id = 934 AND revoked_at IS NULL), (SELECT enabled FROM mcp_organization_settings WHERE organization_id = 934)`).Scan(&tokens, &live, &enabled); err != nil || tokens != 1 || live != 0 || enabled {
		t.Fatalf("tokens=%d live=%d enabled=%v err=%v", tokens, live, enabled, err)
	}
}

// the first token and another setting's first settings row (identity
// domains or the legacy email actor) do not deadlock. The gate pauses
// issuance just before its settings insert, holding the organization lock;
// the settings save runs then, and both must succeed.
func TestMCPFirstTokenAndFirstSettingsRowDoNotDeadlock(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	if _, err := store.db.Exec(`CREATE FUNCTION mcp_test_issue_gate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.identity_domains = '[]'::jsonb AND NOT NEW.legacy_email_actor THEN PERFORM pg_advisory_xact_lock(9321); END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER mcp_test_issue_gate BEFORE INSERT ON mcp_organization_settings FOR EACH ROW EXECUTE FUNCTION mcp_test_issue_gate()`); err != nil {
		t.Fatal(err)
	}
	for orgID, save := range map[int64]func(context.Context, int64) error{
		932: func(ctx context.Context, userID int64) error {
			_, err := store.SetMCPIdentityDomains(ctx, userID, 932, []string{"example.org"})
			return err
		},
		933: func(ctx context.Context, userID int64) error {
			_, err := store.SetMCPLegacyEmailActor(ctx, userID, 933, true)
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		owner := mcpOrganization(t, store, orgID, true, "first-row-owner-"+strings.Repeat("x", int(orgID-931)))
		gate := holdMCPGate(t, ctx, store.db, 9321)
		issued := make(chan error, 1)
		go func() { _, _, err := service.CreateServiceToken(ctx, mcpTokenInput(orgID, owner.ID)); issued <- err }()
		waitForMCPLockWait(t, ctx, store.db, `a.wait_event = 'advisory'`, issued)
		saved := make(chan error, 1)
		go func() { saved <- save(ctx, owner.ID) }()
		// The save either completes or queues behind issuance; then let
		// issuance insert.
		var saveErr error
		savedEarly := false
		ticker := time.NewTicker(5 * time.Millisecond)
		for wait := true; wait; {
			select {
			case saveErr = <-saved:
				savedEarly, wait = true, false
			case <-ticker.C:
				var blocked bool
				if err := store.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND wait_event_type = 'Lock' AND wait_event <> 'advisory')`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				wait = !blocked
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		ticker.Stop()
		gate.release()
		if !savedEarly {
			saveErr = receiveMCP(t, ctx, saved)
		}
		if saveErr != nil {
			t.Fatalf("organization %d settings save: %v", orgID, saveErr)
		}
		if err := receiveMCP(t, ctx, issued); err != nil {
			t.Fatalf("organization %d first token: %v", orgID, err)
		}
		var enabled bool
		var principal sql.NullInt64
		var domains string
		var legacy bool
		if err := store.db.QueryRowContext(ctx, `SELECT enabled, principal_user_id, identity_domains::text, legacy_email_actor FROM mcp_organization_settings WHERE organization_id = $1`, orgID).Scan(&enabled, &principal, &domains, &legacy); err != nil {
			t.Fatal(err)
		}
		if !enabled || !principal.Valid || (orgID == 932 && domains != `["example.org"]`) || (orgID == 933 && !legacy) {
			t.Fatalf("organization %d settings enabled=%v principal=%v domains=%s legacy=%v", orgID, enabled, principal, domains, legacy)
		}
		gate.release()
		cancel()
	}
}

// the 25-connection cap holds when the database default isolation
// is REPEATABLE READ. Two approvals queue on the owner lock at 24 grants;
// exactly one succeeds.
func TestMCPConnectionCapAtRepeatableReadDefault(t *testing.T) {
	store, service, user, request, _ := mcpTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for range mcpgrant.MaxActiveConnections - 1 {
		if _, err := service.Authorize(ctx, user.ID, request); err != nil {
			t.Fatal(err)
		}
	}
	_, repeatableService := repeatableMCPStore(t, ctx, store)
	owner, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Rollback() }()
	// Approval locks the organization first (then the user).
	if _, err := owner.ExecContext(ctx, `SELECT id FROM organizations WHERE id = $1 FOR UPDATE`, request.OrganizationID); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := repeatableService.Authorize(ctx, user.ID, request); results <- err }()
	}
	for {
		var waiting int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE OF o%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case err := <-results:
			t.Fatalf("approval did not queue on the owner lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	var limited int
	for range 2 {
		if err := receiveMCP(t, ctx, results); errors.Is(err, mcpgrant.ErrConnectionLimit) {
			limited++
		} else if err != nil {
			t.Fatalf("approval: %v", err)
		}
	}
	var grants int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM mcp_read_grants WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL`, user.ID, request.OrganizationID).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if grants != mcpgrant.MaxActiveConnections || limited != 1 {
		t.Fatalf("grants=%d limited=%d", grants, limited)
	}
}

// one cleanup tick removes more expired registrations than one
// tick's admission (600 a minute per process), of both kinds, and keeps live
// ones; its work is bounded, so a larger backlog drains over later ticks.
func TestMCPCleanupKeepsUpWithAdmittedRegistrations(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx := context.Background()
	insert := func(from, to int, created, used string) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `INSERT INTO mcp_clients (id, name, redirect_uris, created_at, last_used_at)
 SELECT 'tmcp_client_' || substr(md5(i::text) || md5(i::text), 1, 22), 'client', '["http://127.0.0.1/cb"]', now() - `+created+`, `+used+`
 FROM generate_series($1::int, $2::int) AS i`, from, to); err != nil {
			t.Fatal(err)
		}
	}
	count := func(where string) int {
		t.Helper()
		var n int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM mcp_clients WHERE `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	insert(1, 700, "interval '2 days'", "NULL")                             // never used
	insert(701, 1400, "interval '200 days'", "now() - interval '100 days'") // unused for 90 days
	insert(1401, 1450, "interval '2 hours'", "NULL")                        // young
	insert(1451, 1500, "interval '200 days'", "now() - interval '1 day'")   // in use
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if left, kept := count(`true`), count(`(last_used_at IS NULL AND created_at > now() - interval '1 day') OR last_used_at > now() - interval '90 days'`); left != 100 || kept != 100 {
		t.Fatalf("after one tick: %d clients, %d live", left, kept)
	}
	// Bounded: a backlog beyond one tick's budget (10,000 per kind) drains
	// over the next tick.
	insert(2001, 12250, "interval '2 days'", "NULL")
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if left := count(`last_used_at IS NULL AND created_at < now() - interval '1 day'`); left != 250 {
		t.Fatalf("budgeted tick left %d expired", left)
	}
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if left := count(`true`); left != 100 {
		t.Fatalf("backlog not drained: %d", left)
	}
}

// uses touch a client out of order. A newer use holds the row
// (paused by a gate) while an older one queues behind it; the older use must
// not move last_used_at back.
func TestMCPClientTouchKeepsTheLatestUse(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	registration, err := service.Register(ctx, application.MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	newer := time.Date(2030, 1, 2, 0, 0, 0, 0, time.UTC)
	older := newer.Add(-time.Hour)
	if _, err := store.db.ExecContext(ctx, `CREATE FUNCTION mcp_test_touch_gate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.last_used_at = '2030-01-02T00:00:00Z'::timestamptz THEN PERFORM pg_advisory_xact_lock(9341); END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER mcp_test_touch_gate BEFORE UPDATE ON mcp_clients FOR EACH ROW EXECUTE FUNCTION mcp_test_touch_gate()`); err != nil {
		t.Fatal(err)
	}
	gate := holdMCPGate(t, ctx, store.db, 9341)
	first := make(chan error, 1)
	go func() { _, err := store.TouchMCPClient(ctx, registration.ClientID, newer); first <- err }()
	waitForMCPLockWait(t, ctx, store.db, `a.wait_event = 'advisory'`, first)
	second := make(chan error, 1)
	go func() { _, err := store.TouchMCPClient(ctx, registration.ClientID, older); second <- err }()
	waitForMCPLockWait(t, ctx, store.db, `a.wait_event <> 'advisory' AND a.query LIKE '%UPDATE mcp_clients%'`, second)
	gate.release()
	if err := receiveMCP(t, ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := receiveMCP(t, ctx, second); err != nil {
		t.Fatal(err)
	}
	client, err := store.MCPClient(ctx, registration.ClientID)
	if err != nil || client.LastUsedAt == nil || !client.LastUsedAt.Equal(newer) {
		t.Fatalf("last use moved back: %+v %v", client.LastUsedAt, err)
	}
}

// cleanupBeforeTouch is a store whose CreateMCPGrant first lets normal
// cleanup remove the client: approval paused between its client lookup and
// the grant transaction that records the use.
type cleanupBeforeTouch struct {
	*mcpSQLStore
	t *testing.T
}

func (s cleanupBeforeTouch) CreateMCPGrant(ctx context.Context, grant mcpgrant.Grant) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE mcp_clients SET created_at = now() - interval '2 days' WHERE id = $1 AND last_used_at IS NULL`, grant.ClientID); err != nil {
		s.t.Fatal(err)
	}
	if err := s.CleanupMCPGrants(ctx, time.Now().UTC()); err != nil {
		s.t.Fatal(err)
	}
	return s.mcpSQLStore.CreateMCPGrant(ctx, grant)
}

// a client cleaned up after approval looked it up gets no grant.
func TestMCPApprovalRefusedWhenCleanupRemovesTheClient(t *testing.T) {
	store, _, user, request, _ := mcpTestService(t)
	ctx := context.Background()
	service, err := application.NewMCPService(cleanupBeforeTouch{mcpSQLStore: store, t: t}, application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	registration, err := service.Register(ctx, application.MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	request.ClientID, request.RedirectURI = registration.ClientID, "http://127.0.0.1:4242/cb"
	if err := service.ValidateAuthorization(ctx, request); err != nil {
		t.Fatalf("lookup before cleanup: %v", err)
	}
	if _, err := service.Authorize(ctx, user.ID, request); !errors.Is(err, mcpgrant.ErrInvalidClient) {
		t.Fatalf("approval of a removed client: %v", err)
	}
	var grants, clients int
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mcp_read_grants WHERE client_id = $1), (SELECT count(*) FROM mcp_clients WHERE id = $1)`, registration.ClientID).Scan(&grants, &clients); err != nil || grants != 0 || clients != 0 {
		t.Fatalf("grants=%d clients=%d err=%v", grants, clients, err)
	}
}

// A refused approval records no use, so the registration
// keeps the one-day unused retention; a granted one records it with the grant.
func TestMCPRefusedApprovalDoesNotRecordClientUse(t *testing.T) {
	store, service, user, request, _ := mcpTestService(t)
	ctx := context.Background()
	registration, err := service.Register(ctx, application.MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	request.ClientID, request.RedirectURI = registration.ClientID, "http://127.0.0.1:4242/cb"
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, request.OrganizationID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authorize(ctx, user.ID, request); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("approval with MCP off: %v", err)
	}
	if client, err := store.MCPClient(ctx, registration.ClientID); err != nil || client.LastUsedAt != nil {
		t.Fatalf("refused approval recorded a use: %+v %v", client.LastUsedAt, err)
	}
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, request.OrganizationID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authorize(ctx, user.ID, request); err != nil {
		t.Fatalf("approval: %v", err)
	}
	if client, err := store.MCPClient(ctx, registration.ClientID); err != nil || client.LastUsedAt == nil {
		t.Fatalf("approval did not record a use: %+v %v", client, err)
	}
}

// Token issuance and the MCP switch lock the organization
// and then take a key-share lock on a user (the updated_by / created_by
// foreign key). Approval locks the organization first and the user only FOR
// NO KEY UPDATE, so a writer holding the organization lock can still take
// that key-share lock while approval waits: no deadlock.
func TestMCPApprovalLockOrderMatchesTokenIssuance(t *testing.T) {
	store, service, user, request, _ := mcpTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	writer, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout = '3s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, `SELECT id FROM organizations WHERE id = $1 FOR NO KEY UPDATE`, request.OrganizationID); err != nil {
		t.Fatal(err)
	}
	approved := make(chan error, 1)
	go func() { _, err := service.Authorize(ctx, user.ID, request); approved <- err }()
	waitForMCPLockWait(t, ctx, store.db, `a.query LIKE '%FROM organizations o%'`, approved)
	// What an insert naming the user through a foreign key takes.
	if _, err := writer.ExecContext(ctx, `SELECT id FROM users WHERE id = $1 FOR KEY SHARE`, user.ID); err != nil {
		t.Fatalf("writer blocked by approval's user lock: %v", err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := receiveMCP(t, ctx, approved); err != nil {
		t.Fatalf("approval: %v", err)
	}
}
