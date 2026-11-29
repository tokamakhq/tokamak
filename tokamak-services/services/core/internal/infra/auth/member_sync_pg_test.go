package auth

// member_sync_pg_test.go — the People unit of work against a REAL
// Postgres with the real core migrations, the real organization and outbox
// repositories, the real dispatcher and a recording sender. Billing jobs are
// OFF here (SetBillingLifecycle is never called): the People actions must be
// atomic on their own unit of work.
//
//	TOKAMAK_CORE_TEST_DB_DSN=postgres://user:pass@localhost:5432/db?sslmode=disable \
//	  go test ./internal/infra/auth/ -run TestMemberSyncPG -v

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/authsyncoutboxrepo"
	"tokamak/core/internal/infra/database/repository/organizationrepo"
	"tokamak/core/internal/infra/database/transaction"
)

type memberPG struct {
	db     *gorm.DB
	tdb    *transaction.Database
	repo   *organizationrepo.PostgresRepository
	outbox *authsyncoutboxrepo.PostgresRepository
	sender *recordingSender
	ms     *MemberFactSync
	org    uint
	users  map[string]uint
}

func openMemberPG(t *testing.T, bound time.Duration) *memberPG {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed People unit-of-work test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "core_test_" + hex.EncodeToString(raw)
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := database.Connect(database.Config{
		DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema),
		MaxIdle:     4, MaxOpen: 12, LogLevel: gormlogger.Silent,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := database.AutoMigrate(db, schema); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema))
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	p := &memberPG{db: db, tdb: transaction.NewDatabase(db), users: map[string]uint{}, sender: &recordingSender{}}
	p.repo = organizationrepo.NewPostgresRepository(p.tdb)
	p.outbox = authsyncoutboxrepo.NewPostgresRepository(p.tdb)
	p.ms = NewMemberFactSync(p.outbox, authsync.NewDispatcher(p.outbox, p.sender), bound)
	exec := func(q string, args ...any) {
		t.Helper()
		if err := db.Exec(q, args...).Error; err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	for _, n := range []string{"owner", "admin", "member"} {
		exec(`INSERT INTO users (issuer, subject, username, email, name) VALUES ('mpg', ?, ?, ?, ?)`, "mpg-"+n, n, n+"@example.com", n)
		var id uint
		db.Raw(`SELECT id FROM users WHERE subject = ?`, "mpg-"+n).Scan(&id)
		p.users[n] = id
	}
	exec(`INSERT INTO organizations (public_id, name, slug, is_default, is_personal, owner_id) VALUES ('org_mpg', 'MPG', 'mpg', false, false, ?)`, p.users["owner"])
	db.Raw(`SELECT id FROM organizations WHERE public_id = 'org_mpg'`).Scan(&p.org)
	for n, role := range map[string]string{"owner": "admin", "admin": "admin", "member": "member"} {
		exec(`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES (?, ?, ?, ?)`, "om_mpg_"+n, p.org, p.users[n], role)
	}
	return p
}

func (p *memberPG) service(store organization.Store) *organization.Service {
	svc := organization.NewService(store, nil)
	svc.SetMemberSync(p.ms, billing.NewUnitOfWork(p.tdb))
	return svc
}

func (p *memberPG) memberRow(t *testing.T, name string) (role string, disabled bool) {
	t.Helper()
	var row struct {
		Role     string
		Disabled bool
	}
	if err := p.db.Raw(`SELECT role, disabled_at IS NOT NULL AS disabled FROM organization_members WHERE organization_id = ? AND user_id = ?`,
		p.org, p.users[name]).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Role, row.Disabled
}

func (p *memberPG) facts(t *testing.T) []string {
	t.Helper()
	var rows []struct{ Payload string }
	if err := p.db.Raw(`SELECT payload::text AS payload FROM auth_sync_outbox ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strings.ReplaceAll(r.Payload, " ", "")
	}
	return out
}

// waitLockWaiters polls (bound 30 s) until n backends of this database wait
// on a lock.
func (p *memberPG) waitLockWaiters(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var got int
		p.db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND cardinality(pg_blocking_pids(pid)) > 0`).Scan(&got)
		if got >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d lock waiters", n)
}

// pausingStore pauses a People action right after LockMemberMutation returned
// (the reviewer's "pause after read"), holding its locks.
type pausingStore struct {
	*organizationrepo.PostgresRepository
	locked   chan struct{}
	release  chan struct{}
	unblockO sync.Once
}

// newPausingStore releases the paused action in t.Cleanup as well, so a
// t.Fatalf before the test's own unblock() does not leave it holding its
// locks (the schema drop in cleanup would then wait on it until go test's
// timeout). Cleanups run after the test's defers, so the action's context is
// already cancelled when it resumes, and it rolls back.
func newPausingStore(t *testing.T, repo *organizationrepo.PostgresRepository) *pausingStore {
	t.Helper()
	s := &pausingStore{PostgresRepository: repo, locked: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(s.unblock)
	return s
}

// unblock lets the paused action continue; safe to call more than once.
func (s *pausingStore) unblock() { s.unblockO.Do(func() { close(s.release) }) }

// waitLocked waits (bound 30 s) until the paused action holds its locks.
func (s *pausingStore) waitLocked(t *testing.T) {
	t.Helper()
	select {
	case <-s.locked:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the paused action to take its locks")
	}
}

func (s *pausingStore) LockMemberMutation(ctx context.Context, orgID, callerID, userID uint) (*organization.MemberMutationRows, error) {
	rows, err := s.PostgresRepository.LockMemberMutation(ctx, orgID, callerID, userID)
	close(s.locked)
	<-s.release
	return rows, err
}

// Item 1: 200 (applied) only after the sender delivered the fact; an auth
// that never acknowledges -> pending, the fact still queued.
func TestMemberSyncPGAckOnlyAfterDelivery(t *testing.T) {
	p := openMemberPG(t, 500*time.Millisecond)
	svc := p.service(p.repo)
	ctx := context.Background()
	ch, err := svc.DisableMemberAs(ctx, p.org, p.users["owner"], p.users["member"])
	if err != nil || ch.Pending {
		t.Fatalf("disable: change=%+v err=%v, want applied", ch, err)
	}
	if len(p.sender.seen) != 1 {
		t.Fatalf("applied returned but the sender saw %v", p.sender.seen)
	}
	p.sender.respond = func(authsync.Event) error { return errors.New("auth down") }
	ch, err = svc.EnableMemberAs(ctx, p.org, p.users["owner"], p.users["member"])
	if err != nil || !ch.Pending {
		t.Fatalf("enable with auth down: change=%+v err=%v, want pending", ch, err)
	}
	var pending int
	p.db.Raw(`SELECT count(*) FROM auth_sync_outbox WHERE dispatched_at IS NULL`).Scan(&pending)
	if pending != 1 {
		t.Fatalf("pending facts = %d, want the enable still queued", pending)
	}
	states, err := svc.MemberSyncStatesForOrg(ctx, p.org, []uint{p.users["member"], p.users["admin"]})
	if err != nil || states[p.users["member"]] != organization.FactPending || states[p.users["admin"]] != "" {
		t.Fatalf("sync states = %v, %v", states, err)
	}
}

// Item 3 (billing jobs off): the roster change and its fact commit together.
// While the outbox insert is blocked, no other connection sees the roster
// change; when the insert fails (lock_timeout), nothing is committed.
func TestMemberSyncPGRosterAndFactCommitTogether(t *testing.T) {
	p := openMemberPG(t, 500*time.Millisecond)
	svc := p.service(p.repo)
	blocker := p.db.Begin()
	// In t.Cleanup (not only at the end): a t.Fatalf before the explicit
	// rollback must not leave the outbox table locked for the schema drop.
	t.Cleanup(func() { blocker.Rollback() })
	if err := blocker.Exec(`LOCK TABLE auth_sync_outbox IN EXCLUSIVE MODE`).Error; err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := svc.DisableMemberAs(c, p.org, p.users["owner"], p.users["member"])
		done <- err
	}()
	p.waitLockWaiters(t, 1)
	if _, disabled := p.memberRow(t, "member"); disabled {
		t.Fatal("the roster change is visible before its fact committed")
	}
	var err error
	select {
	case err = <-done: // lock_timeout (3 s) on the outbox insert
	case <-time.After(30 * time.Second):
		t.Fatal("the blocked disable did not fail within 30 s (no lock_timeout?)")
	}
	if err == nil {
		t.Fatal("the disable succeeded although its fact could not be inserted")
	}
	blocker.Rollback()
	if _, disabled := p.memberRow(t, "member"); disabled {
		t.Fatal("roster change committed without its fact")
	}
	if f := p.facts(t); len(f) != 0 {
		t.Fatalf("facts = %v, want none", f)
	}
	// Unblocked: both commit.
	if _, err := svc.DisableMemberAs(context.Background(), p.org, p.users["owner"], p.users["member"]); err != nil {
		t.Fatal(err)
	}
	if _, disabled := p.memberRow(t, "member"); !disabled || len(p.facts(t)) != 1 {
		t.Fatalf("after a clean disable: disabled=%v facts=%v", disabled, p.facts(t))
	}
}

// Item 2, the reviewer's reproduction, order A: the admin's disable read the
// member and paused; the owner's promotion to admin must wait for it, and the
// disable's fact must not carry a role (auth then ends with admin).
func TestMemberSyncPGDisableThenConcurrentRoleChange(t *testing.T) {
	p := openMemberPG(t, 2*time.Second)
	paused := newPausingStore(t, p.repo)
	adminSvc, ownerSvc := p.service(paused), p.service(p.repo)
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var disableErr, roleErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, disableErr = adminSvc.DisableMemberAs(c, p.org, p.users["admin"], p.users["member"])
	}()
	paused.waitLocked(t)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, roleErr = ownerSvc.ChangeMemberRoleAs(c, p.org, p.users["owner"], p.users["member"], organization.RoleAdmin)
	}()
	p.waitLockWaiters(t, 1) // the role change waits on the member row
	paused.unblock()
	wg.Wait()
	if disableErr != nil || roleErr != nil {
		t.Fatalf("disable err=%v role err=%v", disableErr, roleErr)
	}
	got := p.facts(t)
	if len(got) != 2 || strings.Contains(got[0], `"role"`) || !strings.Contains(got[0], `"disabled":true`) ||
		!strings.Contains(got[1], `"role":"admin"`) || strings.Contains(got[1], `"disabled"`) {
		t.Fatalf("facts = %v, want a state fact without a role, then the newer role fact", got)
	}
	if role, disabled := p.memberRow(t, "member"); role != "admin" || !disabled {
		t.Fatalf("roster = (%s, disabled=%v), want (admin, true)", role, disabled)
	}
}

// Item 2, order B: the owner's promotion locked first and paused; the admin's
// disable waits, then authorizes on the NEW role and is refused.
func TestMemberSyncPGAuthorizeSeesTheConcurrentRoleChange(t *testing.T) {
	p := openMemberPG(t, 2*time.Second)
	paused := newPausingStore(t, p.repo)
	ownerSvc, adminSvc := p.service(paused), p.service(p.repo)
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var disableErr, roleErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, roleErr = ownerSvc.ChangeMemberRoleAs(c, p.org, p.users["owner"], p.users["member"], organization.RoleAdmin)
	}()
	paused.waitLocked(t)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, disableErr = adminSvc.DisableMemberAs(c, p.org, p.users["admin"], p.users["member"])
	}()
	p.waitLockWaiters(t, 1)
	paused.unblock()
	wg.Wait()
	if roleErr != nil {
		t.Fatalf("role change: %v", roleErr)
	}
	if denied, ok := organization.IsMemberMutationDenied(disableErr); !ok || denied.Code != organization.MemberMutationOwnerRequired {
		t.Fatalf("admin's disable after the promotion: err = %v, want owner_required", disableErr)
	}
	if _, disabled := p.memberRow(t, "member"); disabled {
		t.Fatal("the refused disable changed the roster")
	}
	if got := p.facts(t); len(got) != 1 || !strings.Contains(got[0], `"role":"admin"`) {
		t.Fatalf("facts = %v, want only the role fact", got)
	}
}

// The People lock refuses to run outside a transaction.
func TestMemberSyncPGLockNeedsATransaction(t *testing.T) {
	p := openMemberPG(t, time.Second)
	_, err := p.repo.LockMemberMutation(context.Background(), p.org, p.users["owner"], p.users["member"])
	if !errors.Is(err, organizationrepo.ErrMemberMutationNeedsTransaction) {
		t.Fatalf("err = %v, want ErrMemberMutationNeedsTransaction", err)
	}
}

// Review F2: the REAL UndoMemberDisable predicate. It re-enables a membership
// only while disabled_at is exactly the instant the refused disable wrote; a
// newer disable (another instant), or an enable followed by a re-disable, is
// someone else's decision and is not undone.
func TestMemberSyncPGUndoMemberDisableOnlyUndoesItsOwnInstant(t *testing.T) {
	p := openMemberPG(t, time.Second)
	ctx := context.Background()
	member, owner := p.users["member"], p.users["owner"]
	disabledAt := func() *time.Time {
		t.Helper()
		var row struct{ DisabledAt *time.Time }
		if err := p.db.Raw(`SELECT disabled_at FROM organization_members WHERE organization_id = ? AND user_id = ?`,
			p.org, member).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.DisabledAt
	}
	set := func(disabled bool, at time.Time) {
		t.Helper()
		if changed, err := p.repo.SetMemberDisabled(ctx, p.org, member, disabled, &owner, at); err != nil || !changed {
			t.Fatalf("SetMemberDisabled(%v): changed=%v err=%v", disabled, changed, err)
		}
	}
	undo := func(at time.Time) bool {
		t.Helper()
		undone, err := p.repo.UndoMemberDisable(ctx, p.org, member, at)
		if err != nil {
			t.Fatal(err)
		}
		return undone
	}
	// The instants as the service writes them (UTC, microseconds).
	t1 := time.Now().UTC().Truncate(time.Microsecond)
	t2 := t1.Add(time.Millisecond)

	// Its own instant: undone.
	set(true, t1)
	if !undo(t1) || disabledAt() != nil {
		t.Fatalf("own disable not undone: disabled_at=%v", disabledAt())
	}

	// A newer disable at another instant replaced it: not undone.
	set(true, t2)
	if undo(t1) {
		t.Fatal("undo of t1 re-enabled a disable written at t2")
	}
	if at := disabledAt(); at == nil || !at.Equal(t2) {
		t.Fatalf("disabled_at = %v, want %v", at, t2)
	}

	// Enable, then re-disable at the SAME instant the undo carries is the only
	// match; an enable then re-disable at another instant is not.
	set(false, time.Time{})
	if undo(t2) {
		t.Fatal("undo matched an enabled membership")
	}
	if disabledAt() != nil {
		t.Fatal("undo changed an enabled membership")
	}
	t3 := t2.Add(time.Millisecond)
	set(true, t3)
	if undo(t2) {
		t.Fatal("undo of t2 re-enabled the re-disable written at t3")
	}
	if at := disabledAt(); at == nil || !at.Equal(t3) {
		t.Fatalf("disabled_at = %v, want %v", at, t3)
	}
}

// A retried pending disable is not reported
// applied. The retry changes nothing in core and records no fact; it awaits
// the first call's fact, so it answers pending while auth is unavailable and
// applied only after that fact is delivered.
func TestMemberSyncPGRetriedPendingDisableStaysPendingUntilDelivered(t *testing.T) {
	p := openMemberPG(t, 300*time.Millisecond)
	svc := p.service(p.repo)
	ctx := context.Background()
	owner, member := p.users["owner"], p.users["member"]

	p.sender.respond = func(authsync.Event) error { return errors.New("auth down") }
	ch, err := svc.DisableMemberAs(ctx, p.org, owner, member)
	if err != nil || ch == nil || !ch.Pending {
		t.Fatalf("first disable with auth down: change=%+v err=%v, want pending", ch, err)
	}
	ch, err = svc.DisableMemberAs(ctx, p.org, owner, member)
	if err != nil || ch == nil || !ch.Pending {
		t.Fatalf("identical retry while the fact is outstanding: change=%+v err=%v, want pending", ch, err)
	}
	if facts := p.facts(t); len(facts) != 1 {
		t.Fatalf("the retry recorded a fact: %v", facts)
	}

	// Auth is back; release the dispatcher's back-off so the head fact is due.
	p.sender.respond = nil
	if err := p.db.Exec(`UPDATE auth_sync_outbox SET next_attempt_at = now() WHERE dispatched_at IS NULL`).Error; err != nil {
		t.Fatal(err)
	}
	ch, err = svc.DisableMemberAs(ctx, p.org, owner, member)
	if err != nil || ch == nil || ch.Pending {
		t.Fatalf("retry after delivery: change=%+v err=%v, want applied", ch, err)
	}
	var undelivered int
	p.db.Raw(`SELECT count(*) FROM auth_sync_outbox WHERE dispatched_at IS NULL OR last_error IS NOT NULL AND last_error <> ''`).Scan(&undelivered)
	if facts := p.facts(t); len(facts) != 1 || undelivered != 0 {
		t.Fatalf("facts = %v, undelivered = %d; want the one fact, delivered", facts, undelivered)
	}
}

// The repeat awaits the newest fact that set the SAME state. A disable auth
// refused (and core undid) is newer than the applied enable, yet an enable
// repeated afterwards answers from the enable: applied, not 409.
func TestMemberSyncPGRepeatAnswersFromTheFactOfItsOwnState(t *testing.T) {
	p := openMemberPG(t, 2*time.Second)
	svc := p.service(p.repo)
	ctx := context.Background()
	owner, member := p.users["owner"], p.users["member"]
	if _, err := svc.DisableMemberAs(ctx, p.org, owner, member); err != nil {
		t.Fatal(err)
	}
	if ch, err := svc.EnableMemberAs(ctx, p.org, owner, member); err != nil || ch.Pending {
		t.Fatalf("enable: %+v %v", ch, err)
	}
	p.sender.respond = func(authsync.Event) error {
		return fmt.Errorf("%w: auth returned 409: {\"code\":\"last_team_owner\"}", authsync.ErrPermanent)
	}
	if _, err := svc.DisableMemberAs(ctx, p.org, owner, member); err == nil {
		t.Fatal("disable refused by auth answered success")
	}
	if _, disabled := p.memberRow(t, "member"); disabled {
		t.Fatal("fixture: the refused disable was not undone")
	}
	ch, err := svc.EnableMemberAs(ctx, p.org, owner, member)
	if err != nil || ch == nil || ch.Pending {
		t.Fatalf("repeated enable after a refused disable: change=%+v err=%v, want applied", ch, err)
	}
}

// The repeat's fact belongs to the current
// enrollment. An enable auth refused, then the member removed and re-added:
// an enable repeated on the new (enabled) membership answers applied, not the
// old refusal.
func TestMemberSyncPGRepeatIgnoresFactsBeforeTheLastRemoval(t *testing.T) {
	p := openMemberPG(t, 2*time.Second)
	svc := p.service(p.repo)
	ctx := context.Background()
	owner, member := p.users["owner"], p.users["member"]
	if ch, err := svc.DisableMemberAs(ctx, p.org, owner, member); err != nil || ch.Pending {
		t.Fatalf("disable: %+v %v", ch, err)
	}
	p.sender.respond = func(authsync.Event) error {
		return fmt.Errorf("%w: auth returned 409: {\"code\":\"owner_floor\"}", authsync.ErrPermanent)
	}
	if _, err := svc.EnableMemberAs(ctx, p.org, owner, member); err == nil {
		t.Fatal("fixture: the enable auth refused answered success")
	}
	p.sender.respond = nil
	if pending, err := svc.RemoveMemberAs(ctx, p.org, owner, member); err != nil || pending {
		t.Fatalf("remove: pending=%v err=%v", pending, err)
	}
	// Re-added (an enabled roster row, as any add writes).
	if err := p.db.Exec(`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES ('om_mpg_readd', ?, ?, 'member')`,
		p.org, member).Error; err != nil {
		t.Fatal(err)
	}
	ch, err := svc.EnableMemberAs(ctx, p.org, owner, member)
	if err != nil || ch == nil || ch.Pending {
		t.Fatalf("repeated enable after remove and re-add: change=%+v err=%v, want applied", ch, err)
	}
}

// A membership STATE fact carries the ids of
// every team of the organization (from core's teams table, in the action's
// transaction), which auth uses to give their grants the organization id.
func TestMemberSyncPGStateFactCarriesTheOrgTeamIDs(t *testing.T) {
	p := openMemberPG(t, 2*time.Second)
	svc := p.service(p.repo)
	ctx := context.Background()
	var teamIDs []uint
	for _, n := range []string{"a", "b"} {
		var id uint
		if err := p.db.Raw(`INSERT INTO teams (public_id, organization_id, name, slug, kind_id)
VALUES (?, ?, ?, ?, (SELECT id FROM team_kinds WHERE organization_id IS NULL AND key = 'team')) RETURNING id`,
			"team_mpg_"+n, p.org, "T"+n, "t-"+n).Scan(&id).Error; err != nil {
			t.Fatal(err)
		}
		teamIDs = append(teamIDs, id)
	}
	if _, err := svc.DisableMemberAs(ctx, p.org, p.users["owner"], p.users["member"]); err != nil {
		t.Fatal(err)
	}
	facts := p.facts(t)
	want := fmt.Sprintf(`"team_ids":[%d,%d]`, teamIDs[0], teamIDs[1])
	if len(facts) != 1 || !strings.Contains(facts[0], want) || !strings.Contains(facts[0], `"disabled":true`) {
		t.Fatalf("state fact = %v, want it to carry %s", facts, want)
	}
}
