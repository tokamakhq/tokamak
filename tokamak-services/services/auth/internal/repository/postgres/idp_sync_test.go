package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/idpsync"
)

const kcIssuer = "https://kc.example/realms/tokamak"

func seedIssuedUser(t *testing.T, store *Store, issuer, subject, email string) int64 {
	t.Helper()
	u, err := store.UpsertUser(context.Background(), identity.ExternalIdentity{
		Provider: "keycloak", Issuer: issuer, Subject: subject, Email: email, EmailVerified: true, Name: subject,
	})
	if err != nil {
		t.Fatalf("seed %s: %v", subject, err)
	}
	return u.ID
}

func userSuspension(t *testing.T, store *Store, id int64) (bool, string) {
	t.Helper()
	var disabled bool
	var source sql.NullString
	if err := store.db.QueryRow(`SELECT disabled_at IS NOT NULL, disabled_source FROM users WHERE id = $1`, id).Scan(&disabled, &source); err != nil {
		t.Fatal(err)
	}
	return disabled, source.String
}

func candidateIDs(t *testing.T, store *Store, after int64, limit int) []int64 {
	t.Helper()
	cs, err := store.ListIdPSyncCandidates(context.Background(), kcIssuer, after, limit)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, len(cs))
	for _, c := range cs {
		ids = append(ids, c.UserID)
	}
	return ids
}

func TestIdPSyncStoreLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	active := seedIssuedUser(t, store, kcIssuer, "kc-active", "active@example.test")
	adminHeld := seedIssuedUser(t, store, kcIssuer, "kc-admin", "admin-held@example.test")
	other := seedIssuedUser(t, store, "https://accounts.google.com", "g-1", "google@example.test")
	gone := seedIssuedUser(t, store, kcIssuer, "kc-gone", "gone@example.test")
	if _, err := store.db.Exec(`UPDATE users SET deleted_at = now() WHERE id = $1`, gone); err != nil {
		t.Fatal(err)
	}
	if found, err := store.SetUserDisabled(ctx, adminHeld, true); err != nil || !found {
		t.Fatalf("admin suspend: %v %v", found, err)
	}
	if d, src := userSuspension(t, store, adminHeld); !d || src != idpsync.SourceAdmin {
		t.Fatalf("an operator suspension records its source: %v %q", d, src)
	}

	// Candidates: the issuer's live humans that are active or sync-held.
	if got := candidateIDs(t, store, 0, 10); len(got) != 1 || got[0] != active {
		t.Fatalf("candidates: %v (other issuer %d, admin-held %d, deleted %d must be absent)", got, other, adminHeld, gone)
	}

	// A live refresh token, to prove suspension ends sessions.
	if _, err := store.db.Exec(`INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, 'rt-active', now() + interval '1 day')`, active); err != nil {
		t.Fatal(err)
	}

	release, ok, err := store.AcquireIdPSyncLock(ctx)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	if _, again, err := store.AcquireIdPSyncLock(ctx); err != nil || again {
		t.Fatalf("a second holder must be refused: %v %v", again, err)
	}
	runID, err := store.StartIdPSyncRun(ctx, idpsync.TriggerSchedule, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	cand := idpsync.Candidate{UserID: active, Subject: "kc-active"}
	suspend := idpsync.Change{Candidate: cand, Action: idpsync.ActionSuspend, State: idpsync.AccountDisabled}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, suspend); err != nil || !applied {
		t.Fatalf("suspend: %v %v", applied, err)
	}
	if d, src := userSuspension(t, store, active); !d || src != idpsync.SourceIdPSync {
		t.Fatalf("sync suspension: %v %q", d, src)
	}
	var liveTokens int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, active).Scan(&liveTokens); err != nil || liveTokens != 0 {
		t.Fatalf("suspension must revoke refresh tokens: %d %v", liveTokens, err)
	}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, suspend); err != nil || applied {
		t.Fatalf("suspending twice is a no-op: %v %v", applied, err)
	}
	// Still a candidate (sync-held), flagged as such.
	cs, err := store.ListIdPSyncCandidates(ctx, kcIssuer, 0, 10)
	if err != nil || len(cs) != 1 || !cs[0].IdPSuspended {
		t.Fatalf("a sync-held user stays a candidate: %+v %v", cs, err)
	}

	// The audit row names the system actor and the run.
	var action, actorKind, reason, requestID string
	if err := store.db.QueryRow(`SELECT action, actor_kind, reason, request_id FROM rbac_audit_log WHERE target_kind = 'user' AND target_id = $1 ORDER BY id DESC LIMIT 1`, active).
		Scan(&action, &actorKind, &reason, &requestID); err != nil {
		t.Fatal(err)
	}
	if action != "user.idp_suspended" || actorKind != "system" || reason != "directory account disabled" || requestID == "" {
		t.Fatalf("audit: %s %s %s %s", action, actorKind, reason, requestID)
	}

	// Restoring an operator-held user is refused by the store itself.
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, idpsync.Change{
		Candidate: idpsync.Candidate{UserID: adminHeld, Subject: "kc-admin", IdPSuspended: true}, Action: idpsync.ActionRestore, State: idpsync.AccountEnabled,
	}); err != nil || applied {
		t.Fatalf("the store must never lift an operator suspension: %v %v", applied, err)
	}
	if d, _ := userSuspension(t, store, adminHeld); !d {
		t.Fatal("operator suspension cleared")
	}

	// An operator who suspends a sync-held user takes it over.
	if _, err := store.SetUserDisabled(ctx, active, true); err != nil {
		t.Fatal(err)
	}
	if d, src := userSuspension(t, store, active); !d || src != idpsync.SourceAdmin {
		t.Fatalf("operator takeover: %v %q", d, src)
	}
	restore := idpsync.Change{Candidate: idpsync.Candidate{UserID: active, Subject: "kc-active", IdPSuspended: true}, Action: idpsync.ActionRestore, State: idpsync.AccountEnabled}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, restore); err != nil || applied {
		t.Fatalf("a taken-over suspension is not the sync's to lift: %v %v", applied, err)
	}

	// Operator re-activates, sync suspends again, directory comes back:
	// the sync lifts its own suspension.
	if _, err := store.SetUserDisabled(ctx, active, false); err != nil {
		t.Fatal(err)
	}
	if d, src := userSuspension(t, store, active); d || src != "" {
		t.Fatalf("re-activation clears the source: %v %q", d, src)
	}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, suspend); err != nil || !applied {
		t.Fatalf("re-suspend: %v %v", applied, err)
	}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, restore); err != nil || !applied {
		t.Fatalf("restore: %v %v", applied, err)
	}
	if d, src := userSuspension(t, store, active); d || src != "" {
		t.Fatalf("restored: %v %q", d, src)
	}

	// A change aimed at the wrong issuer never lands.
	wrong := idpsync.Change{Candidate: idpsync.Candidate{UserID: other, Subject: "g-1"}, Action: idpsync.ActionSuspend, State: idpsync.AccountMissing}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, wrong); err != nil || applied {
		t.Fatalf("other issuer: %v %v", applied, err)
	}

	// Status reads.
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, runID, suspend); err != nil || !applied {
		t.Fatalf("suspend for status: %v %v", applied, err)
	}
	if err := store.FinishIdPSyncRun(ctx, idpsync.Report{RunID: runID, FinishedAt: time.Now(), Outcome: idpsync.OutcomeCompleted, Checked: 1, Suspended: 1}); err != nil {
		t.Fatal(err)
	}
	runs, err := store.RecentIdPSyncRuns(ctx, 5)
	if err != nil || len(runs) != 1 || runs[0].Outcome != "completed" || runs[0].FinishedAt == nil || runs[0].Suspended != 1 {
		t.Fatalf("runs: %+v %v", runs, err)
	}
	users, total, err := store.IdPSuspendedUsers(ctx, 10)
	if err != nil || total != 1 || len(users) != 1 || users[0].ID != active || users[0].Email != "active@example.test" {
		t.Fatalf("suspended users: %+v %d %v", users, total, err)
	}

	release()
	release2, ok, err := store.AcquireIdPSyncLock(ctx)
	if err != nil || !ok {
		t.Fatalf("the lock is free after release: %v %v", ok, err)
	}
	release2()
}

func TestIdPSyncSuspensionRefusesCredentials(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	id := seedIssuedUser(t, store, kcIssuer, "kc-key", "key@example.test")
	seedAPIKey(t, store, id, "sk_test_idpsync_secret")
	if _, ok, err := store.ValidateAPIKey(ctx, "sk_test_idpsync_secret"); !ok || err != nil {
		t.Fatalf("live key: %v %v", ok, err)
	}
	change := idpsync.Change{Candidate: idpsync.Candidate{UserID: id, Subject: "kc-key"}, Action: idpsync.ActionSuspend, State: idpsync.AccountDisabled}
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, 1, change); err != nil || !applied {
		t.Fatalf("suspend: %v %v", applied, err)
	}
	if _, ok, _ := store.ValidateAPIKey(ctx, "sk_test_idpsync_secret"); ok {
		t.Fatal("a directory-suspended user's API key must be refused")
	}
	change.Action, change.State, change.Candidate.IdPSuspended = idpsync.ActionRestore, idpsync.AccountEnabled, true
	if applied, err := store.ApplyIdPSyncChange(ctx, kcIssuer, 1, change); err != nil || !applied {
		t.Fatalf("restore: %v %v", applied, err)
	}
	if _, ok, err := store.ValidateAPIKey(ctx, "sk_test_idpsync_secret"); !ok || err != nil {
		t.Fatalf("re-enabling restores the key without re-issuing it: %v %v", ok, err)
	}
}

func TestIdPSyncRunsArePruned(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	if _, err := store.db.Exec(`INSERT INTO idp_sync_runs (trigger, started_at, outcome) SELECT 'schedule', now(), 'completed' FROM generate_series(1, $1)`, idpSyncRunRetention+5); err != nil {
		t.Fatal(err)
	}
	id, err := store.StartIdPSyncRun(ctx, idpsync.TriggerManual, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishIdPSyncRun(ctx, idpsync.Report{RunID: id, FinishedAt: time.Now(), Outcome: idpsync.OutcomeGuardTripped}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM idp_sync_runs`).Scan(&n); err != nil || n != idpSyncRunRetention {
		t.Fatalf("retained %d runs: %v", n, err)
	}
	if _, err := store.db.Exec(`UPDATE idp_sync_runs SET outcome = 'bogus' WHERE id = $1`, id); err == nil {
		t.Fatal("outcome is constrained")
	}
	uid := seedIssuedUser(t, store, kcIssuer, "kc-check", "check@example.test")
	if _, err := store.db.Exec(`UPDATE users SET disabled_at = now(), disabled_source = 'whoever' WHERE id = $1`, uid); err == nil {
		t.Fatal("disabled_source is constrained")
	}
}
