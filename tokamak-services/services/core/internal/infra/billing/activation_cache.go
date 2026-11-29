package billing

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingoutbox"
)

// SubjectSnapshotSource is the read the cache is built on. It is an interface so
// the r4-1 rules can be tested without an HTTP server.
type SubjectSnapshotSource interface {
	Snapshot(ctx context.Context, billingSubjectID string) (SubjectSnapshot, error)
}

// ModeCeiling is the process-wide bound on what billing's per-org answer may
// mean in this deployment.
//
// It exists because activation is a PER-ORG state driven by billing (plan §4.8)
// while a deployment still needs a single switch, and the two obligations pull in
// opposite directions. The ceiling resolves it: billing decides which orgs are
// enrolled, the operator decides how far this process will act on that.
type ModeCeiling string

const (
	// CeilingDisabled ignores billing's answer entirely: every subject resolves
	// DISABLED, no attempt row is written, no peer is contacted. It is the default
	// and it is what keeps every existing deployment byte-identical to its
	// pre-billing behaviour.
	CeilingDisabled ModeCeiling = "DISABLED"

	// CeilingShadow consults billing per subject and then CAPS the result at
	// SHADOW: an org billing reports as ENFORCED is observed rather than charged.
	//
	// This is the plan §9 soak gate ("staging SHADOW >= 1wk drift 0") expressed as
	// a configuration rather than as a promise. Without it, the only way to soak is
	// to have billing itself lie about every org's state, which would make the
	// soak's own data untrustworthy.
	CeilingShadow ModeCeiling = "SHADOW"

	// CeilingAuthority uses billing's answer verbatim, including the enforcing
	// modes. This is the setting under which money moves.
	CeilingAuthority ModeCeiling = "AUTHORITY"
)

// Valid reports whether the ceiling is one this build knows.
func (m ModeCeiling) Valid() bool {
	switch m {
	case CeilingDisabled, CeilingShadow, CeilingAuthority:
		return true
	default:
		return false
	}
}

// apply caps an authority-reported mode.
func (m ModeCeiling) apply(reported billingattempt.Mode) billingattempt.Mode {
	switch m {
	case CeilingDisabled:
		return billingattempt.ModeDisabled
	case CeilingShadow:
		switch reported {
		case billingattempt.ModeDisabled:
			// Never PROMOTE. An org billing has not enrolled must not start writing
			// observation attempts because the process is in shadow: the ceiling is a
			// bound on enforcement, not an instruction to enrol.
			return billingattempt.ModeDisabled
		case billingattempt.ModePausedClosed:
			// PAUSED_CLOSED IS PRESERVED, not capped to SHADOW.
			//
			// Capping it was a real defect and the direction matters: PAUSED_CLOSED is
			// the ROLLBACK state, whose entire purpose is that no NEW paid admission is
			// granted while already-authorized attempts drain. Rewriting it as SHADOW
			// turns that refusal into uncharged provider service — so an operator who
			// pulled the emergency brake would find the traffic still flowing, and
			// flowing for free.
			//
			// It is not a promotion either: SHADOW would SERVE requests PAUSED_CLOSED
			// refuses. The ceiling is a bound on how far this process will go toward
			// charging, and passing a refusal through unchanged is inside that bound.
			return billingattempt.ModePausedClosed
		default:
			// ENFORCING and ENFORCED are the two the ceiling exists to cap.
			return billingattempt.ModeShadow
		}
	default:
		return reported
	}
}

// CachedActivationSource is the plan §4.8 / r4-1 activation cache.
//
// THE RULES IT IMPLEMENTS, and why each one is load-bearing:
//
//   - EVERY ENTRY CARRIES THE AUTHORITY'S OWN valid_until. Core never computes
//     one. The authority sets `effective_at` beyond the maximum cache lifetime plus
//     a clock-skew allowance, and only it knows that bound; an entry with a
//     core-invented expiry is the stale-SHADOW hazard with a plausible timestamp.
//
//   - PAST valid_until A REPLICA VERIFIES SYNCHRONOUSLY OR FAILS CLOSED. There is
//     no serve-stale-while-revalidate path, and its absence is the point: the whole
//     hazard §4.8 closes is a partitioned replica continuing to treat SHADOW as
//     authoritative after the cutover, and serve-stale is that hazard by design.
//
//   - THE EPOCH IS MONOTONE PER SUBJECT. Once a replica has seen epoch N it never
//     accepts an answer carrying a lower one, because a lower epoch is either a
//     stale read from a lagging billing replica or a rollback nobody announced.
//     Accepting it would let an attempt be admitted under a superseded epoch and
//     recorded as if that epoch were current — and AT-2 freezes the epoch on the
//     row forever, so the mistake is permanent.
//
//   - A FAILED VERIFY IS AN ERROR, NEVER A MODE. ActivationSource's contract says
//     so and the reason is that both defaults are wrong: DISABLED un-bills an
//     enforced org during an outage, ENFORCED refuses every request for an org that
//     was never enrolled.
type CachedActivationSource struct {
	src     SubjectSnapshotSource
	ceiling ModeCeiling
	clock   func() time.Time
	log     zerolog.Logger

	// skew is subtracted from the authority's valid_until before it is trusted, so
	// a replica whose clock runs slow does not keep using an entry the authority
	// considers dead. It is a SAFETY MARGIN in the fail-closed direction only.
	skew time.Duration

	mu           sync.RWMutex
	entries      map[string]cachedActivation
	epochs       map[string]int64
	freezeEpochs map[string]int64

	// verifies counts synchronous verifications, for the p99 budget: the cache
	// exists to keep this number far below the request count.
	verifies uint64
	hits     uint64
}

type cachedActivation struct {
	act   billingadmission.Activation
	lease billingadmission.StatusLease
}

var (
	_ billingadmission.ActivationSource    = (*CachedActivationSource)(nil)
	_ billingadmission.SubjectStatusSource = (*CachedActivationSource)(nil)
	_ billingoutbox.DeliveryGate           = (*CachedActivationSource)(nil)
)

// DeliveryEnabled implements billingoutbox.DeliveryGate.
//
// Delivery is gated on the process-wide CEILING rather than per subject, because
// the gate answers "is billing switched on for this deployment at all". A
// per-subject gate would be wrong here: a lifecycle event for a DISABLED org is
// exactly what billing needs in order to provision its wallet before that org is
// ever enrolled.
func (s *CachedActivationSource) DeliveryEnabled() bool {
	return s != nil && s.ceiling != CeilingDisabled
}

// NewCachedActivationSource builds the cache.
//
// It refuses a configuration it cannot honestly serve: a ceiling above DISABLED
// with no reachable peer would either write attempt rows nothing settles or 503
// every request, and the operator would learn which from production traffic.
func NewCachedActivationSource(
	src SubjectSnapshotSource,
	ceiling ModeCeiling,
	skew time.Duration,
	log zerolog.Logger,
) (*CachedActivationSource, error) {
	if !ceiling.Valid() {
		return nil, fmt.Errorf("billing: unknown activation ceiling %q; valid values are %s, %s, %s",
			ceiling, CeilingDisabled, CeilingShadow, CeilingAuthority)
	}
	if ceiling != CeilingDisabled && src == nil {
		return nil, fmt.Errorf(
			"billing: activation ceiling %s needs a reachable billing peer "+
				"(TOKAMAK_BILLING_URL and TOKAMAK_BILLING_SERVICE_TOKEN)", ceiling)
	}
	if skew < 0 {
		skew = -skew
	}
	return &CachedActivationSource{
		src:          src,
		ceiling:      ceiling,
		clock:        time.Now,
		skew:         skew,
		log:          log.With().Str("component", "billing-activation-cache").Logger(),
		entries:      map[string]cachedActivation{},
		epochs:       map[string]int64{},
		freezeEpochs: map[string]int64{},
	}, nil
}

// Ceiling reports the configured process-wide bound.
func (s *CachedActivationSource) Ceiling() ModeCeiling {
	if s == nil {
		return CeilingDisabled
	}
	return s.ceiling
}

// Mode reports the ceiling as a billingattempt.Mode, for the boot log and for the
// billingoutbox delivery gate, which asks "is billing switched on at all".
func (s *CachedActivationSource) Mode() billingattempt.Mode {
	if s == nil {
		return billingattempt.ModeDisabled
	}
	switch s.ceiling {
	case CeilingDisabled:
		return billingattempt.ModeDisabled
	case CeilingShadow:
		return billingattempt.ModeShadow
	default:
		return billingattempt.ModeEnforced
	}
}

// Resolve answers the coordinator's activation question.
func (s *CachedActivationSource) Resolve(ctx context.Context, billingSubjectID string) (billingadmission.Activation, error) {
	if billingSubjectID == "" {
		// A missing subject is not a reason to answer DISABLED: under DISABLED the
		// coordinator proceeds unbilled, so returning it for an unresolvable subject
		// would convert an attribution bug into free inference.
		return billingadmission.Activation{}, fmt.Errorf(
			"billing: cannot resolve activation for an empty billing subject")
	}
	if s.ceiling == CeilingDisabled {
		// No peer is contacted at all, which is what makes the default deployment's
		// admission path free of any added I/O. The entry still carries an expiry so
		// the coordinator's Expired() check is exercised in every environment.
		now := s.clock()
		return billingadmission.Activation{
			Mode:       billingattempt.ModeDisabled,
			Epoch:      0,
			ValidUntil: now.Add(time.Minute),
		}, nil
	}
	entry, err := s.entryFor(ctx, billingSubjectID)
	if err != nil {
		return billingadmission.Activation{}, err
	}
	return entry.act, nil
}

// Status answers the free-admission question from the same cache entry.
//
// Sharing the entry is what keeps plan §4.3's "one billing RTT" true for the free
// path as well as the paid one: a separate lease fetch would double the pre-flight
// cost of exactly the requests the lease mechanism exists to make cheap.
func (s *CachedActivationSource) Status(ctx context.Context, billingSubjectID string) (billingadmission.StatusLease, error) {
	if billingSubjectID == "" {
		return billingadmission.StatusLease{}, fmt.Errorf(
			"billing: cannot read the status of an empty billing subject")
	}
	if s.ceiling == CeilingDisabled {
		// Unreachable through the coordinator (DISABLED never asks), but answering
		// the sentinel rather than a fabricated OK lease keeps the invariant true for
		// any other caller.
		return billingadmission.StatusLease{}, billingadmission.ErrNoStatusSource
	}
	entry, err := s.entryFor(ctx, billingSubjectID)
	if err != nil {
		return billingadmission.StatusLease{}, err
	}
	if entry.lease.LeaseID == "" {
		return billingadmission.StatusLease{}, billingadmission.ErrNoStatusSource
	}
	// The lease leaves here carrying the expiry of the ENTRY IT CAME FROM, so AZ-35
	// is evaluated within one snapshot. The coordinator resolves activation and
	// status in two calls, and if the entry expired between them it would otherwise
	// compare a fresh lease against a stale expiry and refuse a peer that did
	// nothing wrong.
	lease := entry.lease
	lease.ActivationValidUntil = entry.act.ValidUntil
	return lease, nil
}

// entryFor returns a usable cache entry, verifying synchronously when the held one
// is past its authority-issued expiry.
func (s *CachedActivationSource) entryFor(ctx context.Context, subject string) (cachedActivation, error) {
	now := s.clock()

	s.mu.RLock()
	entry, ok := s.entries[subject]
	s.mu.RUnlock()
	if ok && s.usable(entry, now) {
		s.mu.Lock()
		s.hits++
		s.mu.Unlock()
		return entry, nil
	}

	snap, err := s.src.Snapshot(ctx, subject)
	if err != nil {
		// FAIL CLOSED. The held entry is past its expiry, so it is not an answer any
		// more, and the coordinator turns this error into the differentiated 503 of
		// AZ-31.
		return cachedActivation{}, fmt.Errorf(
			"billing: could not verify the activation state of %s past its authority-issued "+
				"valid_until: %w", subject, err)
	}

	reported := snap.Activation
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifies++

	// ── VALIDATE THE WHOLE SNAPSHOT, THEN ADVANCE BOTH WATERMARKS ────────────
	//
	// The ORDER is the fix. Both watermarks are monotone and never lowered, so
	// advancing one from a snapshot that is then REFUSED poisons it permanently: a
	// peer that once answered with a huge freeze epoch — in a snapshot rejected a
	// line later for a stale activation epoch or an unusable expiry — would make
	// every subsequent legitimate lease look stale, and the subject's free traffic
	// would be refused forever with nothing able to clear it.
	//
	// So: every rejection below happens before any assignment, and the two
	// assignments happen together at the end.
	//
	// THE FREEZE EPOCH IS TRACKED HERE AT ALL because the coordinator only observes
	// one when freeAdmission runs — so an epoch that arrived on a PAID request's
	// activation fetch was seen, discarded, and a later lagging OK lease carrying
	// the older epoch could still admit free traffic for a subject that had just
	// been frozen.
	if highest, seen := s.freezeEpochs[subject]; seen && snap.Lease.LeaseID != "" &&
		snap.Lease.FreezeEpoch < highest {
		return cachedActivation{}, fmt.Errorf(
			"%w: billing issued a status lease for %s at freeze epoch %d and this replica has "+
				"already observed %d; a lower epoch means a freeze, unfreeze or debt crossing has "+
				"invalidated it (AZ-34)",
			billingadmission.ErrBillingUnavailable, subject, snap.Lease.FreezeEpoch, highest)
	}

	if highest, seen := s.epochs[subject]; seen && reported.Epoch < highest {
		// A lower epoch than one already observed. Refusing is the only safe answer:
		// AT-2 freezes the epoch on every attempt admitted under it, so accepting a
		// superseded one would stamp a permanent, wrong value onto financial rows.
		return cachedActivation{}, fmt.Errorf(
			"%w: billing reported activation epoch %d for %s and this replica has already "+
				"observed %d; a lower epoch is either a stale read or an unannounced rollback, and "+
				"an attempt admitted under it would carry that epoch forever (AT-2)",
			billingadmission.ErrBillingUnavailable, reported.Epoch, subject, highest)
	}
	capped := s.ceiling.apply(reported.Mode)
	if capped != reported.Mode {
		s.log.Debug().
			Str("billing_subject_id", subject).
			Str("reported_mode", string(reported.Mode)).
			Str("effective_mode", string(capped)).
			Str("ceiling", string(s.ceiling)).
			Msg("activation mode capped by the process-wide ceiling")
	}

	stored := cachedActivation{
		act: billingadmission.Activation{
			Mode:       capped,
			Epoch:      reported.Epoch,
			ValidUntil: reported.ValidUntil,
		},
		lease: snap.Lease,
	}
	if !s.usable(stored, now) {
		// An entry that arrives already expired is not a cache entry. Refusing here
		// gives the operator the specific reason rather than letting the coordinator
		// report the generic "past its valid_until" one line later.
		return cachedActivation{}, fmt.Errorf(
			"%w: billing issued an activation entry for %s whose valid_until (%s) is already "+
				"past, allowing %s of clock skew",
			billingadmission.ErrBillingUnavailable, subject,
			reported.ValidUntil.UTC().Format(time.RFC3339), s.skew)
	}

	// EVERY rejection is behind us, so the monotone watermarks advance together.
	// Advancing either one earlier would let a snapshot that was refused a line
	// later raise it permanently — see the note above the epoch checks.
	s.epochs[subject] = reported.Epoch
	if stored.lease.LeaseID != "" && stored.lease.FreezeEpoch > s.freezeEpochs[subject] {
		s.freezeEpochs[subject] = stored.lease.FreezeEpoch
	}
	s.entries[subject] = stored
	return stored, nil
}

// usable applies the expiry with the clock-skew margin subtracted.
func (s *CachedActivationSource) usable(entry cachedActivation, now time.Time) bool {
	if entry.act.ValidUntil.IsZero() {
		return false
	}
	return now.Add(s.skew).Before(entry.act.ValidUntil)
}

// Stats reports cache hits and synchronous verifications. Exposed so the p99
// budget test can assert that the cache is doing its job rather than trusting it.
func (s *CachedActivationSource) Stats() (hits, verifies uint64) {
	if s == nil {
		return 0, 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hits, s.verifies
}

// Invalidate drops the cache. Used by tests and by an operator-triggered refresh.
func (s *CachedActivationSource) Invalidate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.entries = map[string]cachedActivation{}
	s.mu.Unlock()
	// The epoch watermark is deliberately NOT cleared: it is a monotone record of
	// what this replica has seen, and clearing it would re-open the window in which
	// a stale lower epoch is acceptable again.
}
