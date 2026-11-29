package postgres

import (
	"context"
	"testing"
	"time"

	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/identity"
)

// The feed is a no-loss invalidation stream, NOT chronological state deltas.
// An earlier allocated xid can mutate a row after a newer transaction. The
// notifications arrive in xid order; consumers must refresh current authority
// rather than replay a late user.restored notification as a permission grant.
func TestIdentityFeedInvalidationsRequireAuthoritativeSnapshot(t *testing.T) {
	store := openTestStore(t)
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	org := seedOrg(t, store, "review-order", false)
	user := verifiedHuman(t, store, "review-order-user", "order@example.test")
	seedMembership(t, store, org, user, "active")
	if _, err := store.SetUserDisabled(c, user, true); err != nil {
		t.Fatal(err)
	}
	_, start := readAll(t, store, org, appaccess.Cursor{})
	older, err := store.db.BeginTx(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = older.Rollback() }()
	// Allocate T1's xid without locking the user being changed by T2.
	var xid string
	if err := older.QueryRowContext(c, "SELECT pg_current_xact_id()::text").Scan(&xid); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetUserDisabled(c, user, false); err != nil {
		t.Fatal(err)
	}
	if events, next := readAll(t, store, org, start); len(events) != 0 || next != start {
		t.Fatalf("horizon passed unfinished older transaction: events=%v cursor=%v", events, next)
	}
	if _, err := older.ExecContext(c, "UPDATE users SET disabled_at = now() WHERE id = $1", user); err != nil {
		t.Fatal(err)
	}
	if err := older.Commit(); err != nil {
		t.Fatal(err)
	}
	var suspended bool
	if err := store.db.QueryRowContext(c, "SELECT disabled_at IS NOT NULL FROM users WHERE id = $1", user).Scan(&suspended); err != nil {
		t.Fatal(err)
	}
	if !suspended {
		t.Fatal("fixture did not finish suspended")
	}
	events, _ := readAll(t, store, org, start)
	if len(events) != 2 {
		t.Fatalf("wanted two lifecycle events, got %+v", events)
	}
	if events[0].Kind != "user.suspended" || events[1].Kind != "user.restored" {
		t.Fatalf("expected inverse mutation order for older xid %s: %v", xid, eventKinds(events))
	}
	// Pagination must retain both committed notifications, including the later
	// mutation by the older xid; sorting by event id alone loses this property.
	first, next, err := store.ListEvents(c, org, "org", start, 1)
	if err != nil || len(first) != 1 || first[0].ID != events[0].ID {
		t.Fatalf("first invalidation: %v, %v", first, err)
	}
	second, _, err := store.ListEvents(c, org, "org", next, 1)
	if err != nil || len(second) != 1 || second[0].ID != events[1].ID {
		t.Fatalf("second invalidation lost: %v, %v", second, err)
	}
	members, err := store.ListMembers(c, org, 0, 100)
	if err != nil || len(members) != 1 || members[0].AccountState != "suspended" {
		t.Fatalf("authoritative snapshot must deny despite last restore notification: %v, %v", members, err)
	}
}

// Both requests initially see an eligible legacy binding. The second waiter
// must recheck the target after the first one binds it to the current issuer.
func TestReviewConcurrentRebindCannotReplaceCurrentSubject(t *testing.T) {
	store := openTestStore(t)
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store.SetRebindIssuers([]string{"jan_legacy"})
	original, err := store.UpsertUser(c, identity.ExternalIdentity{
		Provider: "keycloak", Issuer: "jan_legacy", Subject: "review-old", Email: "rebind@example.test", EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := store.db.BeginTx(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(c, "SELECT id FROM users WHERE id = $1 FOR UPDATE", original.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		user identity.User
		err  error
	}
	results := make(chan result, 2)
	for _, subject := range []string{"review-current-a", "review-current-b"} {
		go func(sub string) {
			user, err := store.UpsertUser(c, identity.ExternalIdentity{
				Provider: "keycloak", Issuer: "https://issuer.example.test/current", Subject: sub, Email: "rebind@example.test", EmailVerified: true,
			})
			results <- result{user: user, err: err}
		}(subject)
	}
	// Observe both UPDATE statements actually waiting on this schema's users
	// relation; a fixed sleep would not prove they shared the old snapshot.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting int
		err := store.db.QueryRowContext(c, `SELECT count(*) FROM pg_stat_activity a WHERE a.wait_event_type = 'Lock' AND a.query LIKE '%UPDATE users u SET%' AND EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = a.pid AND l.relation = 'users'::regclass)`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case <-c.Done():
			t.Fatalf("both rebinds did not block: %v", c.Err())
		case <-ticker.C:
		}
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	claimed := 0
	winner := ""
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("rebind failed: %v", r.err)
			}
			t.Logf("subject %s received account %d", r.user.Subject, r.user.ID)
			if r.user.ID == original.ID {
				winner = r.user.Subject
				claimed++
			}
		case <-c.Done():
			t.Fatal(c.Err())
		}
	}
	if claimed != 1 {
		t.Fatalf("%d distinct current subjects claimed legacy account %d; want exactly one", claimed, original.ID)
	}
	var bound string
	if err := store.db.QueryRowContext(c, "SELECT subject FROM users WHERE id = $1", original.ID).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	if bound != winner {
		t.Fatalf("legacy account rebound to %q after winner %q", bound, winner)
	}
}

func TestReviewMissingAndDeletedAccountsFailClosed(t *testing.T) {
	store := openTestStore(t)
	user := verifiedHuman(t, store, "deleted-gate", "deleted-gate@example.test")
	if _, err := store.db.ExecContext(ctx(), "UPDATE users SET deleted_at = now() WHERE id = $1", user); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{0, -1, user, user + 1000000} {
		if disabled, err := store.userDisabledByID(ctx(), id); err != nil || !disabled {
			t.Errorf("unusable user %d: disabled=%v err=%v", id, disabled, err)
		}
	}
}
