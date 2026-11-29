package orgprovisioning

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func testLogger() zerolog.Logger { return zerolog.New(io.Discard) }

// fakeIntents is an in-memory stand-in for auth's intent store. It applies the
// same state machine auth does, so a driver that sends an illegal transition
// fails here the way it would in production.
type fakeIntents struct {
	eligibilityErr error
	byID           map[string]*Intent
	order          []string
	applied        []TransitionRequest
	failWith       map[State]error // error to return for a transition INTO this state
	listErr        error
	// transitionErr, when set, is returned by every Transition call.
	transitionErr error
}

func newFakeIntents(intents ...Intent) *fakeIntents {
	f := &fakeIntents{byID: map[string]*Intent{}, failWith: map[State]error{}}
	for i := range intents {
		copied := intents[i]
		f.byID[copied.ID] = &copied
		f.order = append(f.order, copied.ID)
	}
	return f
}

func (f *fakeIntents) List(_ context.Context, state State, _ int) ([]Intent, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []Intent
	for _, id := range f.order {
		if intent := f.byID[id]; intent != nil && intent.State == state {
			out = append(out, *intent)
		}
	}
	return out, nil
}

func (f *fakeIntents) EnsureIntentForUser(_ context.Context, userID uint) (Intent, error) {
	if f.eligibilityErr != nil {
		return Intent{}, f.eligibilityErr
	}
	for _, intent := range f.byID {
		if intent.OwnerUserID == userID {
			return *intent, nil
		}
	}
	return Intent{}, ErrIntentNotFound
}

func (f *fakeIntents) Transition(_ context.Context, id string, req TransitionRequest) (Intent, error) {
	f.applied = append(f.applied, req)
	if f.transitionErr != nil {
		return Intent{}, f.transitionErr
	}
	if err, scripted := f.failWith[req.State]; scripted {
		return Intent{}, err
	}
	intent, ok := f.byID[id]
	if !ok {
		return Intent{}, ErrIntentNotFound
	}
	if req.ExpectedVersion > 0 && req.ExpectedVersion != intent.StateVersion {
		return Intent{}, ErrVersionConflict
	}
	if err := CheckTransition(intent.State, req.State, req.Reason); err != nil {
		return Intent{}, fmt.Errorf("%w: %w", ErrTransitionNotPermitted, err)
	}
	intent.State = req.State
	intent.Reason = req.Reason
	intent.StateVersion++
	if req.OrganizationID != 0 {
		intent.OrganizationID = req.OrganizationID
	}
	if req.BillingSubjectID != "" {
		intent.BillingSubjectID = req.BillingSubjectID
	}
	return *intent, nil
}

func (f *fakeIntents) state(id string) State {
	if intent := f.byID[id]; intent != nil {
		return intent.State
	}
	return StateUnset
}

func (f *fakeIntents) reason(id string) Reason {
	if intent := f.byID[id]; intent != nil {
		return intent.Reason
	}
	return ReasonNone
}

// fakeProvisioner mimics core's org surfaces, including the slug-keyed
// idempotency the real EnsurePersonalOrganization gets from the unique index.
type fakeProvisioner struct {
	byIntent   map[string]OrgView
	byID       map[uint]OrgView
	nextID     uint
	creates    int
	reconciles int
	createErr  error
	readErr    error
}

func newFakeProvisioner() *fakeProvisioner {
	return &fakeProvisioner{byIntent: map[string]OrgView{}, byID: map[uint]OrgView{}, nextID: 500}
}

// EnsurePersonalOrg mirrors the real service's resolution order: the org the
// intent already names, then the per-intent record, then a create. It counts
// reconciles separately so a test can prove the resume path re-asserts the
// sync work rather than merely confirming the row.
func (f *fakeProvisioner) EnsurePersonalOrg(_ context.Context, intentID string, _ uint, knownOrgID uint) (OrgView, error) {
	if f.createErr != nil {
		return OrgView{}, f.createErr
	}
	if knownOrgID != 0 {
		if view, ok := f.byID[knownOrgID]; ok {
			f.reconciles++
			return view, nil
		}
	}
	if existing, ok := f.byIntent[intentID]; ok {
		f.reconciles++
		return existing, nil
	}
	f.creates++
	view := OrgView{ID: f.nextID, BillingSubjectID: fmt.Sprintf("org_%016x", f.nextID)}
	f.nextID++
	f.byIntent[intentID] = view
	f.byID[view.ID] = view
	return view, nil
}

func (f *fakeProvisioner) OrgByID(_ context.Context, orgID uint) (OrgView, bool, error) {
	if f.readErr != nil {
		return OrgView{}, false, f.readErr
	}
	view, ok := f.byID[orgID]
	return view, ok, nil
}

func (f *fakeProvisioner) archive(orgID uint) {
	view := f.byID[orgID]
	view.Archived = true
	f.byID[orgID] = view
}

type fakeSyncProbe struct {
	pending  map[uint]bool
	rejected map[uint]bool
	err      error
}

func (f *fakeSyncProbe) SyncStateFor(_ context.Context, orgID uint) (bool, bool, error) {
	if f.err != nil {
		return false, false, f.err
	}
	return f.pending[orgID], f.rejected[orgID], nil
}

type fakeSubjects struct {
	admissible map[string]bool
	err        error
}

func (f *fakeSubjects) Admissible(_ context.Context, subjectID string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.admissible[subjectID], nil
}

func requestedIntent(id string) Intent {
	return Intent{
		ID:           id,
		OwnerUserID:  42,
		State:        StateRequested,
		DeadlineAt:   time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC),
		StateVersion: 1,
	}
}

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

var testNow = time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC)

func newTestDriver(intents IntentClient, orgs OrgProvisioner, probe SyncProbe, subjects SubjectProjection) *Driver {
	d := NewDriver(intents, orgs, probe, subjects, 10, testLogger())
	d.SetClock(fixedClock(testNow))
	return d
}

// TestHappyPathReachesActiveInOneCycle: the three steps run in handshake order
// within a cycle, so an intent created this tick can activate this tick once
// its outbox rows have drained.
func TestHappyPathReachesActiveInOneCycle(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	orgs := newFakeProvisioner()
	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)

	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateActive {
		t.Fatalf("state = %q, want ACTIVE", got)
	}
	if orgs.creates != 1 {
		t.Errorf("created %d orgs, want 1", orgs.creates)
	}
	if stats.OrgsCreated != 1 || stats.Advanced != 3 {
		t.Errorf("stats = %+v, want 1 org and 3 advances", stats)
	}
	// Both facts must travel on every forward transition: they are what the
	// activation is checked against.
	for i, req := range intents.applied {
		if req.OrganizationID == 0 || req.BillingSubjectID == "" {
			t.Errorf("transition %d (%s) omitted the org/subject: %+v", i, req.State, req)
		}
		if req.ExpectedVersion == 0 {
			t.Errorf("transition %d (%s) sent no expected_version", i, req.State)
		}
	}
}

// TestMidCrashResumeDoesNotMintASecondOrg is the crash window PP-6/BS-4 care
// about: the org was created and the process died before PROVISIONED_CORE
// landed, so the intent is still REQUESTED with no organization_id. The next
// cycle must reuse the same org.
func TestMidCrashResumeDoesNotMintASecondOrg(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	orgs := newFakeProvisioner()
	// Simulate the crash: the org exists for this intent, the intent does not
	// know about it yet.
	if _, err := orgs.EnsurePersonalOrg(context.Background(), "intent-1", 42, 0); err != nil {
		t.Fatalf("pre-create org: %v", err)
	}
	firstID := orgs.byIntent["intent-1"].ID

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if orgs.creates != 1 {
		t.Fatalf("created %d orgs across the crash, want 1 — a second public_id can never be retired (BS-4/BS-5)", orgs.creates)
	}
	if got := intents.byID["intent-1"].OrganizationID; got != firstID {
		t.Errorf("intent bound org %d, want the pre-existing %d", got, firstID)
	}
}

// TestRetryReusesTheOrgTheIntentAlreadyNames is PP-6's operator retry: a
// revived intent still carries organization_id, and minting a second org would
// give one user two personal orgs with their spend split across both.
func TestRetryReusesTheOrgTheIntentAlreadyNames(t *testing.T) {
	orgs := newFakeProvisioner()
	view, err := orgs.EnsurePersonalOrg(context.Background(), "intent-1", 42, 0)
	if err != nil {
		t.Fatalf("seed org: %v", err)
	}
	revived := requestedIntent("intent-1")
	revived.OrganizationID = view.ID
	revived.BillingSubjectID = view.BillingSubjectID
	intents := newFakeIntents(revived)

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if orgs.creates != 1 {
		t.Errorf("creates = %d, want 1 (the retry must reuse)", orgs.creates)
	}
	if got := intents.state("intent-1"); got != StateActive {
		t.Errorf("state = %q, want ACTIVE", got)
	}
}

// TestIntentNamingAMissingOrgFailsRatherThanReminting: the intent committed to
// an org core no longer has. Re-creating would mint a second public_id for an
// intent that already published one.
func TestIntentNamingAMissingOrgFailsRatherThanReminting(t *testing.T) {
	stale := requestedIntent("intent-1")
	stale.OrganizationID = 9999
	stale.BillingSubjectID = "org_000000000000270f"
	intents := newFakeIntents(stale)
	orgs := newFakeProvisioner()

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED", got)
	}
	if got := intents.reason("intent-1"); got != ReasonCoreInsert {
		t.Errorf("reason = %q, want core_insert", got)
	}
	if orgs.creates != 0 {
		t.Error("must not mint a replacement org")
	}
}

// TestCoreInsertFailureFailsTheIntent pins PP-5's first row.
func TestCoreInsertFailureFailsTheIntent(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	orgs := newFakeProvisioner()
	orgs.createErr = errors.New("unique violation on something else")

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got, want := intents.state("intent-1"), StateFailed; got != want {
		t.Fatalf("state = %q, want %q", got, want)
	}
	if got := intents.reason("intent-1"); got != ReasonCoreInsert {
		t.Errorf("reason = %q, want core_insert", got)
	}
	// core_insert is NOT a revoking reason: PP-6 lets an operator retry it,
	// and the key has to survive that.
	if RevokesKey(StateFailed, ReasonCoreInsert) {
		t.Error("FAILED(core_insert) must not revoke the key")
	}
}

// TestDeadlineClosesTheIntentAsTimeout: PP-5's deadline row. Auth's reaper is
// authoritative, but the driver must not spend work on a dead intent, and
// FAILED(timeout) IS the reason that revokes the key.
func TestDeadlineClosesTheIntentAsTimeout(t *testing.T) {
	expired := requestedIntent("intent-1")
	expired.DeadlineAt = testNow.Add(-time.Minute)
	intents := newFakeIntents(expired)
	orgs := newFakeProvisioner()

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED", got)
	}
	if got := intents.reason("intent-1"); got != ReasonTimeout {
		t.Fatalf("reason = %q, want timeout", got)
	}
	if orgs.creates != 0 {
		t.Error("a dead intent must not cause an org insert")
	}
	if stats.Failed != 1 {
		t.Errorf("stats.Failed = %d, want 1", stats.Failed)
	}
	if !RevokesKey(StateFailed, ReasonTimeout) {
		t.Error("FAILED(timeout) must revoke the key (PP-5)")
	}
}

// TestDeadlineClosesFromEveryPolledState: the reaper must be able to fail an
// intent from any non-terminal state, or a stuck PROVISIONED_BOTH would answer
// 503 forever.
func TestDeadlineClosesFromEveryPolledState(t *testing.T) {
	for _, state := range []State{StateRequested, StateProvisionedCore, StateProvisionedBoth} {
		t.Run(string(state), func(t *testing.T) {
			expired := requestedIntent("intent-1")
			expired.State = state
			expired.OrganizationID = 500
			expired.BillingSubjectID = "org_00000000000001f4"
			expired.DeadlineAt = testNow.Add(-time.Minute)
			intents := newFakeIntents(expired)

			driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
			if _, err := driver.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if got := intents.state("intent-1"); got != StateFailed {
				t.Errorf("state = %q, want FAILED", got)
			}
		})
	}
}

// TestPendingAuthSyncHoldsTheIntentInProvisionedCore: PP-5 says a stuck outbox
// KEEPS the intent in PROVISIONED_CORE and alerts on age — it does not fail it.
func TestPendingAuthSyncHoldsTheIntentInProvisionedCore(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedCore
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{pending: map[uint]bool{500: true}}, nil)
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateProvisionedCore {
		t.Fatalf("state = %q, want it held at PROVISIONED_CORE", got)
	}
	if stats.Skipped != 1 {
		t.Errorf("stats.Skipped = %d, want 1", stats.Skipped)
	}
	if len(intents.applied) != 0 {
		t.Errorf("sent %d transitions while the outbox was still pending", len(intents.applied))
	}
}

// TestPublicIDDivergenceIsAHardStop pins PP-3: a mismatch between core's row
// and the intent is FAILED(public_id_divergence) and never a retry. It is the
// exact corruption BS-3 exists to prevent.
func TestPublicIDDivergenceIsAHardStop(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedCore
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_deadbeefdeadbeef"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED", got)
	}
	if got := intents.reason("intent-1"); got != ReasonPublicIDDivergence {
		t.Errorf("reason = %q, want public_id_divergence", got)
	}
}

// TestArchivedOrgClosesTheIntentPerItsState: an archived org is not
// admissible. The state it closes into differs by where the intent is, and the
// difference is the contract's transition table, not a convenience — BLOCKED
// is reachable only from PROVISIONED_BOTH (where provisioning COMPLETED), so
// from PROVISIONED_CORE the only legal edge is FAILED. That is also the better
// outcome: FAILED(subject_not_admissible) does not revoke the key, so an
// operator who un-archives the org can retry under PP-6.
func TestArchivedOrgClosesTheIntentPerItsState(t *testing.T) {
	for _, tc := range []struct {
		from       State
		wantState  State
		wantRevoke bool
	}{
		{StateProvisionedCore, StateFailed, false},
		{StateProvisionedBoth, StateBlocked, true},
	} {
		t.Run(string(tc.from), func(t *testing.T) {
			intent := requestedIntent("intent-1")
			intent.State = tc.from
			intent.OrganizationID = 500
			intent.BillingSubjectID = "org_00000000000001f4"
			intents := newFakeIntents(intent)
			orgs := newFakeProvisioner()
			orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}
			orgs.archive(500)

			driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
			if _, err := driver.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if got := intents.state("intent-1"); got != tc.wantState {
				t.Fatalf("state = %q, want %q", got, tc.wantState)
			}
			if got := intents.reason("intent-1"); got != ReasonSubjectNotAdmissible {
				t.Errorf("reason = %q, want subject_not_admissible", got)
			}
			if got := RevokesKey(tc.wantState, ReasonSubjectNotAdmissible); got != tc.wantRevoke {
				t.Errorf("RevokesKey(%q) = %v, want %v", tc.wantState, got, tc.wantRevoke)
			}
		})
	}
}

// TestMissingCoreRowBlocksTheIntent: the org that was reported created is
// gone. Not admissible, and no retry fixes it.
func TestMissingCoreRowBlocksTheIntent(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedBoth
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)

	driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateBlocked {
		t.Errorf("state = %q, want BLOCKED", got)
	}
}

// TestUnreadableBillingProjectionHoldsAtProvisionedBoth: PP-5 keeps the intent
// at PROVISIONED_BOTH and alerts on age when billing is unreachable. The key
// stays 503, which is the honest answer.
func TestUnreadableBillingProjectionHoldsAtProvisionedBoth(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedBoth
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, &fakeSubjects{err: errors.New("billing down")})
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateProvisionedBoth {
		t.Fatalf("state = %q, want it held", got)
	}
	if stats.Skipped != 1 {
		t.Errorf("stats.Skipped = %d, want 1", stats.Skipped)
	}
}

// TestNonAdmissibleSubjectBlocksActivation: the projection says the subject is
// not admissible, so the key must never activate against it.
func TestNonAdmissibleSubjectBlocksActivation(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedBoth
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, &fakeSubjects{admissible: map[string]bool{}})
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateBlocked {
		t.Errorf("state = %q, want BLOCKED", got)
	}
}

// TestAuthRefusesTheTransition: a 422 is permanent and a driver bug. The
// driver must not retry it — and "not retry" has to mean a DURABLE state
// change, not just a log line. Left in REQUESTED the intent would be listed
// again on the very next tick and the same refused command rebuilt forever,
// paging every interval. So it is quarantined into FAILED(auth_permanent),
// which is a legal edge from every polled state.
func TestAuthRefusesTheTransition(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	intents.failWith[StateProvisionedCore] = fmt.Errorf("%w: nope", ErrTransitionNotPermitted)
	orgs := newFakeProvisioner()

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce should not fail the cycle on a permanent refusal: %v", err)
	}
	if stats.PermanentDrops != 1 {
		t.Errorf("stats.PermanentDrops = %d, want 1", stats.PermanentDrops)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED — a permanent refusal must be durably closed", got)
	}
	if got := intents.reason("intent-1"); got != ReasonAuthPermanent {
		t.Errorf("reason = %q, want auth_permanent", got)
	}
	// FAILED(auth_permanent) must NOT revoke the key: PP-6 lets an operator
	// retry it once the driver bug is fixed.
	if RevokesKey(StateFailed, ReasonAuthPermanent) {
		t.Error("FAILED(auth_permanent) must not revoke the key")
	}

	// The quarantine has to actually stop the loop: a second cycle finds
	// nothing to do, because FAILED is not a polled state.
	stats, err = driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second cycle: %v", err)
	}
	if stats.Examined != 0 {
		t.Errorf("stats.Examined = %d on the next cycle, want 0 — the refusal must not be re-sent", stats.Examined)
	}
}

// TestSubjectDivergenceIsQuarantinedAsPublicIDDivergence: PP-3's hard stop
// reported by auth. Same reasoning as above — it must reach a durable state, and
// the reason must name the corruption rather than a generic failure.
func TestSubjectDivergenceIsQuarantinedAsPublicIDDivergence(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	intents.failWith[StateProvisionedCore] = fmt.Errorf("%w: two answers", ErrSubjectDivergence)

	driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED", got)
	}
	if got := intents.reason("intent-1"); got != ReasonPublicIDDivergence {
		t.Errorf("reason = %q, want public_id_divergence", got)
	}
}

// TestAuthPermanentRejectionOfTheSyncEventsFailsTheIntent covers PP-5's
// "auth rejects the org permanently -> FAILED(auth_permanent), page" row.
//
// The subtlety is why the probe reports `rejected` at all: a permanently-
// refused outbox event is marked DISPATCHED (with last_error), so it is not
// pending — and reading "not pending" as success would advance the intent to
// PROVISIONED_BOTH on an auth side that never accepted the org. That is exactly
// the "absence of an error" gate PP-3 forbids.
func TestAuthPermanentRejectionOfTheSyncEventsFailsTheIntent(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedCore
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{rejected: map[uint]bool{500: true}}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateFailed {
		t.Fatalf("state = %q, want FAILED", got)
	}
	if got := intents.reason("intent-1"); got != ReasonAuthPermanent {
		t.Errorf("reason = %q, want auth_permanent", got)
	}
}

// TestResumeReconcilesTheSyncWork: the resume path must RE-ASSERT the
// org.upsert snapshot and the owner grant, not merely confirm the row exists.
// An org whose snapshot enqueue failed is invisible to auth, so PP-3's
// read-back could never pass and the intent would sit until its deadline.
func TestResumeReconcilesTheSyncWork(t *testing.T) {
	orgs := newFakeProvisioner()
	view, err := orgs.EnsurePersonalOrg(context.Background(), "intent-1", 42, 0)
	if err != nil {
		t.Fatalf("seed org: %v", err)
	}
	resumed := requestedIntent("intent-1")
	resumed.OrganizationID = view.ID
	resumed.BillingSubjectID = view.BillingSubjectID
	intents := newFakeIntents(resumed)

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if orgs.reconciles == 0 {
		t.Error("the resume path must reconcile the org, not just read it")
	}
	if orgs.creates != 1 {
		t.Errorf("creates = %d, want 1 (the seed only)", orgs.creates)
	}
}

// TestIncompleteOrgHoldsTheIntentInsteadOfFailingIt: a failure AFTER the row
// exists must not be reported as FAILED(core_insert), which asserts that no row
// and no wallet exist (PP-7). PP-5 keeps such an intent in flight and alerts on
// age.
func TestIncompleteOrgHoldsTheIntentInsteadOfFailingIt(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	orgs := newFakeProvisioner()
	orgs.createErr = fmt.Errorf("%w: snapshot enqueue failed", ErrOrgIncomplete)

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := intents.state("intent-1"); got != StateRequested {
		t.Fatalf("state = %q, want it held at REQUESTED", got)
	}
	if stats.Skipped != 1 {
		t.Errorf("stats.Skipped = %d, want 1", stats.Skipped)
	}
	if len(intents.applied) != 0 {
		t.Errorf("sent %d transitions for an incomplete org", len(intents.applied))
	}
}

// TestVersionConflictIsReReadNotRetried: a 409 means the state the command
// assumed is gone. Blind-retrying would apply a decision made against a stale
// view.
func TestVersionConflictIsReReadNotRetried(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	intents.failWith[StateProvisionedCore] = fmt.Errorf("%w: raced", ErrVersionConflict)

	driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
	stats, err := driver.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.Conflicts != 1 {
		t.Errorf("stats.Conflicts = %d, want 1", stats.Conflicts)
	}
	if len(intents.applied) != 1 {
		t.Errorf("sent %d transitions, want exactly 1 (no blind retry)", len(intents.applied))
	}
}

// TestTransientTransitionFailureEndsTheCycle: the next tick must resume from
// the same intent rather than marching past it.
func TestTransientTransitionFailureEndsTheCycle(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"), requestedIntent("intent-2"))
	intents.transitionErr = errors.New("connection refused")

	driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err == nil {
		t.Fatal("expected the cycle to fail on a transient error")
	}
	if len(intents.applied) != 1 {
		t.Errorf("attempted %d transitions, want 1 — the cycle must stop at the first transient failure", len(intents.applied))
	}
}

// TestListFailureEndsTheCycle: a persistent auth outage must not look like an
// empty queue.
func TestListFailureEndsTheCycle(t *testing.T) {
	intents := newFakeIntents()
	intents.listErr = errors.New("auth unreachable")

	driver := newTestDriver(intents, newFakeProvisioner(), &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err == nil {
		t.Fatal("expected the cycle to fail when the list call fails")
	}
}

// TestSyncProbeFailureEndsTheCycle: an unreadable probe must not be treated as
// "backlog drained", which would advance the intent on no evidence.
func TestSyncProbeFailureEndsTheCycle(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedCore
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.byID[500] = OrgView{ID: 500, BillingSubjectID: "org_00000000000001f4"}

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{err: errors.New("db down")}, nil)
	if _, err := driver.RunOnce(context.Background()); err == nil {
		t.Fatal("expected the cycle to fail when the sync probe fails")
	}
	if got := intents.state("intent-1"); got != StateProvisionedCore {
		t.Errorf("state = %q, want it held", got)
	}
}

// TestCoreReadBackFailureEndsTheCycle: a failed READ is not a missing row.
// Conflating them would close a live intent as not-admissible on a transient
// database error.
func TestCoreReadBackFailureEndsTheCycle(t *testing.T) {
	intent := requestedIntent("intent-1")
	intent.State = StateProvisionedCore
	intent.OrganizationID = 500
	intent.BillingSubjectID = "org_00000000000001f4"
	intents := newFakeIntents(intent)
	orgs := newFakeProvisioner()
	orgs.readErr = errors.New("db down")

	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	if _, err := driver.RunOnce(context.Background()); err == nil {
		t.Fatal("expected the cycle to fail when the core read-back fails")
	}
	if got := intents.state("intent-1"); got != StateProvisionedCore {
		t.Errorf("state = %q, want it held", got)
	}
	if len(intents.applied) != 0 {
		t.Errorf("sent %d transitions on an unreadable view", len(intents.applied))
	}
}

// TestUnconfiguredDriverIsANoOp: the job constructs the driver
// unconditionally, so an unwired one must be harmless.
func TestUnconfiguredDriverIsANoOp(t *testing.T) {
	driver := NewDriver(nil, nil, nil, nil, 0, testLogger())
	if driver.Configured() {
		t.Fatal("a driver with no client or provisioner must not report configured")
	}
	stats, err := driver.RunOnce(context.Background())
	if err != nil || stats.Examined != 0 {
		t.Fatalf("RunOnce = (%+v, %v), want a clean no-op", stats, err)
	}
}

// TestTransitionTableMatchesTheContract pins §2.2's table so a future edit has
// to be deliberate. Auth enforces the same table; a divergence here would mean
// the driver sends commands auth answers 422.
func TestTransitionTableMatchesTheContract(t *testing.T) {
	want := map[State][]State{
		StateRequested:       {StateProvisionedCore, StateFailed},
		StateProvisionedCore: {StateProvisionedBoth, StateFailed},
		StateProvisionedBoth: {StateActive, StateBlocked, StateFailed},
		StateActive:          {StateBlocked},
		StateBlocked:         {},
		StateFailed:          {StateRequested, StateAbandoned},
		StateAbandoned:       {},
	}
	for _, state := range AllStates() {
		expected, ok := want[state]
		if !ok {
			t.Fatalf("state %q has no expectation — a new state must declare its edges", state)
		}
		for _, to := range AllStates() {
			legal := false
			for _, candidate := range expected {
				if candidate == to {
					legal = true
					break
				}
			}
			reason := ReasonNone
			if to == StateFailed || to == StateBlocked || to == StateAbandoned {
				reason = ReasonTimeout
			}
			err := CheckTransition(state, to, reason)
			if legal && err != nil {
				t.Errorf("CheckTransition(%q -> %q) = %v, want legal", state, to, err)
			}
			if !legal && err == nil {
				t.Errorf("CheckTransition(%q -> %q) = nil, want refused", state, to)
			}
		}
	}
	if !Terminal(StateBlocked) || !Terminal(StateAbandoned) {
		t.Error("BLOCKED and ABANDONED must be terminal")
	}
	if Terminal(StateFailed) {
		t.Error("FAILED must NOT be terminal — PP-6 allows an operator retry")
	}
}

// TestTerminalTransitionsRequireAReason pins PP-5: "failed" with no reason is
// indistinguishable from a bug, and a reason on a forward step would read as
// "this went wrong".
func TestTerminalTransitionsRequireAReason(t *testing.T) {
	if err := CheckTransition(StateRequested, StateFailed, ReasonNone); !errors.Is(err, ErrReasonRequired) {
		t.Errorf("FAILED with no reason = %v, want ErrReasonRequired", err)
	}
	if err := CheckTransition(StateRequested, StateProvisionedCore, ReasonTimeout); !errors.Is(err, ErrReasonInvalid) {
		t.Errorf("forward step with a reason = %v, want ErrReasonInvalid", err)
	}
	if err := CheckTransition(StateRequested, StateFailed, Reason("made_up")); !errors.Is(err, ErrReasonInvalid) {
		t.Errorf("reason outside the closed set = %v, want ErrReasonInvalid", err)
	}
}

// TestRevokesKeyIsReasonSensitive is the asymmetry a naive driver gets wrong:
// FAILED revokes ONLY for timeout, because PP-6 lets an operator retry every
// other FAILED intent and the key has to survive it.
func TestRevokesKeyIsReasonSensitive(t *testing.T) {
	for _, tc := range []struct {
		state  State
		reason Reason
		want   bool
	}{
		{StateFailed, ReasonTimeout, true},
		{StateFailed, ReasonCoreInsert, false},
		{StateFailed, ReasonAuthPermanent, false},
		{StateFailed, ReasonPublicIDDivergence, false},
		{StateBlocked, ReasonSubjectNotAdmissible, true},
		{StateAbandoned, ReasonTimeout, true},
		{StateActive, ReasonNone, false},
		{StateProvisionedBoth, ReasonNone, false},
	} {
		if got := RevokesKey(tc.state, tc.reason); got != tc.want {
			t.Errorf("RevokesKey(%q, %q) = %v, want %v", tc.state, tc.reason, got, tc.want)
		}
	}
}
