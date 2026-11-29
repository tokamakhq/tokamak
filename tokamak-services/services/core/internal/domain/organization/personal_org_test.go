package organization

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const testIntentID = "0f1e2d3c-4b5a-4968-8778-6655443322f1"

func TestPersonalOrgSlugIsDeterministicAndPrefixed(t *testing.T) {
	first, err := PersonalOrgSlug(testIntentID)
	if err != nil {
		t.Fatalf("PersonalOrgSlug: %v", err)
	}
	second, err := PersonalOrgSlug(strings.ToUpper(testIntentID))
	if err != nil {
		t.Fatalf("PersonalOrgSlug (uppercase): %v", err)
	}
	if first != second {
		t.Errorf("slug is case-sensitive: %q vs %q — a retry that re-reads the id differently would mint a second org", first, second)
	}
	if !IsPersonalOrgSlug(first) {
		t.Errorf("slug %q is not recognised as personal", first)
	}
	if strings.Contains(first, "-") == false || !strings.HasPrefix(first, PersonalOrgSlugPrefix) {
		t.Errorf("slug %q does not carry the personal prefix", first)
	}
	// organizations.slug is varchar(100); a slug that does not fit would fail
	// the INSERT and take the idempotency key with it.
	if len(first) > 100 {
		t.Errorf("slug is %d chars, too long for organizations.slug", len(first))
	}
}

func TestPersonalOrgSlugRefusesANonUUIDIntentID(t *testing.T) {
	for _, bad := range []string{"", "  ", "not-a-uuid", "../../etc/passwd", "0f1e2d3c-4b5a-4968-8778-6655443322f1-extra"} {
		if _, err := PersonalOrgSlug(bad); err == nil {
			t.Errorf("PersonalOrgSlug(%q) succeeded; a slug we cannot reproduce is not an idempotency key", bad)
		}
	}
}

func TestEnsurePersonalOrganizationIsIdempotent(t *testing.T) {
	svc, store, sync := newTestService()

	first, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first EnsurePersonalOrganization: %v", err)
	}
	if !strings.HasPrefix(first.PublicID, PublicIDPrefix) {
		t.Errorf("public id = %q, want the org_ prefix", first.PublicID)
	}
	if !IsPersonalOrgSlug(first.Slug) {
		t.Errorf("slug = %q, want the personal marker", first.Slug)
	}
	if store.members[mkey(first.ID, 42)] == nil {
		t.Error("the owner grant was not written")
	}
	if sync.roles[0] != "owner" {
		t.Errorf("RBAC role = %q, want owner (the owner floor needs one, R8)", sync.roles[0])
	}

	second, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("second EnsurePersonalOrganization: %v", err)
	}
	if second.ID != first.ID || second.PublicID != first.PublicID {
		t.Fatalf("second call returned a different org (%d/%s vs %d/%s) — a second public_id can never be retired (BS-4/BS-5)",
			second.ID, second.PublicID, first.ID, first.PublicID)
	}
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs, want 1", len(store.orgs))
	}
}

// TestEnsurePersonalOrganizationDistinctPerIntent: two intents get two orgs.
// The idempotency is per intent, not global.
func TestEnsurePersonalOrganizationDistinctPerIntent(t *testing.T) {
	svc, store, _ := newTestService()
	const otherIntent = "11112222-3333-4444-5555-666677778888"

	first, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := svc.EnsurePersonalOrganization(context.Background(), otherIntent, 43, 0)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first.ID == second.ID || first.PublicID == second.PublicID || first.Slug == second.Slug {
		t.Fatalf("two intents collapsed onto one org: %+v vs %+v", first, second)
	}
	if len(store.orgs) != 2 {
		t.Errorf("store holds %d orgs, want 2", len(store.orgs))
	}
}

// TestEnsurePersonalOrganizationReusesAConcurrentWinner is the lost race: two
// core replicas poll the same REQUESTED intent, the slug's unique constraint
// refuses the second INSERT, and the loser must return the winner's org rather
// than surface the constraint violation.
func TestEnsurePersonalOrganizationReusesAConcurrentWinner(t *testing.T) {
	svc, store, _ := newTestService()
	slug, err := PersonalOrgSlug(testIntentID)
	if err != nil {
		t.Fatalf("slug: %v", err)
	}
	// The "winner" is already in the store under the deterministic slug, and
	// the lookup is forced to miss it once so the code takes the INSERT path
	// and hits the unique constraint — exactly the production race.
	store.orgs[900] = &Organization{ID: 900, PublicID: "org_0000000000000384", Name: PersonalOrgName, Slug: slug}
	store.slugLookupErr = nil

	svc.store = &raceStore{fakeStore: store, missFirstLookup: true}
	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("EnsurePersonalOrganization: %v", err)
	}
	if got.ID != 900 {
		t.Fatalf("returned org %d, want the concurrent winner 900", got.ID)
	}
}

// raceStore makes the first slug lookup miss so the caller races into the
// INSERT and loses on the unique constraint.
type raceStore struct {
	*fakeStore
	missFirstLookup bool
}

func (r *raceStore) GetOrganizationBySlug(ctx context.Context, slug string) (*Organization, error) {
	if r.missFirstLookup {
		r.missFirstLookup = false
		return nil, nil
	}
	return r.fakeStore.GetOrganizationBySlug(ctx, slug)
}

// TestEnsurePersonalOrganizationDoesNotGuessWhenTheLookupFails: an unreadable
// lookup means "we do not know whether an org exists". Creating one anyway is
// how a user ends up with two personal orgs.
func TestEnsurePersonalOrganizationDoesNotGuessWhenTheLookupFails(t *testing.T) {
	svc, store, _ := newTestService()
	store.slugLookupErr = errors.New("db down")

	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0); err == nil {
		t.Fatal("expected an error rather than a speculative create")
	}
	if len(store.orgs) != 0 {
		t.Errorf("created %d orgs on an unreadable lookup", len(store.orgs))
	}
}

func TestEnsurePersonalOrganizationRequiresAnOwner(t *testing.T) {
	svc, store, _ := newTestService()
	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 0, 0); err == nil {
		t.Fatal("expected an error with no owner user id")
	}
	if len(store.orgs) != 0 {
		t.Error("must not create an org it cannot grant an owner to")
	}
}

// TestEnsurePersonalOrganizationArchivesOnOwnerGrantFailure: an org with no
// owner already violates the owner-floor invariant (R8), so it is archived
// rather than left live. The ROW survives, so the retry reuses it — which is
// what keeps PP-6/BS-4 true on the failure path.
func TestEnsurePersonalOrganizationArchivesOnOwnerGrantFailure(t *testing.T) {
	svc, store, _ := newTestService()
	store.memberUpsertErr = errors.New("membership write failed")

	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0); err == nil {
		t.Fatal("expected the owner-grant failure to surface")
	}
	if len(store.orgs) != 1 {
		t.Fatalf("store holds %d orgs, want the row preserved for the retry", len(store.orgs))
	}
	for _, org := range store.orgs {
		if org.ArchivedAt == nil {
			t.Error("an owner-less org must be archived, not left live")
		}
	}

	// The retry finds the archived row and reuses it: no second public_id.
	store.memberUpsertErr = nil
	var archivedPublicID string
	for _, org := range store.orgs {
		archivedPublicID = org.PublicID
	}
	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got.PublicID != archivedPublicID {
		t.Errorf("retry minted %q, want the existing %q", got.PublicID, archivedPublicID)
	}
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs after the retry, want 1", len(store.orgs))
	}
	// AND THE HEALED ORG IS LIVE AGAIN. The archive was a consequence of the
	// transient failure, so a retry that fixes the cause must also clear it —
	// otherwise `handleProvisionedCore` reads Archived == true and terminalizes
	// the intent through `notAdmissible`, and an operator has to unarchive by
	// hand an org whose only problem already resolved itself.
	if got.IsArchived() {
		t.Error("the returned org is still archived after a successful retry")
	}
	for _, org := range store.orgs {
		if org.ArchivedAt != nil {
			t.Error("the stored org is still archived after a successful retry; " +
				"the intent will be failed as not-admissible")
		}
	}
}

// TestAFailedReReadAfterUnarchivingReturnsTheLiveOrg: the unarchive has
// COMMITTED when the re-read fails. Returning the snapshot the heal came in with
// handed the caller a pointer that still said ARCHIVED for a row the database
// held live — and `handleProvisionedCore` reads that flag for admissibility, so a
// transient re-read failure terminalized the intent for an org that was fine.
// The caller must get what is now true: the same org, live, plus the error that
// makes the driver retry the mirror.
func TestAFailedReReadAfterUnarchivingReturnsTheLiveOrg(t *testing.T) {
	svc, store, _ := newTestService()
	store.memberUpsertErr = errors.New("membership write failed")
	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0); err == nil {
		t.Fatal("expected the owner-grant failure to surface")
	}
	store.memberUpsertErr = nil

	// Interrupt exactly at the re-read that follows the unarchive: the hook runs
	// right after SetOrganizationArchived, and the knob fails the next lookup.
	store.afterSetArchived = func() { store.getByIDErr = errors.New("connection reset by peer") }

	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if !errors.Is(err, ErrPersonalOrgIncomplete) {
		t.Fatalf("err = %v, want ErrPersonalOrgIncomplete so the driver retries", err)
	}
	if got == nil {
		t.Fatal("the healed org must be returned alongside the error")
	}
	if got.IsArchived() {
		t.Error("the returned org still says archived after the unarchive committed; " +
			"handleProvisionedCore would terminalize the intent as not admissible")
	}
	for _, org := range store.orgs {
		if org.ArchivedAt != nil {
			t.Error("the stored org is still archived: the unarchive did not commit")
		}
	}
}

// TestTwoIntentsForOneOwnerConvergeOnOneOrg is PP-4: two concurrent first-key
// creations by the same zero-org user must converge on ONE personal org.
//
// They normally carry DIFFERENT intent ids, so the per-intent slug does not
// converge them — each would mint its own org, and BS-4/BS-5 forbid retiring
// either public_id, so the user would permanently own two personal orgs with
// their spend split across both.
func TestTwoIntentsForOneOwnerConvergeOnOneOrg(t *testing.T) {
	svc, store, _ := newTestService()
	const secondIntent = "11112222-3333-4444-5555-666677778888"

	first, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first intent: %v", err)
	}
	second, err := svc.EnsurePersonalOrganization(context.Background(), secondIntent, 42, 0)
	if err != nil {
		t.Fatalf("second intent: %v", err)
	}
	if second.ID != first.ID || second.PublicID != first.PublicID {
		t.Fatalf("two intents for one owner produced two orgs (%d/%s vs %d/%s)",
			first.ID, first.PublicID, second.ID, second.PublicID)
	}
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs, want 1 personal org for this owner", len(store.orgs))
	}
}

// TestDifferentOwnersGetDifferentPersonalOrgs guards the PP-4 lookup against
// over-reach: convergence is per OWNER, not global.
func TestDifferentOwnersGetDifferentPersonalOrgs(t *testing.T) {
	svc, store, _ := newTestService()
	const otherIntent = "11112222-3333-4444-5555-666677778888"

	first, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("owner 42: %v", err)
	}
	second, err := svc.EnsurePersonalOrganization(context.Background(), otherIntent, 43, 0)
	if err != nil {
		t.Fatalf("owner 43: %v", err)
	}
	if first.ID == second.ID {
		t.Fatal("two different owners must not share a personal org")
	}
	if len(store.orgs) != 2 {
		t.Errorf("store holds %d orgs, want 2", len(store.orgs))
	}
}

// TestKnownOrgIDWinsOverEverythingElse: a PP-6 operator retry carries the org
// the intent already published. Resolving a DIFFERENT row for such an intent
// would adopt a second subject for a handshake that already committed to one.
//
// The named org carries THIS intent's derived slug, which is the state a real
// retry finds: the org was minted by this intent, and the retry is re-asserting
// the work around it. (The fixture previously used an arbitrary `personal-…`
// slug and no membership, which describes a user owning TWO personal orgs —
// a state BS-4/BS-5 make unrecoverable and that this whole file exists to
// prevent. The knownOrgID guard now refuses it, correctly.)
func TestKnownOrgIDWinsOverEverythingElse(t *testing.T) {
	svc, store, _ := newTestService()
	const earlierIntent = "22223333-4444-5555-6666-777788889999"

	// A personal org the owner is already a member of, minted by an EARLIER
	// intent — what the PP-4 owner lookup (layer 3) would otherwise return.
	decoy, err := svc.EnsurePersonalOrganization(context.Background(), earlierIntent, 42, 0)
	if err != nil {
		t.Fatalf("seed decoy: %v", err)
	}
	// The org THIS intent names, carrying this intent's own derived slug.
	slug, err := PersonalOrgSlug(testIntentID)
	if err != nil {
		t.Fatalf("derive slug: %v", err)
	}
	named := &Organization{ID: 900, PublicID: "org_0000000000000384", Name: PersonalOrgName, Slug: slug}
	store.orgs[900] = named

	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 900)
	if err != nil {
		t.Fatalf("EnsurePersonalOrganization: %v", err)
	}
	if got.ID != 900 {
		t.Fatalf("returned org %d, want the intent's own org 900 (not the decoy %d)", got.ID, decoy.ID)
	}
}

// TestKnownOrgIDMustNotAdoptAnotherUsersPersonalOrg is the half a prefix check
// cannot cover, and the reason the guard is a BINDING check rather than a SHAPE
// check.
//
// `personal-…` is a shape. Other users' personal orgs already carry it, so a
// corrupted `intent.OrganizationID` pointing at one sails through a prefix test
// and reconcilePersonalOrg grants the wrong user RBAC OWNER over it. That is the
// same privilege escalation the finding describes, merely aimed at a victim that
// happens to be personal.
func TestKnownOrgIDMustNotAdoptAnotherUsersPersonalOrg(t *testing.T) {
	svc, store, sync := newTestService()
	const victimIntent = "33334444-5555-6666-7777-888899990000"

	// User 7's personal org, minted legitimately by user 7's own intent.
	victim, err := svc.EnsurePersonalOrganization(context.Background(), victimIntent, 7, 0)
	if err != nil {
		t.Fatalf("seed victim org: %v", err)
	}
	if !IsPersonalOrgSlug(victim.Slug) {
		t.Fatalf("victim slug %q is not personal; the fixture does not test what it claims", victim.Slug)
	}
	grantsBefore := sync.members

	// User 42's intent, corrupted to name user 7's org.
	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, victim.ID)
	if err == nil {
		t.Fatal("EnsurePersonalOrganization adopted ANOTHER USER'S personal org; the slug prefix is a shape, not a binding")
	}
	if got != nil {
		t.Errorf("returned org %+v, want nil", got)
	}
	if store.members[mkey(victim.ID, 42)] != nil {
		t.Error("user 42 was granted membership of user 7's personal organization")
	}
	if sync.members != grantsBefore {
		t.Errorf("an RBAC role was mirrored for user 7's org (%d grants, want %d)", sync.members, grantsBefore)
	}
}

// TestKnownOrgIDMustBePersonalBeforeGrantingOwnership.
//
// The knownOrgID fast path is the ONLY one of the three that resolves an org by
// raw numeric id: layer 2 looks up the intent's own derived slug and layer 3
// filters on IsPersonalOrgSlug, so both are safe by construction. This one
// handed whatever row that id named straight to reconcilePersonalOrg, which
// grants ownerUserID RBAC OWNER. A wrong id — a corrupted intent row, a bad
// backfill, or a future admin-edit path over auth's intent store — therefore
// meant "silently make an arbitrary user the owner of an arbitrary
// organization", which is a privilege escalation with a data-integrity bug as
// its trigger.
//
// The oracle is what must NOT have happened: no membership row, no mirrored
// RBAC role, and no org.upsert re-enqueue for the victim org.
func TestKnownOrgIDMustBePersonalBeforeGrantingOwnership(t *testing.T) {
	svc, store, sync := newTestService()

	// An ordinary shared organization with nothing to do with user 42.
	victim := &Organization{ID: 900, PublicID: "org_0000000000000384", Name: "Acme Corp", Slug: "acme-corp-7f3a"}
	store.orgs[900] = victim
	snapshotsBefore, grantsBefore := sync.orgs, sync.members

	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 900)
	if err == nil {
		t.Fatal("EnsurePersonalOrganization succeeded against a NON-personal org; the intent's id is only as trustworthy as the row it came from, and this branch grants ownership")
	}
	if got != nil {
		t.Errorf("returned org %+v, want nil — nothing about this call may be treated as a provisioned personal org", got)
	}

	if store.members[mkey(900, 42)] != nil {
		t.Error("user 42 was granted membership of an unrelated organization")
	}
	if sync.members != grantsBefore {
		t.Errorf("an RBAC role was mirrored for an unrelated organization (%d grants, want %d)", sync.members, grantsBefore)
	}
	if sync.orgs != snapshotsBefore {
		t.Errorf("an org.upsert was re-enqueued for an unrelated organization (%d, want %d)", sync.orgs, snapshotsBefore)
	}

	// It must REFUSE, not recover. Falling through to the slug/owner lookups
	// would mint a second org for an intent that already published one, which
	// is the BS-4 violation the knownOrgID branch exists to prevent — and
	// neither BS-4 nor BS-5 lets us retire the extra public_id afterwards.
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs, want 1 — the guard must not fall through into minting a rival org", len(store.orgs))
	}
}

// TestReconcileReAssertsTheSnapshotAndTheGrant: the resume path must re-enqueue
// the org.upsert snapshot, not just confirm the row. An org whose snapshot
// enqueue failed is invisible to auth, so PP-3's read-back could never pass and
// the intent would sit until its deadline.
func TestReconcileReAssertsTheSnapshotAndTheGrant(t *testing.T) {
	svc, store, sync := newTestService()

	first, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	snapshotsAfterCreate := sync.orgs
	grantsAfterCreate := sync.members

	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, first.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if sync.orgs <= snapshotsAfterCreate {
		t.Errorf("org.upsert emitted %d times, want more than %d — the resume path must re-assert the snapshot",
			sync.orgs, snapshotsAfterCreate)
	}
	if sync.members <= grantsAfterCreate {
		t.Errorf("owner grant emitted %d times, want more than %d", sync.members, grantsAfterCreate)
	}
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs, want 1", len(store.orgs))
	}
}

// TestPostInsertFailureIsReportedAsIncomplete: a failure AFTER the row exists
// must be distinguishable from a failed INSERT. Reporting it as an insert
// failure tells an operator to look for a missing organization that is in fact
// present, and drives the intent to FAILED(core_insert) which asserts no wallet
// can exist (PP-7).
func TestPostInsertFailureIsReportedAsIncomplete(t *testing.T) {
	svc, store, _ := newTestService()
	store.memberUpsertErr = errors.New("membership write failed")

	org, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if !errors.Is(err, ErrPersonalOrgIncomplete) {
		t.Fatalf("err = %v, want ErrPersonalOrgIncomplete", err)
	}
	if org == nil || org.ID == 0 {
		t.Fatal("the org that WAS created must be returned so the caller knows a row exists")
	}
}

func TestFindOrganizationDistinguishesMissingFromFailed(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7"}

	got, err := svc.FindOrganization(context.Background(), 7)
	if err != nil || got == nil || got.ID != 7 {
		t.Fatalf("FindOrganization(7) = (%+v, %v), want the org", got, err)
	}
	got, err = svc.FindOrganization(context.Background(), 999)
	if err != nil {
		t.Fatalf("FindOrganization(999) errored: %v", err)
	}
	if got != nil {
		t.Errorf("FindOrganization(999) = %+v, want nil (missing is not an error)", got)
	}
}

// uniqueOwnerStore is uq_organizations_personal_owner in a fake: one personal
// org per owner, refused at the owner-column write exactly where the real
// index refuses it. missOwnerLookups makes the owner lookup miss, which is the
// replica that read "no personal org" before the other replica committed.
type uniqueOwnerStore struct {
	*fakeStore
	missOwnerLookups int
}

func (u *uniqueOwnerStore) SetOrganizationOwner(ctx context.Context, orgID, ownerUserID uint) error {
	for id, o := range u.orgs {
		if id != orgID && o != nil && o.IsPersonal && o.OwnerID != nil && *o.OwnerID == ownerUserID {
			return errors.New(`duplicate key value violates unique constraint "uq_organizations_personal_owner"`)
		}
	}
	return u.fakeStore.SetOrganizationOwner(ctx, orgID, ownerUserID)
}

func (u *uniqueOwnerStore) ListOrganizationsForUser(ctx context.Context, userID uint) ([]OrganizationMembershipView, error) {
	if u.missOwnerLookups > 0 {
		u.missOwnerLookups--
		return nil, nil
	}
	return u.fakeStore.ListOrganizationsForUser(ctx, userID)
}

// TestALosingIntentConvergesOnTheWinnersOrg is the half of PP-4 the index
// alone does not finish. Two intents for one owner race: both insert, the
// second's owner-column write is refused, and it reports incomplete. Its next
// cycle resolves its OWN slug first (the driver never learned an org id for
// it), so without a guard at that step it would retry against its own row and
// lose to the same index until its deadline, leaving the user two live
// personal orgs. The retry must converge on the winner and archive the loser.
func TestALosingIntentConvergesOnTheWinnersOrg(t *testing.T) {
	svc, base, _ := newTestService()
	store := &uniqueOwnerStore{fakeStore: base}
	svc.store = store
	const secondIntent = "11112222-3333-4444-5555-666677778888"
	ctx := context.Background()

	winner, err := svc.EnsurePersonalOrganization(ctx, testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first intent: %v", err)
	}

	// The other replica read "no personal org" before the winner's owner column
	// was committed, inserted its own row, granted the membership, and lost on
	// the owner write.
	store.missOwnerLookups = 1
	_, err = svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0)
	if !errors.Is(err, ErrPersonalOrgIncomplete) {
		t.Fatalf("the losing replica must report incomplete (held, not failed), got %v", err)
	}
	if len(base.orgs) != 2 {
		t.Fatalf("store holds %d orgs after the race, want the winner and the loser", len(base.orgs))
	}

	// The next cycle for the losing intent: its own slug resolves first.
	got, err := svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0)
	if err != nil {
		t.Fatalf("the losing intent's retry must converge, got %v", err)
	}
	if got.ID != winner.ID || got.PublicID != winner.PublicID {
		t.Fatalf("retry resolved org %d/%s, want the winner %d/%s", got.ID, got.PublicID, winner.ID, winner.PublicID)
	}
	for id, o := range base.orgs {
		if id == winner.ID {
			if o.ArchivedAt != nil {
				t.Error("the winner must stay live")
			}
			continue
		}
		if o.ArchivedAt == nil {
			t.Error("the losing row must be archived, not left as a second live personal org")
		}
		if o.OwnerID != nil {
			t.Error("the losing row must not have acquired the owner column")
		}
	}
	// And it stays converged on every later cycle.
	again, err := svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0)
	if err != nil || again.ID != winner.ID {
		t.Fatalf("a later cycle = %v, %v; want the winner again", again, err)
	}
}

// archiveFailingStore fails the next N archive writes, on top of the unique
// owner guard, so the losing intent's convergence can be interrupted at the
// one step whose failure used to be swallowed.
type archiveFailingStore struct {
	*uniqueOwnerStore
	failArchives int
}

func (a *archiveFailingStore) SetOrganizationArchived(ctx context.Context, id uint, archived bool) error {
	if archived && a.failArchives > 0 {
		a.failArchives--
		return errors.New("archive write failed")
	}
	return a.uniqueOwnerStore.SetOrganizationArchived(ctx, id, archived)
}

// TestAFailedArchiveOfTheLoserHoldsTheIntent: converging on the winner while the
// loser's archive failed used to succeed anyway, and the driver then advanced
// the intent — so the duplicate personal org stayed live forever, because this
// path never runs again for an intent past REQUESTED. The failure must be
// reported as incomplete (held, retried), and the retry must finish the job.
func TestAFailedArchiveOfTheLoserHoldsTheIntent(t *testing.T) {
	svc, base, _ := newTestService()
	store := &archiveFailingStore{uniqueOwnerStore: &uniqueOwnerStore{fakeStore: base}}
	svc.store = store
	const secondIntent = "11112222-3333-4444-5555-666677778888"
	ctx := context.Background()

	winner, err := svc.EnsurePersonalOrganization(ctx, testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("first intent: %v", err)
	}
	store.missOwnerLookups = 1
	if _, err := svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0); !errors.Is(err, ErrPersonalOrgIncomplete) {
		t.Fatalf("the losing replica must report incomplete, got %v", err)
	}

	// The retry finds the loser, but cannot archive it this cycle.
	store.failArchives = 1
	got, err := svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0)
	if !errors.Is(err, ErrPersonalOrgIncomplete) {
		t.Fatalf("a failed archive must hold the intent as incomplete, got org=%v err=%v", got, err)
	}
	for id, o := range base.orgs {
		if id != winner.ID && o.ArchivedAt != nil {
			t.Fatal("the fake archived the loser despite failing the write")
		}
	}

	// The next cycle finishes: winner returned, loser archived.
	got, err = svc.EnsurePersonalOrganization(ctx, secondIntent, 42, 0)
	if err != nil || got.ID != winner.ID {
		t.Fatalf("the following cycle = %v, %v; want the winner", got, err)
	}
	for id, o := range base.orgs {
		if id != winner.ID && o.ArchivedAt == nil {
			t.Error("the losing row is still live after the retry that could archive it")
		}
	}
}

func TestAUserWhoJoinedAnOrganizationMeanwhileGetsPersonalOrg(t *testing.T) {
	svc, store, _ := newTestService()
	// Between the intent's admissibility check and this cycle, user 42 accepted an
	// invitation to a real organization.
	store.orgs[500] = &Organization{ID: 500, PublicID: "org_00000000000001f4", Name: "Acme", Slug: "acme"}
	store.members["500:42"] = &Member{ID: 1, OrganizationID: 500, UserID: 42, Role: RoleMember}

	got, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0)
	if err != nil || got == nil || !got.IsPersonal {
		t.Fatalf("a user who belongs to %q must receive a personal org, got %+v", "acme", got)
	}
	if len(store.orgs) != 2 {
		t.Fatalf("store holds %d orgs, want shared and personal organizations", len(store.orgs))
	}
	// An ARCHIVED ordinary org does not count: the user cannot use it.
	store.orgs[500].ArchivedAt = ptrTime(time.Now())
	if _, err := svc.EnsurePersonalOrganization(context.Background(), testIntentID, 42, 0); err != nil {
		t.Fatalf("an archived organization must not block the personal org: %v", err)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
