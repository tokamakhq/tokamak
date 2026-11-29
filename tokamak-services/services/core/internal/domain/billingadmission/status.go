package billingadmission

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"tokamak/contract/billingcontract"
)

// ── Status leases (ADR-0001 §10) ────────────────────────────────────────────
//
// A FREE_STATUS_APPROVED admission takes no hold, but it still rests on a
// billing FACT: the subject is not frozen and not in debt (plan §4.7, free
// column). AT-5 forbids resting it on an unknown or expired fact, so this file
// is the machinery that makes "known" mean something.
//
// The lease is an advisory read with two independent expiries, and both are
// load-bearing:
//
//   - not_after is wall-clock. Past it the lease says nothing (AZ-33).
//   - freeze_epoch is a monotone counter billing bumps on every freeze, unfreeze
//     and debt crossing (AZ-34). A lease with a lower epoch than the highest core
//     has ever seen for that subject is stale even if not_after has not passed —
//     which is what lets a freeze invalidate every outstanding lease WITHOUT
//     billing having to reach the replicas holding them.
//
// The epoch half is the one that is easy to leave out and expensive to omit: with
// only not_after, a freeze takes effect no sooner than the longest lease lifetime,
// and a disputed wallet keeps being served free traffic for that whole window.

// StatusLease is core's copy of the ADR-0001 AZ-32 lease. It is the contract type
// plus the observation instant, which the cache needs and the wire does not
// carry.
type StatusLease struct {
	billingcontract.StatusLease

	// ObservedAt is when core received it. Used only for logging and for the
	// staleness metric: every admission decision is taken against NotAfterUnix,
	// which is the authority's own expiry rather than core's opinion of one.
	ObservedAt time.Time

	// ActivationValidUntil is the expiry of the activation entry this lease was
	// issued ALONGSIDE, carried so AZ-35 can be evaluated within one snapshot.
	//
	// It is on the lease rather than read from the coordinator's separately-resolved
	// Activation because the two are separate calls into the cache: if the entry
	// expires between them, the coordinator holds the OLD entry while Status returns
	// a lease from a FRESH one, and comparing them refuses a peer that did nothing
	// wrong.
	//
	// EVERY USABLE LEASE MUST CARRY IT. Zero is not "skip the check" — a lease whose
	// AZ-35 bound cannot be established is refused, because skipping the check is
	// how an unbounded lease gets admitted. A source that cannot supply it is a
	// source that cannot support free admission.
	ActivationValidUntil time.Time
}

// SubjectStatusSource resolves a subject's admission-relevant status.
//
// It is a separate port from ActivationSource even though one billing call can
// answer both, because the two facts have different lifetimes and different
// failure meanings. Activation is a cutover state that changes by operator
// action; status changes when a dispute lands or a balance crosses zero. Fusing
// them into one port would force one cache lifetime on both, and AZ-35 requires
// the lease to be no longer-lived than the activation entry — a constraint you
// cannot state if there is only one number.
//
// A source that cannot answer MUST return an error. Returning "probably OK" is
// precisely the optimistic free admission AT-5 forbids.
type SubjectStatusSource interface {
	Status(ctx context.Context, billingSubjectID string) (StatusLease, error)
}

// ErrNoStatusSource is what a build with no configured status source answers.
//
// It is a sentinel so the refusal detail can say WHY rather than "unknown", but
// the answer is the same either way: 503, never a free admission. That is the
// honest behaviour for a deployment whose billing peer does not implement the
// status surface yet.
var ErrNoStatusSource = errors.New(
	"billingadmission: no subject-status source is configured, so a FREE_STATUS_APPROVED " +
		"admission cannot be justified (ADR-0001 §10, AT-5)")

// CodedRefusal is implemented by an infrastructure error that already knows which
// ADR-0001 §9 row it is.
//
// It is an INTERFACE in the domain rather than a concrete type, so the domain does
// not have to import the transport that produced the error — the transport declares
// the code it read from the peer and the domain renders it.
type CodedRefusal interface {
	error

	// RefusalCode is the §9 code. An empty string means "no opinion", and the
	// caller then uses its own default.
	RefusalCode() string
}

// codedRefusal extracts a §9 code from an error, or nil.
func codedRefusal(err error) *Refusal {
	var coded CodedRefusal
	if !errors.As(err, &coded) {
		return nil
	}
	code := coded.RefusalCode()
	if code == "" {
		return nil
	}
	// refusalFor looks the status and Retry-After up from the table, so an
	// unrecognised code still fails closed as a 503 rather than becoming whatever
	// the peer implied.
	return refusalFor(code, coded.Error())
}

// FreezeEpochWatermark remembers the highest freeze_epoch core has observed per
// subject, which is the other half of AZ-33.
//
// It is a process-local monotone maximum, and that is deliberately weaker than a
// shared one: two replicas can hold different watermarks, and a replica that has
// never seen the bump will accept a lease the other rejects. What it guarantees is
// the property that matters — ONCE a replica has seen epoch N for a subject, it
// never again admits on an older lease — which makes the bump irreversible per
// replica rather than merely likely. A shared watermark would need a round trip
// per free request, which is the cost §10 exists to avoid.
type FreezeEpochWatermark struct {
	mu     sync.RWMutex
	epochs map[string]int64
}

// NewFreezeEpochWatermark builds an empty watermark.
func NewFreezeEpochWatermark() *FreezeEpochWatermark {
	return &FreezeEpochWatermark{epochs: map[string]int64{}}
}

// Observe records an epoch and returns the resulting watermark. It never
// decreases.
func (w *FreezeEpochWatermark) Observe(subject string, epoch int64) int64 {
	if w == nil || subject == "" {
		return epoch
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.epochs == nil {
		w.epochs = map[string]int64{}
	}
	if cur, ok := w.epochs[subject]; ok && cur >= epoch {
		return cur
	}
	w.epochs[subject] = epoch
	return epoch
}

// Highest reports the watermark for a subject.
func (w *FreezeEpochWatermark) Highest(subject string) int64 {
	if w == nil || subject == "" {
		return 0
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.epochs[subject]
}

// freeAdmission decides a FREE_STATUS_APPROVED admission, or refuses it with the
// differentiated code the plan §4.7 free column requires.
//
// The mapping is the free column read literally:
//
//	status OK          -> allowed (ledger_balance >= 0, no debt, not frozen)
//	status IN_DEBT     -> 402 insufficient_credit  (row "debt > 0 or ledger < 0":
//	                      402 for the FREE column too — OpenRouter parity, plan §2.3)
//	status FROZEN      -> the freeze response (403-class)
//	status UNKNOWN     -> 503 + Retry-After
//	lease expired      -> 503 + Retry-After (AZ-33)
//	lease epoch stale  -> 503 + Retry-After (AZ-33/AZ-34)
//
// The 402-on-debt row is the one worth stating out loud, because it is the only
// place a FREE model produces a payment-required answer: a subject in debt is
// refused everything until the debt is repaid, and answering 200 for free models
// would let an org that owes money keep consuming a real (if unpriced) cost.
// The resolved Activation is DELIBERATELY not a parameter. It was one, as the
// fallback expiry for the AZ-35 check, and the fallback was the hole: it is a
// different snapshot, so nothing about its valid_until proves it belongs to the
// entry the lease came with. The lease has to carry its own bound or be refused.
func (c *Coordinator) freeAdmission(ctx context.Context, subject string) (billingcontract.AdmissionKind, *Refusal) {
	if c.status == nil {
		return "", refusalFor(CodeBillingUnavailable, ErrNoStatusSource.Error())
	}
	lease, err := c.status.Status(ctx, subject)
	if err != nil {
		// AZ-31: never 402 for a failure to ask. But if the source preserved a §9
		// code — `principal_provisioning`, say — that code is what the client should
		// see: both are 503 and both retryable, and the table lists them separately so
		// a client can tell "your credential is still being set up" from "our billing
		// service is down".
		if coded := codedRefusal(err); coded != nil {
			return "", coded
		}
		return "", refusalFor(CodeBillingUnavailable,
			"subject status could not be established: "+err.Error())
	}

	now := c.clock.Now()

	// THE LEASE IS VALIDATED BEFORE ITS EPOCH IS OBSERVED, and the order is a fix.
	//
	// The watermark is monotone and never lowered, so observing an epoch from a
	// lease that turns out to be malformed, misrouted or over-long POISONS it
	// permanently: a peer that once answered with epoch 2^40 would make every
	// subsequent legitimate lease look stale, and the subject's free traffic would
	// be refused forever with nothing to clear it. Structural validity first,
	// watermark second.
	//
	// AZ-35 IS AN ABSOLUTE COMPARISON, not a comparison of durations.
	//
	// The rule is that a status lease may not OUTLIVE the activation cache entry,
	// because a lease that is still valid after the entry has expired is exactly the
	// stale-SHADOW window two-phase activation closes. So the check is
	// `lease.not_after <= activation.valid_until` — two timestamps the authority
	// issued.
	//
	// An earlier version compared the lease's SPAN against the entry's REMAINING
	// lifetime, which refused perfectly good leases: a peer that issues a 30-second
	// entry and a 30-second lease together satisfies the rule exactly, but by the
	// second request the cached entry has 25 seconds left and a 30-second span looks
	// over-long. It only passed the first request after every fetch.
	// The expiry compared against is the one the LEASE'S OWN snapshot carried, not
	// the separately-resolved Activation's. The coordinator resolves activation and
	// status in two calls, so if the cache entry expires between them it holds the
	// old entry while the lease came from a fresh one — and comparing across the two
	// refuses a peer that did nothing wrong.
	//
	// IT IS REQUIRED, NOT OPTIONAL, and that is the fix for a hole. An earlier
	// version fell back to act.ValidUntil and skipped the check entirely when both
	// were zero — so a source that simply omitted the field bought an unbounded
	// lease, which is AZ-35 not being enforced at all rather than being enforced
	// leniently. Nothing about the fallback value proved it belonged to the entry the
	// lease was issued alongside, either, so it could be LATER and pass an over-long
	// lease.
	//
	// A lease with no associated expiry is therefore refused. It is a source defect
	// and 503 is the honest answer: core cannot establish that free admission is
	// safe, which under AT-5 is the same as it not being safe.
	// THE RESTRICTIVE OBSERVATION IS RECORDED BEFORE THE STRUCTURAL CHECKS, and the
	// ordering is the whole point.
	//
	// The three AZ-35 checks below refuse a lease whose PACKAGING is wrong — no
	// associated entry expiry, a lifetime outliving that entry, a lifetime over the
	// configured bound. None of them is evidence that the status VALUE is untrue: it
	// arrived from billing over the same authenticated channel either way. Recording
	// only after they pass meant a lease that truthfully said FROZEN, but was
	// mis-packaged by a peer bug, clock skew, or an operator lowering
	// StatusLeaseMaxLifetime, was discarded — leaving the watermark on a stale OK.
	// PAUSED_CLOSED then read that OK and served the frozen subject's free traffic,
	// which is the exact sequence LastGoodStatusLog exists to prevent, reintroduced
	// through the validation path rather than the original one.
	//
	// ONLY THE RESTRICTIVE STATUSES, deliberately, and NOT a blanket move of the
	// Record call. Record is monotonic in time alone, so an OK carried by a lease
	// core cannot validate would overwrite a FROZEN observed a moment earlier — the
	// same defect in the other direction. Bad news is never discarded; good news has
	// to come on a lease that checks out. The asymmetry can only ever make the
	// PAUSED_CLOSED fallback more conservative, never less.
	if lease.Status != billingcontract.SubjectStatusOK {
		c.lastGood.Record(subject, lease.Status, now)
	}

	entryExpiry := lease.ActivationValidUntil
	if entryExpiry.IsZero() {
		return "", refusalFor(CodeBillingUnavailable,
			"the status lease does not carry the expiry of the activation entry it was issued "+
				"alongside, so AZ-35 cannot be evaluated; a lease whose bound cannot be "+
				"established is not a lease a free admission may rest on (AT-5)")
	}
	if lease.NotAfterUnix > entryExpiry.Unix() {
		return "", refusalFor(CodeBillingUnavailable, fmt.Sprintf(
			"the status lease outlives the activation entry it was issued alongside "+
				"(lease not_after %s, activation valid_until %s); AZ-35 forbids it because a "+
				"lease that survives the entry reintroduces the stale-SHADOW window",
			time.Unix(lease.NotAfterUnix, 0).UTC().Format(time.RFC3339),
			entryExpiry.UTC().Format(time.RFC3339)))
	}
	// The configured ceiling on a lease's own lifetime, independent of the entry:
	// the freeze-propagation bound of AZ-35's first clause.
	if bound := int64(c.cfg.StatusLeaseMaxLifetime / time.Second); bound > 0 {
		if problem, ok := lease.ValidateLeaseBound(bound, bound); !ok {
			return "", refusalFor(CodeBillingUnavailable,
				"the status lease is not admissible: "+problem)
		}
	}

	// Now the watermark. It is raised BEFORE the admission decision, so a lease
	// carrying a newer epoch raises the bar for every subsequent request even if this
	// one is refused for another reason.
	watermark := c.freezeEpochs.Observe(subject, lease.FreezeEpoch)

	// EVERY observation is recorded, not only the admitting ones — see
	// LastGoodStatusLog for the sequence that served a frozen subject when only OK
	// was recorded. A restrictive status was already recorded above, before the
	// structural checks; this call is what captures an OK from a lease that passed
	// them, and re-recording the restrictive case is harmless (Record is monotonic,
	// and the timestamp is the same `now`).
	c.lastGood.Record(subject, lease.Status, now)
	if lease.LeaseAdmits(now.Unix(), watermark) {
		return billingcontract.AdmissionFreeStatusApproved, nil
	}

	// LeaseAdmits is one boolean over three conditions, so the refusal has to
	// re-derive which one failed — a 503 for a frozen wallet would tell the
	// customer to retry something that will never succeed.
	switch {
	case lease.Status == billingcontract.SubjectStatusFrozen:
		return "", refusalFor(CodeBillingFrozen,
			"the billing subject is frozen; free-model admission is refused with the same "+
				"response as a paid one (plan §4.7 frozen row)")
	case lease.Status == billingcontract.SubjectStatusInDebt:
		return "", refusalFor(CodeInsufficientCredit,
			"the billing subject has outstanding debt, which refuses free models too "+
				"(plan §4.7 debt row)")
	case lease.Status != billingcontract.SubjectStatusOK:
		return "", refusalFor(CodeBillingUnavailable,
			"the billing subject's status is not established (status "+string(lease.Status)+")")
	case now.Unix() >= lease.NotAfterUnix:
		return "", refusalFor(CodeBillingUnavailable,
			"the status lease is past its authority-issued not_after; AT-5 forbids a free "+
				"admission on an expired lease")
	default:
		return "", refusalFor(CodeBillingUnavailable,
			"the status lease carries a freeze epoch older than the highest this replica has "+
				"observed for the subject, so a freeze or debt crossing has invalidated it (AZ-34)")
	}
}

// pausedClosedFreeAdmission is the plan §4.7 PAUSED_CLOSED free cell: "allowed
// per last-known non-frozen status".
//
// It is deliberately NOT the same rule as the ENFORCED free cell. PAUSED_CLOSED is
// the ROLLBACK state: the operator has decided that enforcement is doing more harm
// than good and is draining. Failing free traffic closed there would turn a
// rollback into a second outage, which is the opposite of what a rollback is for.
// So an expired lease is tolerated here — and only here — provided the last thing
// core knew was that the subject was not frozen and not in debt.
//
// The bound on that tolerance is that it must be something core ACTUALLY OBSERVED.
// A subject core has never seen a status for gets the ENFORCED treatment, because
// "last-known" is not a synonym for "assume fine".
func (c *Coordinator) pausedClosedFreeAdmission(ctx context.Context, subject string, act Activation) (billingcontract.AdmissionKind, *Refusal) {
	kind, refusal := c.freeAdmission(ctx, subject)
	if refusal == nil {
		return kind, nil
	}
	// A frozen or in-debt subject is refused in PAUSED_CLOSED exactly as it is in
	// ENFORCED: those are the two facts the rollback state still honours (plan
	// §4.7 lists the frozen row as a freeze response in every mode).
	if refusal.Code != CodeBillingUnavailable {
		return "", refusal
	}
	status, at, ok := c.lastGood.LastKnown(subject)
	if !ok {
		// Never observed. "Last-known" is not a synonym for "assume fine", so a
		// subject core has nothing on gets the ENFORCED treatment.
		return "", refusal
	}
	if status != billingcontract.SubjectStatusOK {
		// The last thing core knew was FROZEN or IN_DEBT. The rollback tolerates an
		// UNKNOWN status; it does not tolerate a known-bad one.
		c.log.Warn().
			Str("billing_subject_id", subject).
			Str("last_known_status", string(status)).
			Time("observed_at", at).
			Msg("activation is PAUSED_CLOSED and the status lease is unusable, but the last " +
				"status core observed was not OK; refusing rather than serving on it")
		return "", refusal
	}
	c.log.Warn().
		Str("billing_subject_id", subject).
		Time("last_known_good_at", at).
		Msg("activation is PAUSED_CLOSED and the status lease is unusable; admitting the free " +
			"model on the last-known non-frozen status (plan §4.7 rollback row)")
	return billingcontract.AdmissionFreeStatusApproved, nil
}

// LastGoodStatusLog remembers, per subject, the LATEST status core observed and
// when.
//
// IT RECORDS EVERY OBSERVATION, NOT ONLY THE GOOD ONES, and the first version's
// failure to do so was a way to serve a frozen subject. That version stored only
// OK observations, so this sequence served a disputed wallet:
//
//  1. core observes OK for subject S and records it;
//  2. S is frozen; core observes FROZEN and refuses — but records nothing, so the
//     older OK entry survives untouched;
//  3. billing becomes unreachable and the org is PAUSED_CLOSED. The rollback
//     tolerance looks up "last known status", finds the stale OK from step 1, and
//     admits S's free traffic.
//
// Storing the latest status makes step 2 overwrite step 1, so step 3 finds FROZEN
// and refuses. "Last known" has to mean the last thing known, not the last good
// thing known.
//
// It holds a STATUS and a TIMESTAMP rather than a lease. A stored lease would be
// re-usable as if it were live, and something that looks like a valid lease is
// exactly what AT-5 forbids; "we saw FROZEN at T" cannot be mistaken for
// authorisation.
type LastGoodStatusLog struct {
	mu   sync.RWMutex
	seen map[string]lastStatus
}

type lastStatus struct {
	status billingcontract.SubjectStatus
	at     time.Time
}

// NewLastGoodStatusLog builds an empty log.
func NewLastGoodStatusLog() *LastGoodStatusLog {
	return &LastGoodStatusLog{seen: map[string]lastStatus{}}
}

// Record notes an observation, whatever it said.
//
// Out-of-order arrivals are dropped rather than applied: two replicas' clocks and
// two concurrent requests can interleave, and a stale OK overwriting a fresh
// FROZEN would reintroduce exactly the defect this log was fixed for.
func (l *LastGoodStatusLog) Record(subject string, status billingcontract.SubjectStatus, at time.Time) {
	if l == nil || subject == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]lastStatus{}
	}
	if prior, ok := l.seen[subject]; ok && !at.After(prior.at) {
		return
	}
	l.seen[subject] = lastStatus{status: status, at: at}
}

// LastKnown reports the latest observed status for a subject.
func (l *LastGoodStatusLog) LastKnown(subject string) (billingcontract.SubjectStatus, time.Time, bool) {
	if l == nil || subject == "" {
		return billingcontract.SubjectStatusUnknown, time.Time{}, false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	last, ok := l.seen[subject]
	if !ok {
		return billingcontract.SubjectStatusUnknown, time.Time{}, false
	}
	return last.status, last.at, true
}
