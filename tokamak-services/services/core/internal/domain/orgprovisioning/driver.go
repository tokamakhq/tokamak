package orgprovisioning

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
)

// Intent is core's view of one provisioning intent, decoded from auth's
// internal API.
type Intent struct {
	Memberships []OnboardingMembership
	ID          string
	OwnerUserID uint
	State       State
	Reason      Reason
	// OrganizationID / BillingSubjectID are set from PROVISIONED_CORE onward
	// and never rewritten (PP-6: a retry reuses the same org row, so it must
	// never mint a second public_id).
	OrganizationID   uint
	BillingSubjectID string
	DeadlineAt       time.Time
	// StateVersion is echoed back as expected_version to make the transition
	// conditional. Without it two concurrent drivers can both apply a
	// transition and the second silently wins.
	StateVersion int64
}

type OnboardingMembership struct {
	ID         uint
	Role       string
	IsPersonal bool
}

// TransitionRequest is one command sent to auth's transition endpoint.
type TransitionRequest struct {
	State            State
	Reason           Reason
	ExpectedVersion  int64
	OrganizationID   uint
	BillingSubjectID string
}

// Errors the IntentClient maps auth's response codes onto. The driver branches
// on all four, and conflating any two of them is a real defect:
//
//   - ErrIntentNotFound (404): permanent. Drop.
//   - ErrVersionConflict (409): someone else advanced it. RE-READ next cycle;
//     never blind-retry, because the state the command assumed is gone.
//   - ErrTransitionNotPermitted (422 transition_not_permitted): permanent, and
//     a DRIVER BUG. Alert; retrying reproduces it forever.
//   - ErrSubjectDivergence (422 subject_divergence): PP-3's public_id
//     divergence. A P1 and a hard stop — this is the corruption BS-3 exists to
//     prevent, and a retry would either paper over it or attribute a key to
//     the wrong payer.
var (
	ErrIntentNotFound         = errors.New("orgprovisioning: intent not found")
	ErrProvisionerUnavailable = errors.New("orgprovisioning: organization provisioner is not wired")

	// ErrOrgIncomplete reports that the personal org ROW EXISTS but the work
	// around it (the org.upsert snapshot, the owner grant) did not finish.
	//
	// Distinct from a plain error because the two demand opposite handling: a
	// failed INSERT is PP-5's FAILED(core_insert) and asserts that no row and
	// no wallet exist, whereas this says the row is there and the handshake
	// should be RETRIED, not failed. Collapsing them mislabels a live org as
	// never-created, which is the PP-5a class of defect.
	ErrOrgIncomplete = errors.New("orgprovisioning: personal org exists but its sync work is incomplete")

	// ErrOrgReadFailed is a TRANSIENT failure to read core's own org row, and it
	// is separate from every other error ensureOrg can return because it must not
	// be terminal.
	//
	// The pre-check read below runs on a PP-6 retry, when the intent already
	// names an org. A DB blip there used to fall into handleRequested's generic
	// `case err != nil` and terminalize the intent as FAILED(core_insert) — a
	// state whose own documentation asserts that NO core row was written and
	// therefore no wallet can exist (PP-7). Both halves of that are false when
	// the org already exists and we merely failed to look at it, so an operator
	// would go hunting for a missing row that is present.
	//
	// The structurally identical read in handleProvisionedCore already treats
	// this as transient and simply ends the cycle. This makes the two agree.
	ErrOrgReadFailed          = errors.New("orgprovisioning: could not read core's org row")
	ErrVersionConflict        = errors.New("orgprovisioning: intent was modified concurrently")
	ErrTransitionNotPermitted = errors.New("orgprovisioning: auth refused the transition")
	ErrSubjectDivergence      = errors.New("orgprovisioning: auth reports a different org or billing subject for this intent")
)

// IntentClient is the port over auth's three internal intent endpoints.
// Implemented by the HTTP client in infra/auth.
type IntentClient interface {
	EnsureIntentForUser(ctx context.Context, userID uint) (Intent, error)
	// List returns intents in one state, oldest deadline first.
	List(ctx context.Context, state State, limit int) ([]Intent, error)
	// Transition applies one state change and returns the updated intent.
	Transition(ctx context.Context, id string, req TransitionRequest) (Intent, error)
}

// OrgView is the subset of a core organization the handshake needs.
type OrgView struct {
	ID uint
	// BillingSubjectID is organizations.public_id (BS-1).
	BillingSubjectID string
	// Archived mirrors archived_at IS NOT NULL. An archived org is not
	// admissible (contract §1.3), so activating a key against it is refused.
	Archived bool
}

// OrgProvisioner is the port over core's own organization surfaces.
type OrgProvisioner interface {
	// EnsurePersonalOrg returns the personal org for the intent, creating it
	// on first call and RECONCILING it on every later call.
	//
	// It MUST be idempotent on intentID: a retry after a crash between the
	// create and the PROVISIONED_CORE transition must return the SAME org,
	// never mint a second public_id (PP-4, PP-6, BS-4).
	//
	// "Reconciling" is load-bearing and not just a word for the lookup. The
	// crash window covers more than the org row: the create path also enqueues
	// the org.upsert snapshot and the owner grant, and a crash between any two
	// of those leaves work undone that nothing else will pick up. So every
	// call — including one that finds an existing row — must re-assert the
	// snapshot and the grant. Both are idempotent on the receiving side.
	//
	// knownOrgID, when non-zero, is the org the INTENT already names (a PP-6
	// operator retry, or a resumed handshake). The implementation must reuse
	// exactly that row rather than resolving one itself.
	EnsurePersonalOrg(ctx context.Context, intentID string, ownerUserID uint, knownOrgID uint) (OrgView, error)
	// OrgByID reads back core's own row for the PP-3 read-back. found=false
	// means the row is gone.
	OrgByID(ctx context.Context, orgID uint) (view OrgView, found bool, err error)
}

// SyncProbe reports the delivery state of core's auth-sync events for an org.
//
// It is how core establishes the AUTH half of PP-3's read-back without
// querying auth's tables. Auth applies the mirror row, the membership and the
// org/owner grant in ONE transaction per event, so an event that left the
// outbox successfully was materialized.
//
// IT IS NOT A FULL POSITIVE READ-BACK, and the shortfall is named rather than
// hidden. What it cannot see: a membership or owner grant REMOVED after
// delivery, and anything about auth's state that core never sent. What it now
// does see, because getting this wrong would have been a false pass: an event
// that was marked dispatched WITH an error, i.e. auth PERMANENTLY REJECTED it.
// Before `Rejected` existed, such a row was simply "not pending" and the
// driver read it as success — the exact "absence of an error" reasoning PP-3
// forbids.
//
// The complete fix is an auth endpoint that positively affirms
// mirror+membership+owner-grant for an org. A2b's activation path performs
// that read-back on auth's own side and refuses with a retryable error, which
// is the backstop for what this probe cannot prove.
type SyncProbe interface {
	// SyncStateFor reports whether events for the org are still awaiting
	// delivery, and whether any were permanently rejected by auth.
	SyncStateFor(ctx context.Context, orgID uint) (pending bool, rejected bool, err error)
}

// SubjectProjection is billing's side of PP-3's third read-back: the subject
// exists with state ACTIVE and a wallet row.
//
// Nil until B2 ships, which the contract explicitly permits — "until B2 ships
// this step is vacuously true". It is a port rather than a TODO so that
// wiring B2 in is one constructor argument and cannot be forgotten: with it
// nil the driver logs that it is activating without a billing read-back, so
// the gap is visible in production rather than only in this comment.
type SubjectProjection interface {
	// Admissible reports whether the subject is projected and admissible.
	Admissible(ctx context.Context, billingSubjectID string) (bool, error)
}

// Stats counts one cycle's work, for logs and tests.
type Stats struct {
	Examined       int
	OrgsCreated    int
	Advanced       int
	Failed         int
	Blocked        int
	Conflicts      int
	Skipped        int
	PermanentDrops int
}

// Driver polls auth for actionable intents and drives each forward as the
// facts become durable. One cycle per RunOnce; the job calls it on a tick.
//
// It is a POLLING driver rather than a synchronous call chain because the
// facts it waits on are produced by two other loops (the auth-sync dispatcher
// and, later, billing's consumer) and because a crash mid-handshake must be
// resumable from durable state alone. Every step is therefore derived from
// the intent's state plus a read-back, never from anything held in memory
// across cycles.
type Driver struct {
	client    IntentClient
	orgs      OrgProvisioner
	sync      SyncProbe
	subjects  SubjectProjection
	batchSize int
	log       zerolog.Logger
	now       func() time.Time
}

// NewDriver builds the driver. subjects may be nil until B2 ships.
func NewDriver(
	client IntentClient,
	orgs OrgProvisioner,
	syncProbe SyncProbe,
	subjects SubjectProjection,
	batchSize int,
	log zerolog.Logger,
) *Driver {
	if batchSize <= 0 {
		batchSize = 25
	}
	return &Driver{
		client:    client,
		orgs:      orgs,
		sync:      syncProbe,
		subjects:  subjects,
		batchSize: batchSize,
		log:       log,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the driver's clock. Tests only.
func (d *Driver) SetClock(now func() time.Time) {
	if d != nil && now != nil {
		d.now = now
	}
}

// Configured reports whether the driver has everything it needs to run.
func (d *Driver) Configured() bool {
	return d != nil && d.client != nil && d.orgs != nil
}

// RunOnce drives one cycle over the three actionable states, in handshake
// order so an intent created this cycle can reach ACTIVE in the same cycle
// once its outbox row has been dispatched.
func (d *Driver) RunOnce(ctx context.Context) (Stats, error) {
	stats := Stats{}
	if !d.Configured() {
		return stats, nil
	}
	for _, step := range []struct {
		state  State
		handle func(context.Context, Intent, *Stats) error
	}{
		{StateRequested, d.handleRequested},
		{StateProvisionedCore, d.handleProvisionedCore},
		{StateProvisionedBoth, d.handleProvisionedBoth},
	} {
		intents, err := d.client.List(ctx, step.state, d.batchSize)
		if err != nil {
			// Transient by construction: the client only returns an error for
			// something a later cycle can retry. Stop the cycle rather than
			// skipping ahead, so a persistent auth outage does not look like
			// an empty queue.
			return stats, fmt.Errorf("orgprovisioning: list %s: %w", step.state, err)
		}
		for _, intent := range intents {
			stats.Examined++
			if err := d.step(ctx, intent, step.handle, &stats); err != nil {
				return stats, err
			}
		}
	}
	return stats, nil
}

// step applies one intent's handler, first closing out anything past its
// deadline.
func (d *Driver) step(ctx context.Context, intent Intent, handle func(context.Context, Intent, *Stats) error, stats *Stats) error {
	// PP-5's deadline. Auth's own reaper is AUTHORITATIVE for this — it also
	// revokes the keys — so this check is an early close, not the mechanism.
	// It exists because the driver is about to spend work (an org insert, two
	// read-backs) on an intent that is already dead, and because a
	// FAILED(timeout) that auth's reaper has already applied is answered as a
	// same-state no-op rather than an error.
	if !intent.DeadlineAt.IsZero() && d.now().After(intent.DeadlineAt) {
		d.log.Warn().
			Str("intent_id", intent.ID).
			Str("state", string(intent.State)).
			Time("deadline_at", intent.DeadlineAt).
			Msg("provisioning intent past its deadline; closing as FAILED(timeout)")
		return d.transition(ctx, intent, TransitionRequest{
			State:           StateFailed,
			Reason:          ReasonTimeout,
			ExpectedVersion: intent.StateVersion,
		}, stats)
	}
	return handle(ctx, intent, stats)
}

// handleRequested is step 1 of the handshake: make the core org exist, then
// report PROVISIONED_CORE with both the numeric id and the minted subject.
func (d *Driver) handleRequested(ctx context.Context, intent Intent, stats *Stats) error {
	view, created, err := d.ensureOrg(ctx, intent)
	switch {
	case errors.Is(err, ErrOrgReadFailed):
		// We could not READ the org, which says nothing about whether it exists.
		// End the cycle and let the next poll try again, exactly as
		// handleProvisionedCore does with the same read.
		stats.Skipped++
		d.log.Warn().Err(err).Str("intent_id", intent.ID).
			Msg("could not read core's org row; holding the intent at REQUESTED for the next cycle")
		return nil
	case errors.Is(err, ErrOrgIncomplete):
		// The org row EXISTS but the work around it did not finish (the
		// snapshot enqueue or the owner grant failed). PP-5 is explicit that a
		// created core row awaiting its auth side stays in flight and alerts on
		// AGE — it does not become FAILED(core_insert), which asserts that no
		// row was written and that no wallet can exist (PP-7).
		//
		// Reporting core_insert here would be the PP-5a class of defect: a
		// state that says the opposite of what happened, sending an operator
		// looking for a missing row that is in fact present.
		stats.Skipped++
		d.log.Warn().Err(err).Str("intent_id", intent.ID).
			Msg("personal org exists but its sync work is incomplete; holding the intent at REQUESTED for the next cycle")
		return nil
	case err != nil:
		// A synchronous insert failure is PP-5's FAILED(core_insert). No auth
		// row was written (core is first), so no wallet exists either (PP-7).
		d.log.Error().Err(err).Str("intent_id", intent.ID).
			Msg("core org insert failed for provisioning intent")
		return d.transition(ctx, intent, TransitionRequest{
			State:           StateFailed,
			Reason:          ReasonCoreInsert,
			ExpectedVersion: intent.StateVersion,
		}, stats)
	}
	if created {
		stats.OrgsCreated++
	}
	// Both facts travel: they are what the later activation is checked
	// against, and sending only the id would leave PP-3's read-back with
	// nothing to compare public_ids to.
	return d.transition(ctx, intent, TransitionRequest{
		State:            StateProvisionedCore,
		ExpectedVersion:  intent.StateVersion,
		OrganizationID:   view.ID,
		BillingSubjectID: view.BillingSubjectID,
	}, stats)
}

// ensureOrg resolves the intent's org, reusing an existing one when the intent
// already names it.
//
// The reuse branch is what makes an operator retry (PP-6) safe: a FAILED
// intent revived to REQUESTED still carries organization_id, and minting a
// second org for it would give one user two personal orgs whose public_ids can
// never be retired (BS-4/BS-5). It is also the mid-crash resume path for the
// window between the org insert and the PROVISIONED_CORE transition — there,
// organization_id is still unset, and idempotency comes from
// EnsurePersonalOrg being keyed on the intent id.
func (d *Driver) ensureOrg(ctx context.Context, intent Intent) (OrgView, bool, error) {
	current, err := d.client.EnsureIntentForUser(ctx, intent.OwnerUserID)
	if err != nil {
		return OrgView{}, false, fmt.Errorf("%w: eligibility read: %w", ErrOrgReadFailed, err)
	}
	if current.ID != intent.ID {
		return OrgView{}, false, ErrVersionConflict
	}
	if intent.OrganizationID != 0 {
		// Confirm the named row still exists BEFORE handing it to the
		// provisioner, so "core no longer has it" is reported as itself rather
		// than as whatever the reconcile happens to fail with.
		if _, found, err := d.orgs.OrgByID(ctx, intent.OrganizationID); err != nil {
			// Transient, and explicitly NOT core_insert — see ErrOrgReadFailed.
			return OrgView{}, false, fmt.Errorf("%w: intent %s, organization %d: %w",
				ErrOrgReadFailed, intent.ID, intent.OrganizationID, err)
		} else if !found {
			// The intent names an org core no longer has. Re-creating would
			// mint a second public_id for an intent that already committed to
			// one, so this is a hard failure rather than a silent re-mint.
			return OrgView{}, false, fmt.Errorf("intent %s names organization %d, which core does not have",
				intent.ID, intent.OrganizationID)
		}
	}
	// One call for both the create and the resume path. The provisioner
	// RECONCILES on every call — re-asserting the org.upsert snapshot and the
	// owner grant — so a crash anywhere in the original create is repaired
	// here rather than leaving the auth side permanently short of the facts it
	// needs to satisfy PP-3.
	view, err := d.orgs.EnsurePersonalOrg(ctx, intent.ID, intent.OwnerUserID, intent.OrganizationID)
	if err != nil {
		return OrgView{}, false, err
	}
	return view, intent.OrganizationID == 0, nil
}

// handleProvisionedCore is step 4: read back both views and, when they agree,
// advance to PROVISIONED_BOTH.
func (d *Driver) handleProvisionedCore(ctx context.Context, intent Intent, stats *Stats) error {
	view, found, err := d.orgs.OrgByID(ctx, intent.OrganizationID)
	if err != nil {
		return fmt.Errorf("orgprovisioning: read back org %d: %w", intent.OrganizationID, err)
	}
	if !found {
		// The org that was reported as created is gone. Not admissible, and
		// not something a retry fixes.
		return d.notAdmissible(ctx, intent, stats, "core organization row is missing")
	}
	if view.BillingSubjectID != intent.BillingSubjectID {
		// PP-3's hard stop. This is the exact corruption BS-3 exists to
		// prevent: two views disagreeing about which org a key will bill.
		d.log.Error().
			Str("intent_id", intent.ID).
			Uint("organization_id", intent.OrganizationID).
			Str("core_billing_subject_id", view.BillingSubjectID).
			Str("intent_billing_subject_id", intent.BillingSubjectID).
			Msg("P1: public_id divergence between core and the provisioning intent; not retrying")
		return d.transition(ctx, intent, TransitionRequest{
			State:           StateFailed,
			Reason:          ReasonPublicIDDivergence,
			ExpectedVersion: intent.StateVersion,
		}, stats)
	}
	if view.Archived {
		return d.notAdmissible(ctx, intent, stats, "core organization is archived")
	}
	// The auth-side half of the read-back. See SyncProbe for exactly what this
	// establishes and what it does not.
	pending, rejected, err := d.syncState(ctx, intent.OrganizationID)
	if err != nil {
		return fmt.Errorf("orgprovisioning: probe auth sync backlog for org %d: %w", intent.OrganizationID, err)
	}
	if rejected {
		// PP-5: "auth rejects the org (e.g. owner_floor 409) -> permanent
		// rejection recorded in the outbox -> FAILED(auth_permanent) -> PAGE".
		// A fresh personal org cannot legitimately violate the owner floor, so
		// this is a bug, not load.
		//
		// This branch is why SyncProbe reports `rejected` separately from
		// `pending`: a permanently-rejected event is marked dispatched, so it
		// is NOT pending, and treating "not pending" as success would advance
		// the intent to PROVISIONED_BOTH on an auth side that never received
		// the org.
		d.log.Error().
			Str("intent_id", intent.ID).
			Uint("organization_id", intent.OrganizationID).
			Msg("PAGE: auth permanently rejected this org's sync events; failing the provisioning intent")
		return d.transition(ctx, intent, TransitionRequest{
			State:           StateFailed,
			Reason:          ReasonAuthPermanent,
			ExpectedVersion: intent.StateVersion,
		}, stats)
	}
	if pending {
		// Not a failure: PP-5 says a stuck outbox keeps the intent in
		// PROVISIONED_CORE and alerts on AGE, which auth's deadline covers.
		stats.Skipped++
		d.log.Debug().Str("intent_id", intent.ID).Uint("organization_id", intent.OrganizationID).
			Msg("auth sync backlog still pending; leaving intent in PROVISIONED_CORE")
		return nil
	}
	return d.transition(ctx, intent, TransitionRequest{
		State:            StateProvisionedBoth,
		ExpectedVersion:  intent.StateVersion,
		OrganizationID:   view.ID,
		BillingSubjectID: view.BillingSubjectID,
	}, stats)
}

// handleProvisionedBoth is step 5: activate once billing's projection exists.
func (d *Driver) handleProvisionedBoth(ctx context.Context, intent Intent, stats *Stats) error {
	view, found, err := d.orgs.OrgByID(ctx, intent.OrganizationID)
	if err != nil {
		return fmt.Errorf("orgprovisioning: read back org %d: %w", intent.OrganizationID, err)
	}
	if !found {
		return d.notAdmissible(ctx, intent, stats, "core organization row is missing")
	}
	// Re-checked here and not only at PROVISIONED_CORE: an org can be archived
	// between the two steps, and activating a key against a non-admissible
	// subject is exactly what BLOCKED exists for.
	if view.Archived {
		return d.notAdmissible(ctx, intent, stats, "core organization is archived")
	}
	if view.BillingSubjectID != intent.BillingSubjectID {
		d.log.Error().
			Str("intent_id", intent.ID).
			Str("core_billing_subject_id", view.BillingSubjectID).
			Str("intent_billing_subject_id", intent.BillingSubjectID).
			Msg("P1: public_id divergence at activation; not retrying")
		return d.transition(ctx, intent, TransitionRequest{
			State:           StateFailed,
			Reason:          ReasonPublicIDDivergence,
			ExpectedVersion: intent.StateVersion,
		}, stats)
	}
	admissible, known, err := d.subjectAdmissible(ctx, intent.BillingSubjectID)
	if err != nil {
		// Billing unreachable: PP-5 keeps the intent in PROVISIONED_BOTH and
		// alerts on age. The key stays 503, which is the honest answer.
		stats.Skipped++
		d.log.Warn().Err(err).Str("intent_id", intent.ID).
			Msg("billing subject projection unreadable; leaving intent in PROVISIONED_BOTH")
		return nil
	}
	if known && !admissible {
		return d.notAdmissible(ctx, intent, stats, "billing subject is not admissible")
	}
	return d.transition(ctx, intent, TransitionRequest{
		State:            StateActive,
		ExpectedVersion:  intent.StateVersion,
		OrganizationID:   view.ID,
		BillingSubjectID: view.BillingSubjectID,
	}, stats)
}

func (d *Driver) syncState(ctx context.Context, orgID uint) (pending bool, rejected bool, err error) {
	if d.sync == nil {
		// Unwired: treat the backlog as drained. Honest for a deployment
		// without the probe, and auth's own activation read-back is the
		// backstop that keeps a premature PROVISIONED_BOTH from becoming a
		// premature ACTIVE. Wire ordering makes this unreachable in the real
		// graph — the outbox repository always implements it.
		return false, false, nil
	}
	return d.sync.SyncStateFor(ctx, orgID)
}

// subjectAdmissible reports (admissible, known, err). known=false means there
// is no projection to consult, which the contract makes vacuously passing
// until B2 ships.
func (d *Driver) subjectAdmissible(ctx context.Context, subjectID string) (bool, bool, error) {
	if d.subjects == nil {
		// PP-3 gates activation on THREE positive read-backs; this is the
		// third, and there is nothing to read it from until B2 ships the
		// subject projection. The contract permits that explicitly ("until B2
		// ships this step is vacuously true"), but it does mean a key can
		// reach ACTIVE with no confirmed wallet — so it is logged PER
		// ACTIVATION, with the subject, not once per process. An auditor
		// asking "which credentials were activated without a billing
		// read-back?" needs one line per credential, not one line per boot.
		d.log.Warn().
			Str("billing_subject_id", subjectID).
			Msg("activating without the PP-3 billing read-back: no subject projection is wired (expected until B2 ships)")
		return true, false, nil
	}
	admissible, err := d.subjects.Admissible(ctx, subjectID)
	if err != nil {
		return false, false, err
	}
	return admissible, true, nil
}

// notAdmissible closes an intent whose subject cannot be billed, choosing the
// state the transition table actually admits from where the intent is.
//
// The two differ, and the difference is the contract's, not a convenience:
// §2.2 reaches BLOCKED only from PROVISIONED_BOTH and ACTIVE, because BLOCKED
// means "provisioning COMPLETED but the subject is not admissible". From
// PROVISIONED_CORE nothing has completed, so the only legal edge is FAILED —
// and FAILED(subject_not_admissible) is the better outcome anyway: it does not
// revoke the key (RevokesKey is reason-sensitive), so an operator who
// un-archives the org can retry the intent back to REQUESTED under PP-6 and
// the user's key survives it.
//
// From PROVISIONED_BOTH, BLOCKED is both legal and required: the key is about
// to be bound to a subject that will never admit it, and PP-7a says such a key
// must be revoked rather than left answering 403 forever.
func (d *Driver) notAdmissible(ctx context.Context, intent Intent, stats *Stats, why string) error {
	next := StateBlocked
	if intent.State == StateProvisionedCore || intent.State == StateRequested {
		next = StateFailed
	}
	d.log.Warn().
		Str("intent_id", intent.ID).
		Uint("organization_id", intent.OrganizationID).
		Str("from", string(intent.State)).
		Str("to", string(next)).
		Str("why", why).
		Bool("revokes_keys", RevokesKey(next, ReasonSubjectNotAdmissible)).
		Msg("provisioning intent's subject is not admissible")
	return d.transition(ctx, intent, TransitionRequest{
		State:           next,
		Reason:          ReasonSubjectNotAdmissible,
		ExpectedVersion: intent.StateVersion,
	}, stats)
}

// transition validates the command locally, sends it, and classifies the
// response. Local validation is not redundant with auth's: it turns a driver
// bug into a log line and a skipped intent instead of a 422 that the outbox
// records as a permanent rejection.
func (d *Driver) transition(ctx context.Context, intent Intent, req TransitionRequest, stats *Stats) error {
	if err := CheckTransition(intent.State, req.State, req.Reason); err != nil {
		stats.PermanentDrops++
		d.log.Error().Err(err).
			Str("intent_id", intent.ID).
			Str("from", string(intent.State)).
			Str("to", string(req.State)).
			Str("reason", string(req.Reason)).
			Msg("driver built an illegal provisioning transition; not sending it")
		return nil
	}
	updated, err := d.client.Transition(ctx, intent.ID, req)
	switch {
	case err == nil:
		d.countTransition(req.State, stats)
		d.log.Info().
			Str("intent_id", intent.ID).
			Str("from", string(intent.State)).
			Str("to", string(updated.State)).
			Str("reason", string(req.Reason)).
			Int64("state_version", updated.StateVersion).
			Bool("revokes_keys", RevokesKey(req.State, req.Reason)).
			Msg("provisioning intent advanced")
		return nil
	case errors.Is(err, ErrVersionConflict):
		// Someone else advanced it. Re-read next cycle; never blind-retry.
		stats.Conflicts++
		d.log.Info().Str("intent_id", intent.ID).
			Msg("provisioning intent advanced concurrently; re-reading next cycle")
		return nil
	case errors.Is(err, ErrIntentNotFound):
		stats.PermanentDrops++
		d.log.Warn().Str("intent_id", intent.ID).
			Msg("provisioning intent no longer exists; dropping")
		return nil
	case errors.Is(err, ErrTransitionNotPermitted):
		// A command auth's state machine forbids. Retrying reproduces it
		// forever, and it means the driver's view of the state machine
		// disagrees with auth's — which is a bug to page on, not a retry.
		stats.PermanentDrops++
		d.log.Error().Err(err).
			Str("intent_id", intent.ID).
			Str("from", string(intent.State)).
			Str("to", string(req.State)).
			Msg("auth refused the transition as illegal; this is a driver bug")
		return d.quarantine(ctx, intent, ReasonAuthPermanent, stats)
	case errors.Is(err, ErrSubjectDivergence):
		// PP-3's hard stop, reported by auth this time. Do not retry the same
		// command and do not attempt to "correct" it: the whole point is that
		// two views disagree about which org a key will bill.
		stats.PermanentDrops++
		d.log.Error().Err(err).
			Str("intent_id", intent.ID).
			Uint("organization_id", req.OrganizationID).
			Str("billing_subject_id", req.BillingSubjectID).
			Msg("P1: auth reports a different org/subject for this intent; stopping")
		return d.quarantine(ctx, intent, ReasonPublicIDDivergence, stats)
	default:
		// Transient. Fail the cycle so the next tick resumes from the same
		// intent rather than marching past it.
		return fmt.Errorf("orgprovisioning: transition %s -> %s: %w", intent.State, req.State, err)
	}
}

// quarantine moves an intent whose command auth permanently refused into a
// durable FAILED state, so the driver stops re-sending it every cycle.
//
// WHY THIS EXISTS. Logging "permanent drop" and returning nil left the intent
// in its actionable state: the next poll listed it again, rebuilt the same
// command, and got the same refusal — forever, every interval, paging every
// time. A drop that is only a log line and a counter is not a drop.
//
// FAILED is legal from all three polled states, so the escalation itself cannot
// be refused for being illegal. If it IS refused anyway (auth's table and
// core's have diverged in some further way), the recursion guard below stops
// after one attempt and the intent is left for auth's deadline reaper, which
// will close it as FAILED(timeout) within the provisioning deadline. That is a
// worse outcome than a precise reason but a bounded one.
//
// It deliberately does NOT reuse `transition`'s success path accounting: the
// escalation is bookkeeping about a failure, not progress.
func (d *Driver) quarantine(ctx context.Context, intent Intent, reason Reason, stats *Stats) error {
	if intent.State == StateFailed {
		// Already terminal-for-retry; nothing to escalate to. Guards against
		// a quarantine of a quarantine.
		return nil
	}
	if err := CheckTransition(intent.State, StateFailed, reason); err != nil {
		d.log.Error().Err(err).
			Str("intent_id", intent.ID).
			Str("from", string(intent.State)).
			Msg("cannot quarantine this intent; leaving it for auth's deadline reaper")
		return nil
	}
	updated, err := d.client.Transition(ctx, intent.ID, TransitionRequest{
		State:           StateFailed,
		Reason:          reason,
		ExpectedVersion: intent.StateVersion,
	})
	if err != nil {
		// Not escalated to a cycle failure: the ORIGINAL problem was
		// permanent, and failing the cycle here would block every other
		// intent behind a bug that only affects this one.
		d.log.Error().Err(err).
			Str("intent_id", intent.ID).
			Str("reason", string(reason)).
			Msg("could not quarantine a permanently-refused intent; auth's deadline reaper will close it")
		return nil
	}
	d.log.Warn().
		Str("intent_id", intent.ID).
		Str("state", string(updated.State)).
		Str("reason", string(reason)).
		Bool("revokes_keys", RevokesKey(StateFailed, reason)).
		Msg("quarantined a permanently-refused provisioning intent")
	stats.Failed++
	return nil
}

func (d *Driver) countTransition(to State, stats *Stats) {
	switch to {
	case StateFailed:
		stats.Failed++
	case StateBlocked:
		stats.Blocked++
	default:
		stats.Advanced++
	}
}
