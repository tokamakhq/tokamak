package authsyncoutboxrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// openTestRepo provisions a throwaway schema on the Postgres referenced by
// TOKAMAK_CORE_TEST_DB_DSN, AutoMigrates the outbox table into it and returns a
// repository bound to it. The schema is dropped on cleanup, so parallel
// packages and repeated runs never collide. Tests calling this are SKIPPED when
// the env var is unset — plain `go test ./...` needs no infrastructure.
//
// This mirrors the auth side's TOKAMAK_AUTH_TEST_DB_DSN harness deliberately
// rather than inventing a second convention.
//
// Why a real database at all: SyncStateFor is a window function over the outbox
// history, and the thing under test is the SQL, not the Go around it. A mock
// asserting on a generated query string would pass for a query that returns the
// wrong answer, which is exactly the defect this test exists to catch.
func openTestRepo(t *testing.T) *PostgresRepository {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed outbox test")
	}

	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := "core_test_" + hex.EncodeToString(raw)

	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	if err := admin.Exec(fmt.Sprintf(`CREATE SCHEMA %q`, schema)).Error; err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		if err := admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)).Error; err != nil {
			t.Logf("cleanup: drop schema %s: %v", schema, err)
		}
		if sqlDB, err := admin.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	// search_path travels in the DSN rather than as a `SET` statement: the pool
	// opens connections lazily, and a SET only binds the one session that ran it.
	//
	// Both DSN spellings pgx accepts are handled. A URL takes a query parameter;
	// a keyword/value DSN (`host=… dbname=…`) takes a space-separated key, and
	// appending `?search_path=` to one of those would produce a DSN that is not
	// merely wrong but silently parsed as part of the previous value.
	db, err := gorm.Open(postgres.Open(withSearchPath(dsn, schema)), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open scoped connection: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&dbschema.AuthSyncOutbox{}); err != nil {
		t.Fatalf("automigrate auth_sync_outbox into %s: %v", schema, err)
	}
	return NewPostgresRepository(transaction.NewDatabase(db))
}

// withSearchPath pins the schema in the DSN, for either spelling pgx accepts.
func withSearchPath(dsn, schema string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "search_path=" + schema
	}
	return strings.TrimSpace(dsn) + " search_path=" + schema
}

func mustEnqueue(t *testing.T, r *PostgresRepository, kind authsync.EventKind, payload any) uint {
	t.Helper()
	ctx := context.Background()
	if err := r.Enqueue(ctx, kind, payload); err != nil {
		t.Fatalf("enqueue %s: %v", kind, err)
	}
	var id uint
	if err := r.getDB(ctx).
		Model(&dbschema.AuthSyncOutbox{}).
		Select("id").
		Order("id DESC").
		Limit(1).
		Scan(&id).Error; err != nil {
		t.Fatalf("read back enqueued id: %v", err)
	}
	return id
}

func syncState(t *testing.T, r *PostgresRepository, orgID uint) (pending, rejected bool) {
	t.Helper()
	pending, rejected, err := r.SyncStateFor(context.Background(), orgID)
	if err != nil {
		t.Fatalf("SyncStateFor(%d): %v", orgID, err)
	}
	return pending, rejected
}

// TestSyncStateForClearsRejectionAfterACorrectiveEvent is the PP-6 oracle.
//
// The defect: `rejected` aggregated EVERY historical identity row for the org,
// so one permanently-refused event made it true forever. Driver.
// handleProvisionedCore turns `rejected` into FAILED(auth_permanent), which means
// an operator who fixes the cause and retries the intent (PP-6) gets the same
// failure on every subsequent cycle, from a row that no longer describes
// reality. The org became permanently un-advanceable.
//
// The oracle is exactly that sequence: a rejected row, then a successful
// corrective event for the same org and kind, leaves the org ADVANCEABLE.
//
// "Advanceable" here means precisely what this probe decides — no undelivered
// row and no CURRENT refusal — and not that auth's rows carry the expected
// public_id, slug, owner user and owner role. SyncStateFor is a DELIVERY probe
// and says so; the content read-back is auth's own, on the activation path.
func TestSyncStateForClearsRejectionAfterACorrectiveEvent(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const orgID uint = 4242

	// Nothing enqueued at all: neither pending nor rejected.
	if pending, rejected := syncState(t, r, orgID); pending || rejected {
		t.Fatalf("empty outbox = (pending=%v rejected=%v), want (false false)", pending, rejected)
	}

	orgRow := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{
		ID: orgID, PublicID: "org_0000000000004242", Slug: "personal-abc", Name: "Personal",
	})
	memberRow := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{
		OrgID: orgID, UserID: 7, Role: "owner",
	})
	if pending, rejected := syncState(t, r, orgID); !pending || rejected {
		t.Fatalf("freshly enqueued = (pending=%v rejected=%v), want (true false)", pending, rejected)
	}

	// Auth permanently refuses the org identity; the membership lands cleanly.
	if err := r.MarkDispatched(ctx, orgRow, "409 owner_floor"); err != nil {
		t.Fatalf("mark rejected: %v", err)
	}
	if err := r.MarkDispatched(ctx, memberRow, ""); err != nil {
		t.Fatalf("mark dispatched: %v", err)
	}
	pending, rejected := syncState(t, r, orgID)
	if pending {
		t.Errorf("pending = true, want false (both rows are dispatched)")
	}
	if !rejected {
		t.Fatalf("rejected = false, want true — the latest org.upsert IS refused and the driver must still block")
	}

	// PP-6: the operator fixes the cause and the corrective event succeeds.
	corrective := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{
		ID: orgID, PublicID: "org_0000000000004242", Slug: "personal-abc", Name: "Personal",
	})
	if err := r.MarkDispatched(ctx, corrective, ""); err != nil {
		t.Fatalf("mark corrective dispatched: %v", err)
	}

	// THE ORACLE.
	pending, rejected = syncState(t, r, orgID)
	if pending {
		t.Errorf("pending = true, want false")
	}
	if rejected {
		t.Errorf("rejected = true after a successful corrective event; the org is permanently un-advanceable and PP-6's operator retry can never succeed")
	}
}

// TestSyncStateForStillBlocksAGenuinelyRejectedOrg is the other half, and the
// one a careless narrowing breaks: the scoping must not turn into "any success
// anywhere clears everything".
//
// Two kinds carry the org's identity and they say different things. A corrective
// org.upsert must NOT mask a still-refused org.member.upsert — an org auth has
// accepted but whose OWNER GRANT it refused is precisely the half-materialized
// state PP-3's read-back exists to catch, and advancing it would activate a key
// whose payer has no owner on the auth side (an R8 owner-floor violation
// wearing a passed read-back).
func TestSyncStateForStillBlocksAGenuinelyRejectedOrg(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const orgID uint = 909

	orgRow := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	memberRow := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: 7, Role: "owner"})
	if err := r.MarkDispatched(ctx, orgRow, ""); err != nil {
		t.Fatalf("mark org dispatched: %v", err)
	}
	if err := r.MarkDispatched(ctx, memberRow, "422 unknown_user"); err != nil {
		t.Fatalf("mark member rejected: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); !rejected {
		t.Fatal("rejected = false, want true (the owner grant is refused)")
	}

	// A LATER, successful org.upsert. Newer than the refused membership row, so
	// a "newest row overall" scoping would clear the rejection — wrongly.
	later := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	if err := r.MarkDispatched(ctx, later, ""); err != nil {
		t.Fatalf("mark later org dispatched: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); !rejected {
		t.Error("rejected = false; a corrective org.upsert masked a still-refused org.member.upsert, so the driver would advance an org whose owner grant auth never accepted")
	}

	// Correcting the membership itself is what clears it.
	fixed := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: 7, Role: "owner"})
	if err := r.MarkDispatched(ctx, fixed, ""); err != nil {
		t.Fatalf("mark membership fix dispatched: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); rejected {
		t.Error("rejected = true after both kinds' latest rows succeeded")
	}
}

// TestSyncStateForKeepsPendingUnscopedAndIgnoresOtherOrgs pins the two
// properties the narrowing deliberately did NOT change.
//
// `pending` stays "ANY undispatched identity row", not "the latest one". Scoping
// it would let an older undelivered row hide behind a newer delivered one, and
// the safe direction for pending is to over-report: it only holds the intent at
// PROVISIONED_CORE for another cycle.
//
// A row awaiting a RETRY is pending, not rejected: MarkRetry writes last_error
// while leaving dispatched_at NULL, and reading that as a permanent refusal
// would fail an intent over ordinary backoff.
func TestSyncStateForKeepsPendingUnscopedAndIgnoresOtherOrgs(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const orgID uint = 55
	const otherOrgID uint = 56

	stale := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	newer := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	if err := r.MarkDispatched(ctx, newer, ""); err != nil {
		t.Fatalf("mark newer dispatched: %v", err)
	}
	if pending, rejected := syncState(t, r, orgID); !pending || rejected {
		t.Errorf("older undelivered row = (pending=%v rejected=%v), want (true false)", pending, rejected)
	}

	// Backoff is not refusal.
	if err := r.MarkRetry(ctx, stale, "503 upstream", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("mark retry: %v", err)
	}
	if pending, rejected := syncState(t, r, orgID); !pending || rejected {
		t.Errorf("retrying row = (pending=%v rejected=%v), want (true false) — backoff is not a permanent refusal", pending, rejected)
	}

	// Another org's refusal must not leak across. The payload id is matched
	// against both spellings, so a substring or type mismatch here would.
	other := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: otherOrgID})
	if err := r.MarkDispatched(ctx, other, "409 owner_floor"); err != nil {
		t.Fatalf("mark other rejected: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); rejected {
		t.Errorf("org %d reported rejected because org %d was refused", orgID, otherOrgID)
	}
	if _, rejected := syncState(t, r, otherOrgID); !rejected {
		t.Errorf("org %d not reported rejected", otherOrgID)
	}

	// orgID 0 is not a lookup; it is "no org", and must never probe.
	if pending, rejected := syncState(t, r, 0); pending || rejected {
		t.Errorf("SyncStateFor(0) = (pending=%v rejected=%v), want (false false)", pending, rejected)
	}
}

// TestSyncStateForDoesNotLetOneMemberMaskAnother is the case that makes the
// partition key (kind, user_id) rather than kind alone.
//
// `kind` is not the identity of a membership fact. An org has ONE identity
// snapshot but MANY possible membership rows, so partitioning membership by kind
// alone means "the latest org.member.upsert" can be about a COMPLETELY DIFFERENT
// USER — an ordinary admin adding someone to the org — and its success would
// mask the rejected OWNER grant. The org would read clean while the owner auth
// refused is still missing, which is an R8 owner-floor violation delivered
// through a passed read-back.
func TestSyncStateForDoesNotLetOneMemberMaskAnother(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const orgID uint = 1234
	const owner uint = 7
	const bystander uint = 8

	identity := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	if err := r.MarkDispatched(ctx, identity, ""); err != nil {
		t.Fatalf("mark identity dispatched: %v", err)
	}
	ownerGrant := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: owner, Role: "owner"})
	if err := r.MarkDispatched(ctx, ownerGrant, "422 unknown_user"); err != nil {
		t.Fatalf("reject owner grant: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); !rejected {
		t.Fatal("rejected = false, want true (the owner grant was refused)")
	}

	// A LATER, successful membership upsert for a DIFFERENT user.
	other := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: bystander, Role: "member"})
	if err := r.MarkDispatched(ctx, other, ""); err != nil {
		t.Fatalf("mark bystander dispatched: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); !rejected {
		t.Fatal("a membership event for an unrelated user masked the rejected OWNER grant; the org would advance without an owner on auth's side")
	}

	// Only correcting the OWNER's own grant clears it.
	fixed := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: owner, Role: "owner"})
	if err := r.MarkDispatched(ctx, fixed, ""); err != nil {
		t.Fatalf("mark owner fix dispatched: %v", err)
	}
	if _, rejected := syncState(t, r, orgID); rejected {
		t.Error("rejected = true after the owner's own grant succeeded")
	}
}

// TestSyncStateForSurvivesARetryThatLaterBecomesARejection.
//
// `pending` being unscoped only DELAYS a wrong answer; it cannot substitute for
// scoping `rejected` correctly. Here the owner grant is retrying (pending, so
// the driver waits), an unrelated membership succeeds behind it, and only then
// does the owner grant become a permanent refusal. The moment pending clears,
// the rejection must still be visible — under a kind-only partition the
// bystander's row would be "latest" and the answer would flip to clean.
func TestSyncStateForSurvivesARetryThatLaterBecomesARejection(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const orgID uint = 4321
	const owner uint = 7
	const bystander uint = 8

	identity := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: orgID})
	if err := r.MarkDispatched(ctx, identity, ""); err != nil {
		t.Fatalf("mark identity dispatched: %v", err)
	}
	ownerGrant := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: owner, Role: "owner"})
	if err := r.MarkRetry(ctx, ownerGrant, "503 upstream", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("mark owner retry: %v", err)
	}
	other := mustEnqueue(t, r, authsync.KindOrgMemberUpsert, authsync.OrgMemberUpsertPayload{OrgID: orgID, UserID: bystander, Role: "member"})
	if err := r.MarkDispatched(ctx, other, ""); err != nil {
		t.Fatalf("mark bystander dispatched: %v", err)
	}
	if pending, rejected := syncState(t, r, orgID); !pending || rejected {
		t.Errorf("mid-retry = (pending=%v rejected=%v), want (true false)", pending, rejected)
	}

	// The retry runs out and becomes a permanent refusal.
	if err := r.MarkDispatched(ctx, ownerGrant, "422 unknown_user"); err != nil {
		t.Fatalf("reject owner grant: %v", err)
	}
	pending, rejected := syncState(t, r, orgID)
	if pending {
		t.Errorf("pending = true, want false (every row is dispatched)")
	}
	if !rejected {
		t.Error("the rejection disappeared once pending cleared; unscoped pending only delays a wrong answer, it cannot replace scoping rejected correctly")
	}
}

// TestSyncStateForIsCorrectInsideAnAmbientTransaction.
//
// SyncStateFor now builds TWO gorm chains off `getDB(ctx)` — a ranked subquery
// and the aggregate around it — where before it built one. getDB returns the
// ambient transaction when the context carries one, and a gorm handle taken from
// a transaction does not necessarily clone on chain the way a root handle does.
// If it did not, the subquery's `Model`/`Where` clauses would leak into the outer
// statement and the probe would answer about the wrong rows.
//
// So the transaction case is asserted rather than assumed, and asserted against a
// state whose two answers DIFFER (one org refused, one clean) — an accidental
// clause leak that made both queries identical would otherwise still look right.
func TestSyncStateForIsCorrectInsideAnAmbientTransaction(t *testing.T) {
	r := openTestRepo(t)
	ctx := context.Background()
	const refusedOrg uint = 77
	const cleanOrg uint = 78

	refused := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: refusedOrg})
	if err := r.MarkDispatched(ctx, refused, "409 owner_floor"); err != nil {
		t.Fatalf("mark refused: %v", err)
	}
	clean := mustEnqueue(t, r, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: cleanOrg})
	if err := r.MarkDispatched(ctx, clean, ""); err != nil {
		t.Fatalf("mark clean: %v", err)
	}

	if err := r.db.WithinTransaction(ctx, func(txCtx context.Context) error {
		pending, rejected, err := r.SyncStateFor(txCtx, refusedOrg)
		if err != nil {
			return err
		}
		if pending || !rejected {
			t.Errorf("in-tx SyncStateFor(%d) = (pending=%v rejected=%v), want (false true)", refusedOrg, pending, rejected)
		}
		pending, rejected, err = r.SyncStateFor(txCtx, cleanOrg)
		if err != nil {
			return err
		}
		if pending || rejected {
			t.Errorf("in-tx SyncStateFor(%d) = (pending=%v rejected=%v), want (false false)", cleanOrg, pending, rejected)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTransaction: %v", err)
	}
}
