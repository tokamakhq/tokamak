package billing

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ── The internal subject-status projection (plan §4.8 + ADR-0001 §10) ───────
//
// Core needs THREE facts before it may admit a billable request, and it needs
// them in ONE round trip because plan §4.3 budgets the pre-flight at exactly one
// billing RTT:
//
//  1. the subject's ACTIVATION state, with an AUTHORITY-ISSUED `valid_until` and
//     the epoch of plan §4.8 / r4-1;
//  2. an ADR-0001 §10 STATUS LEASE, so a free model can be admitted as
//     FREE_STATUS_APPROVED rather than refused 503 (AT-5);
//  3. the balance projection, so the refusal for a free model under debt is the
//     402 the plan §4.7 debt row requires rather than an opaque 503.
//
// This file is the pure projection. It takes ONE snapshot read under ONE
// statement and produces the three answers together; nothing here reads a clock
// or a database of its own, so the whole set of expiry rules is unit-testable.

// StatusPolicy is the pair of AUTHORITY-ISSUED bounds this deployment publishes.
//
// Both are billing's to choose because billing is the authority: r4-1 makes the
// activation entry's expiry something only the authority can compute, and AZ-35
// makes the lease's lifetime something the authority must keep inside it. Core
// invents neither — it refuses an answer that omits them.
//
// # Why the two numbers are not one number
//
// They bound different things and are read by different checks on the core side:
//
//   - ActivationTTL sets `activation.valid_until`. Core caches the entry until
//     then, MINUS its own clock-skew allowance, so core's real refresh cadence is
//     `ActivationTTL − core_clock_skew`. Core REFUSES an entry it receives whose
//     valid_until is already inside that skew window, so ActivationTTL must
//     comfortably EXCEED core's `TOKAMAK_BILLING_CLOCK_SKEW` (1m by default) or
//     every status read this service serves is refused on arrival.
//   - LeaseTTL sets `status.not_after`. Core checks it against its own
//     `TOKAMAK_BILLING_ACTIVATION_LEASE_TTL` ceiling (30s by default) and refuses
//     a longer one (AZ-35).
//
// Those two core defaults pull in opposite directions, and the defaults here are
// chosen so both hold AND the free path stays continuous:
//
//	DefaultActivationTTL (90s) − core skew (60s) == DefaultLeaseTTL (30s)
//
// The equality is the point. Core serves the lease out of the SAME cache entry,
// so a lease that expires before the entry does leaves every free request
// refused for the remainder of the entry's life — a hole that is invisible in a
// single-request test and obvious under sustained free traffic. Sizing the entry
// so it goes stale exactly when its lease does closes it.
type StatusPolicy struct {
	// ActivationTTL is how far ahead `activation.valid_until` is issued.
	ActivationTTL time.Duration
	// LeaseTTL is the status lease's lifetime. It may not exceed ActivationTTL:
	// a lease that outlives the entry it was issued alongside reintroduces
	// exactly the stale-SHADOW window two-phase activation exists to close
	// (AZ-35).
	LeaseTTL time.Duration

	// PeerClockSkew and PeerLeaseCeiling are the CONSUMER's two knobs, mirrored
	// here so the pair above can be checked against them at boot.
	//
	// Mirroring a peer's configuration is normally a smell, and it is justified
	// here by what the alternative costs. These two numbers do not describe
	// billing's behaviour — they describe what core will ACCEPT — and every way of
	// getting the pair wrong produces a silent, total outage of one path with a
	// perfectly healthy billing service on both sides of it. Without them
	// Validate can only check the one inequality billing owns (AZ-35), and the
	// three that actually bite are invisible until traffic hits.
	//
	// They are configuration rather than constants because a deployment may tune
	// core's `TOKAMAK_BILLING_CLOCK_SKEW` or `TOKAMAK_BILLING_ACTIVATION_LEASE_TTL`,
	// and a hard-coded mirror would then refuse to boot a correct deployment. The
	// defaults are core's defaults.
	PeerClockSkew    time.Duration
	PeerLeaseCeiling time.Duration

	// PeerDeliveryAllowance is how much of the entry's life is assumed to be gone
	// BY THE TIME THE CONSUMER EVALUATES IT.
	//
	// The issuance anchor is sampled before the database read (so a lease is never
	// stamped later than the state it certifies) and truncated down to the second
	// (so both published deadlines land on the same instant). Both are deliberate,
	// and both mean the anchor is already in the past when core does its own
	// arithmetic: up to a second from the truncation, plus the read, the encode
	// and the hop.
	//
	// So an entry checked only against `anchor + PeerClockSkew` can pass here and
	// be discarded there. It never bites on the ordinary path — a 90s entry
	// against a 60s skew has 30s of headroom — but it bites exactly where the
	// margin is thin, which is the clamped near-cutover entry: precisely the case
	// this check exists for.
	//
	// The bound is knowable rather than guessed: core abandons the read at its own
	// `TOKAMAK_BILLING_HTTP_TIMEOUT` (3s by default), so anything still in flight
	// past that is not going to be evaluated at all. One truncated second plus
	// that timeout plus slack is the default.
	//
	// The alternative — sampling a SECOND clock reading after the read and checking
	// against that — is more precise about the read and says nothing about the hop,
	// which is the larger term; it would also make the refusal boundary depend on
	// how long the database took, so the same configuration would refuse
	// intermittently and no test could pin it. A stated allowance is checkable.
	PeerDeliveryAllowance time.Duration
}

// The defaults. See the type doc for why these specific numbers.
const (
	DefaultActivationTTL = 90 * time.Second
	DefaultLeaseTTL      = 30 * time.Second

	// DefaultPeerClockSkew mirrors core's TOKAMAK_BILLING_CLOCK_SKEW default.
	DefaultPeerClockSkew = time.Minute
	// DefaultPeerLeaseCeiling mirrors core's TOKAMAK_BILLING_ACTIVATION_LEASE_TTL
	// default, which is the AZ-35 ceiling core checks a lease's span against.
	DefaultPeerLeaseCeiling = 30 * time.Second
	// DefaultPeerDeliveryAllowance is one truncated second plus core's own 3s
	// TOKAMAK_BILLING_HTTP_TIMEOUT plus slack.
	DefaultPeerDeliveryAllowance = 5 * time.Second
)

// OutOfRangeTTL is what a configuration reader stores when the configured value
// cannot be represented as a whole-second duration.
//
// It exists because `time.Duration(n) * time.Second` WRAPS: a value of
// 18446744134 seconds becomes about 60.29s, which then satisfies every
// inequality below while publishing an entry with ~290ms of headroom past the
// peer's skew and fractional timestamps on the wire. A wrapped configuration
// value is worse than a rejected one in the usual way — it looks like a working
// deployment — so the reader range-checks and poisons, and Validate refuses the
// poison by name rather than letting it read as "somebody configured a negative
// TTL".
const OutOfRangeTTL time.Duration = -1

// DefaultStatusPolicy is the policy an unconfigured deployment publishes.
func DefaultStatusPolicy() StatusPolicy {
	return StatusPolicy{
		ActivationTTL:         DefaultActivationTTL,
		LeaseTTL:              DefaultLeaseTTL,
		PeerClockSkew:         DefaultPeerClockSkew,
		PeerLeaseCeiling:      DefaultPeerLeaseCeiling,
		PeerDeliveryAllowance: DefaultPeerDeliveryAllowance,
	}
}

// Validate rejects a policy billing must not boot on.
//
// It is a BOOT check for the same reason the AZ-11 retention inequalities are
// one: every failure below is a total outage of one admission path, produced by
// one environment variable, with nothing wrong on either side except the
// numbers. "Every free request 503s in production" is not a thing to discover
// from a per-request log line.
//
// FIVE inequalities, and each one names a different way the pair breaks:
//
//	lease  <= activation                        AZ-35: the lease may not outlive
//	                                            its entry
//	activation >  peer skew + delivery allowance or core refuses every entry ON
//	                                            ARRIVAL
//	lease  <= peer lease ceiling                or core refuses every lease (AZ-35
//	                                            again, from the consumer's side)
//	lease  >= activation − peer skew            or the free path has a hole in
//	                                            every refresh cycle
//
// The last one is the one that is easy to miss and impossible to see in a
// single-request test. Core serves the lease out of the SAME cache entry it
// caches activation in, and it refreshes that entry at `valid_until − skew`. A
// lease shorter than that interval expires while the entry is still being served,
// so every free request between the two instants is refused 503 — continuously,
// for as long as traffic keeps the entry warm.
func (p StatusPolicy) Validate() error {
	// The poisoned value first, so an unrepresentable configuration is reported as
	// what it is rather than as "somebody configured a negative TTL".
	for _, f := range []struct {
		name string
		v    time.Duration
	}{
		{"activation TTL", p.ActivationTTL},
		{"status-lease TTL", p.LeaseTTL},
		{"peer clock-skew allowance", p.PeerClockSkew},
		{"peer lease ceiling", p.PeerLeaseCeiling},
		{"peer delivery allowance", p.PeerDeliveryAllowance},
	} {
		if f.v == OutOfRangeTTL {
			return fmt.Errorf(
				"the configured billing %s is not representable as a whole-second duration; the "+
					"conversion wraps silently, and a wrapped value passes every check below while "+
					"publishing an entry nobody sized", f.name)
		}
	}
	if p.ActivationTTL <= 0 {
		return errors.New(
			"billing activation TTL must be positive: core refuses an activation entry with no " +
				"usable valid_until, and an entry that arrives expired is not a cache entry (r4-1)")
	}
	if p.LeaseTTL <= 0 {
		return errors.New(
			"billing status-lease TTL must be positive: a lease with no lifetime admits nothing, " +
				"and issuing one would refuse every free request rather than say so at boot (AZ-33)")
	}
	if p.PeerClockSkew <= 0 || p.PeerLeaseCeiling <= 0 {
		return errors.New(
			"the consumer's clock-skew allowance and lease ceiling must both be positive: they are " +
				"what the activation and lease TTLs are checked against, and a zero bound checks " +
				"nothing at all")
	}
	if p.PeerDeliveryAllowance < 0 {
		return errors.New(
			"the peer delivery allowance must not be negative: it is how much of an entry's life " +
				"is assumed already spent by the time the consumer evaluates it, and a negative " +
				"one would credit the entry with time it never had")
	}
	if p.LeaseTTL > p.ActivationTTL {
		return fmt.Errorf(
			"billing status-lease TTL (%s) exceeds the activation TTL (%s); AZ-35 forbids a lease "+
				"that outlives the activation entry it was issued alongside, because a lease still "+
				"valid after the entry has expired is the stale-SHADOW window two-phase activation "+
				"closes", p.LeaseTTL, p.ActivationTTL)
	}
	// SUBTRACT, DO NOT ADD. `PeerClockSkew + PeerDeliveryAllowance` can overflow
	// int64 even when both operands pass their own range checks — a skew near the
	// maximum whole-second duration plus a two-second allowance wraps NEGATIVE, and
	// an activation TTL compared against a negative floor passes every time. Taking
	// the two bounds out of the TTL one at a time cannot wrap, because each step
	// only shrinks a value already known positive.
	if p.ActivationTTL <= p.PeerClockSkew ||
		p.ActivationTTL-p.PeerClockSkew <= p.PeerDeliveryAllowance {
		return fmt.Errorf(
			"billing activation TTL (%s) does not exceed the consumer's clock-skew allowance (%s) "+
				"plus the delivery allowance (%s); core refuses an entry whose valid_until is "+
				"already inside that window by the time it evaluates it, so EVERY status read this "+
				"service serves would be refused on arrival and both the paid and the free path "+
				"would 503", p.ActivationTTL, p.PeerClockSkew, p.PeerDeliveryAllowance)
	}
	if p.LeaseTTL > p.PeerLeaseCeiling {
		return fmt.Errorf(
			"billing status-lease TTL (%s) exceeds the consumer's AZ-35 ceiling (%s); core refuses "+
				"a longer lease, so no free-model request would ever be admitted",
			p.LeaseTTL, p.PeerLeaseCeiling)
	}
	if gap := p.ActivationTTL - p.PeerClockSkew; p.LeaseTTL < gap {
		return fmt.Errorf(
			"billing status-lease TTL (%s) is shorter than the consumer's cache-refresh interval "+
				"(%s = activation TTL %s − clock skew %s); core serves the lease out of the same "+
				"cache entry, so free-model requests would be refused 503 for %s of every refresh "+
				"cycle with a healthy billing service",
			p.LeaseTTL, gap, p.ActivationTTL, p.PeerClockSkew, gap-p.LeaseTTL)
	}
	return nil
}

// SubjectStatusSnapshot is everything the status route reads, in ONE statement.
//
// It is one struct rather than two reads because the freeze epoch and the freeze
// STATE have to come from the same row version. Read separately, a freeze landing
// between them produces a lease that says OK and carries the epoch that was
// supposed to invalidate it — which is AZ-34 defeated by a race rather than by a
// bug in the rule.
type SubjectStatusSnapshot struct {
	Wallet Wallet
	// SubjectState is the A0 §1.3 lifecycle projection. SubjectAbsent means the
	// projection has no row, which is a 503 and never an assumed ACTIVE.
	SubjectState SubjectState
}

// ActivationAnswer is the activation half of the status response.
type ActivationAnswer struct {
	Mode ActivationState
	// Epoch is the plan §4.8 / r4-1 activation epoch. Core enforces per-subject
	// monotonicity on it and freezes it onto every attempt (AT-2), so a value
	// that goes backwards stamps a permanent, wrong figure onto financial rows.
	Epoch int64
	// ValidUntil is issued by the AUTHORITY. Core never computes it: r4-1 makes
	// the bound something only the authority knows, and a core-invented expiry is
	// the stale-SHADOW hazard with a plausible timestamp on it.
	ValidUntil time.Time
}

// SubjectStatusAnswer is the whole one-round-trip answer.
type SubjectStatusAnswer struct {
	BillingSubjectID string
	Activation       ActivationAnswer

	// Lease is the ADR-0001 §10 status lease, or nil when this deployment may not
	// honestly issue one for this subject. Nil is a legitimate answer and core
	// degrades to "free models are refused 503" rather than to a failed read —
	// which is the correct direction: AT-5 forbids resting a free admission on a
	// status nobody established.
	Lease *billingcontract.StatusLease
	// LeaseIssuedAt and LeaseNotAfter are the RFC3339 instants the wire carries.
	// They are kept beside the lease rather than derived from its Unix fields so
	// the transport renders exactly what the projection decided.
	LeaseIssuedAt time.Time
	LeaseNotAfter time.Time
	// LeaseDeclined is why no lease was issued, empty when one was.
	//
	// It carries a DEFENSIVE failure outward rather than dropping it: the bound
	// check that produces it is a self-check on this service's own arithmetic, so
	// tripping it means that arithmetic changed — and every other symptom appears
	// on the CORE side, as free-model traffic refused with nothing here explaining
	// it. Not serialised onto the wire; it is for this service's log.
	LeaseDeclined string

	// The balance projection. No admission decision is taken from it — the
	// authoritative answer to "can this be afforded" is the Authorize call — but
	// it is what lets a refusal for a free model under debt be the 402 the plan
	// §4.7 debt row requires rather than an opaque 503.
	LedgerBalance   money.Amount
	Available       money.Amount
	Reserved        money.Amount
	OutstandingDebt money.Amount
}

// ProjectSubjectStatus turns one snapshot into the answer, or refuses.
//
// Every refusal below is a case where answering would mean asserting something
// billing cannot establish:
//
//   - an ABSENT lifecycle projection is 503, never an assumed ACTIVE. Authorize
//     already answers 503 for it (see subjectState) and a status read that was
//     more permissive than the authorization it precedes would admit free traffic
//     for a subject whose state nobody knows.
//   - an UNKNOWN activation state is 503. The column is CHECK-constrained, so
//     reaching this means the row was written by something that is not this
//     binary — and defaulting to DISABLED there would silently un-bill an
//     enrolled org.
//   - an activation entry the CONSUMER would refuse on arrival is 503 here. That
//     happens only when a scheduled cutover (`activation_effective_at`) lands
//     inside one cache lifetime plus the consumer's skew allowance, which r4-1
//     forbids the WRITE side from doing; refusing is how the violation becomes
//     visible with its cause attached, instead of being served as an entry core
//     rejects one hop later with a vaguer reason.
//
// `sampledAt` is the RAW instant the caller sampled BEFORE reading the snapshot,
// so a lease never claims to have been issued after the state it certifies. It is
// used at FULL precision for exactly one thing — ordering against the raw
// `activation_effective_at` column — and everything PUBLISHED derives from the
// second-truncated copy of it.
//
// THE SPLIT IS NOT TIDINESS, and collapsing it reopened a stale-activation
// window. Truncating before the ordering comparison made a still-future cutover
// look past: sampled at 12:00:00.100, a cutover at 12:00:00.400 truncates to the
// same 12:00:00 as the anchor, fails "is it after now", clamps nothing, and the
// old mode is published with a 90-second expiry — so a SHADOW→ENFORCED cutover
// keeps serving unbilled traffic for the life of the cached entry. Ordering is a
// question about the real instants; publication is a question about the wire's
// resolution; they need different values of "now".
func ProjectSubjectStatus(subjectID string, snap SubjectStatusSnapshot, policy StatusPolicy, sampledAt time.Time) (SubjectStatusAnswer, error) {
	if err := ValidateSubjectID(subjectID); err != nil {
		return SubjectStatusAnswer{}, err
	}
	sampledAt = sampledAt.UTC()
	// ONE anchor for everything PUBLISHED, normalized once. Both expiries and the
	// lease's issued_at derive from it, which is what makes the consumer's
	// cache-refresh point and its lease expiry the same instant rather than the
	// same second-ish.
	now := sampledAt.Truncate(time.Second)
	if snap.SubjectState == SubjectAbsent {
		return SubjectStatusAnswer{}, ErrUnavailable(
			"no lifecycle projection exists for billing subject " + subjectID +
				"; a status read must not assume ACTIVE for a subject billing has never seen")
	}
	mode := snap.Wallet.ActivationState
	if !mode.Valid() {
		return SubjectStatusAnswer{}, ErrUnavailable(
			"billing subject " + subjectID + " carries activation state " + string(mode) +
				", which this build does not know; failing closed rather than defaulting to " +
				"DISABLED, which would silently un-bill an enrolled org")
	}

	// THE ENTRY MUST BE USABLE BY THE CONSUMER WHEN THE CONSUMER LOOKS AT IT, not
	// merely in the future when this service decides it.
	//
	// Core refuses a freshly fetched entry unless `now + clock_skew < valid_until`,
	// and its `now` is later than this anchor by the second the truncation dropped
	// plus the read, the encode and the hop. So the margin checked here is the
	// skew PLUS the delivery allowance: without it, an entry can clear the check on
	// this side and be discarded on the other, which turns a refusal that could
	// have named the cutover into core's generic "past its valid_until".
	//
	// It never fires on the ordinary path — a 90s entry against a 60s skew has 30s
	// of headroom — and it fires exactly where the margin is thin, which is the
	// clamped near-cutover entry this check exists for.
	//
	// THE COMPARISON SUBTRACTS RATHER THAN ADDING. `skew + allowance` can overflow
	// int64 even when both operands pass their own range checks — a skew near the
	// maximum whole-second duration plus a two-second allowance wraps NEGATIVE, and
	// a negative floor is one every entry clears. Deriving the remaining lifetime
	// first and then spending it against each bound in turn cannot wrap: both
	// subtrahends are positive and each subtraction only shrinks a positive value.
	validUntil := activationValidUntil(snap.Wallet, policy, now, sampledAt)
	remaining := validUntil.Sub(now)
	if remaining <= policy.PeerClockSkew || remaining-policy.PeerClockSkew <= policy.PeerDeliveryAllowance {
		return SubjectStatusAnswer{}, ErrUnavailable(
			"billing subject " + subjectID + " cannot be issued a usable activation entry: its " +
				"expiry " + validUntil.UTC().Format(time.RFC3339) + " leaves " +
				remaining.String() + ", which does not clear the consumer's " +
				policy.PeerClockSkew.String() + " clock-skew allowance plus the " +
				policy.PeerDeliveryAllowance.String() + " this answer is assumed to spend in " +
				"flight" + scheduledCutoverDetail(snap.Wallet) +
				"; r4-1 requires a cutover's effective_at to be set beyond the maximum cache " +
				"lifetime plus that allowance, and an entry the consumer refuses on arrival is " +
				"not a cache entry")
	}

	available, err := snap.Wallet.Available()
	if err != nil {
		return SubjectStatusAnswer{}, ErrInternal("compute available", err)
	}
	reserved, err := snap.Wallet.Reserved()
	if err != nil {
		return SubjectStatusAnswer{}, ErrInternal("compute reserved", err)
	}

	out := SubjectStatusAnswer{
		BillingSubjectID: subjectID,
		Activation: ActivationAnswer{
			Mode:       mode,
			Epoch:      snap.Wallet.ActivationEpoch,
			ValidUntil: validUntil,
		},
		LedgerBalance:   snap.Wallet.LedgerBalance,
		Available:       available,
		Reserved:        reserved,
		OutstandingDebt: snap.Wallet.OutstandingDebt,
	}

	lease, issued, notAfter, ok, declined := issueStatusLease(subjectID, snap, policy, now, validUntil)
	if ok {
		out.Lease = &lease
		out.LeaseIssuedAt = issued
		out.LeaseNotAfter = notAfter
	} else if declined != "" {
		// The withheld lease names itself. Core answers 503 for a subject with no
		// usable lease, so without this the refusal has no explanation on either side.
		out.LeaseDeclined = declined
	}
	return out, nil
}

// scheduledCutoverDetail names the cutover that clamped the entry, when there is
// one. It is a separate helper so the refusal above cannot dereference a nil
// `activation_effective_at` — the same refusal is also reachable from a
// misconfigured (non-positive) TTL, where there is no cutover to name.
func scheduledCutoverDetail(w Wallet) string {
	if w.ActivationEffectiveAt == nil {
		return ""
	}
	return ", scheduled cutover at " + w.ActivationEffectiveAt.UTC().Format(time.RFC3339)
}

// activationValidUntil computes the authority-issued expiry.
//
// It is `anchor + ActivationTTL`, CLAMPED to a scheduled cutover.
//
// The clamp is the whole reason `activation_effective_at` is read here at all.
// r4-1 puts the obligation on the WRITE side — a cutover must be scheduled beyond
// the maximum cache lifetime plus clock skew — but an entry that outlives a
// cutover is the exact failure two-phase activation exists to prevent, so the
// read side does not simply trust that the obligation was met.
//
// TWO INSTANTS OF "NOW", AND THE SPLIT IS LOAD-BEARING:
//
//   - `sampledAt` at FULL precision decides whether the cutover is still ahead.
//     Both sides of that comparison are real instants — the column is a
//     timestamptz somebody wrote — so comparing truncated copies answers a
//     different question. Truncating first is what let a cutover 300ms away look
//     past: it collapsed onto the anchor, failed `After`, clamped nothing, and the
//     pre-cutover mode was published with a full-lifetime expiry. On a
//     SHADOW→ENFORCED cutover that is unbilled traffic for the life of the cached
//     entry, which is precisely the stale-activation window two-phase activation
//     exists to close.
//   - `anchor`, the truncated copy, is what everything PUBLISHED derives from,
//     including the clamp itself: the wire carries whole seconds, so an
//     untruncated clamp would be rounded by the encoder into a deadline the
//     projection never decided. Down rather than nearest, because the entry must
//     expire no LATER than the cutover.
//
// A cutover truncating onto or before the anchor therefore yields an expiry with
// no usable life left, which the caller's own margin check refuses with the
// cutover named. That is the correct outcome: a cutover that close is inside any
// clock-skew allowance, so the consumer would refuse the entry anyway, and
// refusing here says why.
func activationValidUntil(w Wallet, policy StatusPolicy, anchor, sampledAt time.Time) time.Time {
	validUntil := anchor.Add(policy.ActivationTTL)
	if w.ActivationEffectiveAt == nil {
		return validUntil
	}
	effective := w.ActivationEffectiveAt.UTC()
	if !effective.After(sampledAt) {
		// The cutover has LANDED, so `activation_state` is already the post-cutover
		// mode and there is nothing left for the entry to outlive.
		return validUntil
	}
	if clamped := effective.Truncate(time.Second); clamped.Before(validUntil) {
		return clamped
	}
	return validUntil
}

// issueStatusLease mints the ADR-0001 §10 lease, or declines to.
//
// The lease is an ADVISORY READ (AZ-36): it reserves nothing, appears in no
// `reserved` total and is not capturable, so it is computed rather than stored.
//
// It is DECLINED — not faked — in two cases, and in both the honest answer is
// "no lease", which core reads as "refuse free admission 503":
//
//   - the subject's lifecycle state does not admit free traffic (A0 §1.3). An OK
//     lease for a DELETED or MERGED_AWAY subject would serve free inference to an
//     org whose balance has already been moved somewhere else.
//   - the lease would not fit inside the activation entry (AZ-35). That can only
//     happen when a scheduled cutover has already clamped the entry to less than
//     one lease lifetime, and truncating the lease to fit would be fine — but a
//     zero- or negative-length lease is not, and this is the branch that catches
//     it.
//
// A FROZEN or IN_DEBT subject still gets a lease, deliberately. Those two states
// are exactly what makes core's refusal a specific 403/402 instead of an opaque
// 503, and plan §4.7 requires the debt row to answer 402 for free models too.
//
// The final string is the reason a lease was DECLINED, empty when one was issued.
// It exists so a decline is explicable: the caller logs it, and without it the
// only trace of this branch is core refusing traffic for no stated reason.
func issueStatusLease(
	subjectID string,
	snap SubjectStatusSnapshot,
	policy StatusPolicy,
	now time.Time,
	activationValidUntil time.Time,
) (billingcontract.StatusLease, time.Time, time.Time, bool, string) {
	if !snap.SubjectState.AdmitsFree() {
		return billingcontract.StatusLease{}, time.Time{}, time.Time{}, false, ""
	}
	if snap.Wallet.Tombstoned() {
		return billingcontract.StatusLease{}, time.Time{}, time.Time{}, false, ""
	}

	// `now` is already the second-normalized anchor the whole projection is derived
	// from, so nothing is re-truncated here. Re-truncating only ONE of the two
	// expiries is what put a sub-second hole in the free path: the entry stayed
	// usable for the fraction of a second by which the lease had already expired.
	issued := now
	notAfter := issued.Add(policy.LeaseTTL)
	// AZ-35, applied as an ABSOLUTE comparison rather than a comparison of
	// durations: the lease may not outlive the entry, whatever their spans are.
	if notAfter.After(activationValidUntil) {
		notAfter = activationValidUntil
	}
	if !notAfter.After(issued) {
		return billingcontract.StatusLease{}, time.Time{}, time.Time{}, false, ""
	}

	lease := billingcontract.StatusLease{
		LeaseID:          leaseIDFor(subjectID, snap.Wallet, issued),
		BillingSubjectID: subjectID,
		Status:           snap.Wallet.AdmissionStatus(),
		FreezeEpoch:      snap.Wallet.FreezeEpoch,
		IssuedAtUnix:     issued.Unix(),
		NotAfterUnix:     notAfter.Unix(),
	}
	// The projection re-checks its own output against the bounds the CONSUMER
	// will apply, using the contract's own predicate. Running it here means an
	// inadmissible lease is one this service never emits, rather than one the peer
	// refuses and nobody on this side can explain.
	//
	// The ceiling is the PEER's, not this deployment's LeaseTTL: a lease clamped
	// short by a cutover is still admissible, and checking it against its own
	// configured span would be checking it against a number it deliberately does
	// not have.
	bound := int64(policy.PeerLeaseCeiling / time.Second)
	if problem, ok := lease.ValidateLeaseBound(bound, bound); !ok {
		// THE REASON TRAVELS OUT, rather than being dropped on the floor.
		//
		// This is a defensive self-check on arithmetic a few lines above, so
		// tripping it means that arithmetic changed — and the only symptom visible
		// anywhere else is core refusing free-model traffic with nothing on the
		// billing side explaining why. `_ = problem` made the one component that
		// could explain the refusal the one that stayed silent about it.
		//
		// It is RETURNED rather than logged because this package is pure domain and
		// has no logger; the HTTP layer that calls it does.
		return billingcontract.StatusLease{}, time.Time{}, time.Time{}, false, problem
	}
	return lease, issued, notAfter, true, ""
}

// leaseIDFor derives the lease identifier from the facts the lease certifies.
//
// It is DERIVED rather than random, and that is a deliberate choice with one
// concrete payoff: two replicas answering the same subject from the same wallet
// version at the same second produce the SAME id, so a log line correlating
// leases across replicas means something. A random id would make every
// correlation a per-replica coincidence.
//
// It commits to the wallet `version` as well as the freeze epoch, because the
// epoch alone does not move on every wallet write — two materially different
// wallet states inside one second would otherwise share an id.
//
// It is not a secret and carries no capability: AZ-36 makes the lease advisory,
// so the id identifies an observation and authorises nothing.
func leaseIDFor(subjectID string, w Wallet, issued time.Time) string {
	h := sha256.New()
	for _, part := range []string{
		subjectID,
		strconv.FormatInt(w.Version, 10),
		strconv.FormatInt(w.FreezeEpoch, 10),
		strconv.FormatInt(w.ActivationEpoch, 10),
		strconv.FormatInt(issued.Unix(), 10),
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return "lease_" + hex.EncodeToString(h.Sum(nil)[:16])
}

// Valid reports whether the activation state is one this build knows.
//
// It is checked rather than assumed at the status boundary because the failure
// direction is asymmetric: defaulting an unrecognised state to DISABLED would
// silently un-bill an enrolled org, which is the one outcome the activation
// machinery exists to prevent.
func (s ActivationState) Valid() bool {
	for _, known := range AllActivationStates() {
		if s == known {
			return true
		}
	}
	return false
}
