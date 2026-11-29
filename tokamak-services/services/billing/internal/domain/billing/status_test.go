package billing

import (
	"errors"
	"math"
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

var statusNow = time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

// maxWholeSecondsForTest is the largest second count a time.Duration can hold. It
// is restated here rather than exported from the transport, because the overflow
// case below is about the DOMAIN's arithmetic and must fail even if the reader
// that produces those seconds is changed.
const maxWholeSecondsForTest = int64(math.MaxInt64) / int64(time.Second)

func activeSnapshot() SubjectStatusSnapshot {
	return SubjectStatusSnapshot{
		SubjectState: SubjectActive,
		Wallet: Wallet{
			WalletID:            "w-1",
			OrgPublicID:         "org_0123456789abcdef",
			ActivationState:     ActivationEnforced,
			ActivationEpoch:     12,
			Version:             7,
			LedgerBalance:       money.MustParse("12.5"),
			GrantRemainingTotal: money.MustParse("12.5"),
		},
	}
}

// withTTLs is the default policy with the two published bounds replaced, so a
// case names only the numbers it is about.
func withTTLs(activation, lease time.Duration) StatusPolicy {
	p := DefaultStatusPolicy()
	p.ActivationTTL, p.LeaseTTL = activation, lease
	return p
}

// TestStatusPolicyRefusesAnUnusablePair pins the boot check.
//
// Every case below is a total outage of one admission path with a healthy
// billing service on both sides of it, produced by one environment variable. The
// three peer-relative ones are the reason the policy mirrors core's knobs at all:
// without them Validate can only check the single inequality billing owns, and
// the three that actually bite are invisible until traffic hits.
func TestStatusPolicyRefusesAnUnusablePair(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy StatusPolicy
		// why names the failure the operator would otherwise have had to diagnose
		// from production symptoms.
		why string
	}{
		{"no activation ttl", withTTLs(0, 30*time.Second),
			"an entry with no lifetime is not a cache entry"},
		{"no lease ttl", withTTLs(90*time.Second, 0),
			"a lease with no lifetime admits nothing"},
		{"lease outlives the entry", withTTLs(30*time.Second, 31*time.Second),
			"AZ-35: the stale-SHADOW window reopened"},
		{"entry inside the peer's skew", withTTLs(30*time.Second, 30*time.Second),
			"core refuses every entry on arrival, so BOTH paths 503"},
		{"entry inside the skew once delivery is accounted for", withTTLs(62*time.Second, 2*time.Second),
			"62s clears the 60s skew and not the 5s this answer spends in flight"},
		{"lease over the peer's ceiling", withTTLs(90*time.Second, 60*time.Second),
			"core refuses every lease, so no free request is ever admitted"},
		{"lease shorter than the peer's refresh interval", withTTLs(90*time.Second, 10*time.Second),
			"a 20s hole in the free path on every refresh cycle"},
		{"no peer skew to check against", StatusPolicy{
			ActivationTTL: 90 * time.Second, LeaseTTL: 30 * time.Second,
			PeerLeaseCeiling: 30 * time.Second,
		}, "a zero bound checks nothing"},
		{"a negative delivery allowance", func() StatusPolicy {
			p := DefaultStatusPolicy()
			p.PeerDeliveryAllowance = -time.Second
			return p
		}(), "it would credit the entry with time it never had"},
		{"an unrepresentable activation TTL", func() StatusPolicy {
			p := DefaultStatusPolicy()
			p.ActivationTTL = OutOfRangeTTL
			return p
		}(), "a wrapped duration passes every inequality while sizing nothing"},
		{"an unrepresentable lease TTL", func() StatusPolicy {
			p := DefaultStatusPolicy()
			p.LeaseTTL = OutOfRangeTTL
			return p
		}(), "same, on the other bound"},
		{"peer bounds whose SUM overflows", StatusPolicy{
			// Each field passes its own range check; `skew + allowance` wraps
			// NEGATIVE, and an activation TTL compared against a negative floor
			// passes every time. The check subtracts instead of adding, so this is
			// refused.
			ActivationTTL:         time.Duration(maxWholeSecondsForTest) * time.Second,
			LeaseTTL:              time.Second,
			PeerClockSkew:         time.Duration(maxWholeSecondsForTest-1) * time.Second,
			PeerDeliveryAllowance: 2 * time.Second,
			PeerLeaseCeiling:      time.Second,
		}, "a wrapped floor is one every entry clears"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err == nil {
				t.Fatalf("the policy must be refused at boot: %s", tc.why)
			}
		})
	}
	if err := DefaultStatusPolicy().Validate(); err != nil {
		t.Fatalf("the default policy must be valid: %v", err)
	}
}

// TestDefaultPolicyFitsCoreDefaults pins the arithmetic the two defaults were
// chosen for, because the relation is the whole reason those two numbers and not
// two rounder ones.
//
// Core refuses an entry whose valid_until is inside its clock-skew allowance
// (1m), which floors the activation TTL; core refuses a lease longer than its
// TOKAMAK_BILLING_ACTIVATION_LEASE_TTL (30s), which caps the lease; and core
// serves the lease out of the SAME cache entry, so a lease that expires before
// the entry leaves free traffic refused until the entry does.
func TestDefaultPolicyFitsCoreDefaults(t *testing.T) {
	// Core's own defaults, restated as literals rather than read from the policy's
	// mirrored fields: the point of this test is that the mirror is CORRECT, and
	// comparing the mirror to itself would prove nothing.
	const coreClockSkew = time.Minute
	const coreLeaseCeiling = 30 * time.Second
	p := DefaultStatusPolicy()

	if p.PeerClockSkew != coreClockSkew || p.PeerLeaseCeiling != coreLeaseCeiling {
		t.Fatalf("the mirrored peer bounds (%s skew, %s ceiling) have drifted from core's "+
			"defaults (%s, %s); the boot check would then bless a pair core refuses",
			p.PeerClockSkew, p.PeerLeaseCeiling, coreClockSkew, coreLeaseCeiling)
	}
	if p.ActivationTTL <= coreClockSkew {
		t.Fatalf("activation TTL %s is not above core's %s skew allowance; core refuses an entry "+
			"that arrives inside it", p.ActivationTTL, coreClockSkew)
	}
	if p.LeaseTTL > coreLeaseCeiling {
		t.Fatalf("lease TTL %s exceeds core's %s AZ-35 ceiling", p.LeaseTTL, coreLeaseCeiling)
	}
	if got := p.ActivationTTL - coreClockSkew; got != p.LeaseTTL {
		t.Fatalf("core refreshes the entry every %s but the lease lives %s; the gap is a window "+
			"in which free traffic is refused with a perfectly healthy billing service",
			got, p.LeaseTTL)
	}
}

// TestProjectionIssuesTheThreeFacts pins the happy path field by field.
func TestProjectionIssuesTheThreeFacts(t *testing.T) {
	p := DefaultStatusPolicy()
	got, err := ProjectSubjectStatus("org_0123456789abcdef", activeSnapshot(), p, statusNow)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if got.Activation.Mode != ActivationEnforced || got.Activation.Epoch != 12 {
		t.Fatalf("activation = %+v", got.Activation)
	}
	if want := statusNow.Add(p.ActivationTTL); !got.Activation.ValidUntil.Equal(want) {
		t.Fatalf("valid_until = %s, want %s", got.Activation.ValidUntil, want)
	}
	if got.Lease == nil {
		t.Fatal("an ACTIVE, unfrozen, solvent subject must get a lease")
	}
	if got.Lease.Status != billingcontract.SubjectStatusOK {
		t.Fatalf("lease status = %q", got.Lease.Status)
	}
	if got.Lease.BillingSubjectID != "org_0123456789abcdef" {
		t.Fatalf("the lease names %q; core refuses a lease for another subject",
			got.Lease.BillingSubjectID)
	}
	if span := got.LeaseNotAfter.Sub(got.LeaseIssuedAt); span != p.LeaseTTL {
		t.Fatalf("lease span = %s, want %s", span, p.LeaseTTL)
	}
	if got.LeaseNotAfter.After(got.Activation.ValidUntil) {
		t.Fatal("AZ-35: the lease must not outlive the activation entry")
	}
	if got.Available != money.MustParse("12.5") {
		t.Fatalf("available = %s", got.Available)
	}
}

// TestProjectionRefusesWhatItCannotEstablish pins the fail-closed branches. Each
// one is a case where answering would mean asserting a fact billing does not
// have.
func TestProjectionRefusesWhatItCannotEstablish(t *testing.T) {
	p := DefaultStatusPolicy()
	t.Run("absent lifecycle projection", func(t *testing.T) {
		snap := activeSnapshot()
		snap.SubjectState = SubjectAbsent
		if _, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow); err == nil {
			t.Fatal("a subject with no lifecycle row must be refused, not assumed ACTIVE")
		}
	})
	t.Run("unknown activation state", func(t *testing.T) {
		snap := activeSnapshot()
		snap.Wallet.ActivationState = ActivationState("ENFORCED_V2")
		_, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
		if err == nil {
			t.Fatal("an unrecognised activation state must fail closed, never default to DISABLED")
		}
		if pe := AsProtocolError(err); pe.Code != CodeBillingUnavailable {
			t.Fatalf("code = %q, want %q", pe.Code, CodeBillingUnavailable)
		}
	})
	t.Run("malformed subject", func(t *testing.T) {
		_, err := ProjectSubjectStatus("not-an-org", activeSnapshot(), p, statusNow)
		if !errors.Is(err, ErrInvalidSubjectID) {
			t.Fatalf("err = %v, want the BS-2 refusal", err)
		}
	})
}

// TestLeaseIsWithheldWhereItCannotBeHonest pins the two cases where the answer is
// activation-without-a-lease. Core reads that as "refuse free admission 503",
// which is the correct direction: AT-5 forbids resting a free admission on a
// status nobody established.
func TestLeaseIsWithheldWhereItCannotBeHonest(t *testing.T) {
	p := DefaultStatusPolicy()
	for _, tc := range []struct {
		name  string
		mutit func(*SubjectStatusSnapshot)
	}{
		{"lifecycle refuses free traffic", func(s *SubjectStatusSnapshot) { s.SubjectState = SubjectArchived }},
		{"terminal lifecycle", func(s *SubjectStatusSnapshot) { s.SubjectState = SubjectMergedAway }},
		{"tombstoned wallet", func(s *SubjectStatusSnapshot) {
			at := statusNow.Add(-time.Hour)
			s.Wallet.TombstonedAt = &at
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := activeSnapshot()
			tc.mutit(&snap)
			got, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
			if err != nil {
				t.Fatalf("the activation half must still be served: %v", err)
			}
			if got.Lease != nil {
				t.Fatalf("a lease was issued (%q); free traffic for this subject would be admitted",
					got.Lease.Status)
			}
			if got.Activation.Mode != ActivationEnforced {
				t.Fatalf("activation was dropped along with the lease: %+v", got.Activation)
			}
		})
	}
}

// TestFrozenAndInDebtStillGetALease pins the opposite: those two states are
// exactly what makes core's refusal a specific 403/402 rather than an opaque 503,
// and plan §4.7 requires the debt row to answer 402 for free models too.
func TestFrozenAndInDebtStillGetALease(t *testing.T) {
	p := DefaultStatusPolicy()
	frozenAt := statusNow.Add(-time.Minute)

	frozen := activeSnapshot()
	frozen.Wallet.FrozenAt = &frozenAt
	frozen.Wallet.FreezeEpoch = 4
	got, err := ProjectSubjectStatus("org_0123456789abcdef", frozen, p, statusNow)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lease == nil || got.Lease.Status != billingcontract.SubjectStatusFrozen {
		t.Fatalf("a frozen subject must lease a FROZEN status so the refusal can be the freeze "+
			"response rather than a retryable 503; got %+v", got.Lease)
	}
	if got.Lease.FreezeEpoch != 4 {
		t.Fatalf("freeze_epoch = %d, want the wallet's", got.Lease.FreezeEpoch)
	}
	if got.Lease.LeaseAdmits(statusNow.Unix(), 4) {
		t.Fatal("a FROZEN lease must not admit")
	}

	debt := activeSnapshot()
	debt.Wallet.OutstandingDebt = money.MustParse("3")
	debt.Wallet.GrantRemainingTotal = money.MustParse("15.5")
	got, err = ProjectSubjectStatus("org_0123456789abcdef", debt, p, statusNow)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lease == nil || got.Lease.Status != billingcontract.SubjectStatusInDebt {
		t.Fatalf("a subject in debt must lease IN_DEBT so the free refusal can be the 402 the "+
			"plan §4.7 debt row requires; got %+v", got.Lease)
	}
}

// TestScheduledCutoverClampsTheEntry pins the r4-1 read-side guard.
//
// The obligation is on the WRITE side — a cutover must be scheduled beyond the
// maximum cache lifetime plus skew — but an entry that outlives a cutover is
// exactly the failure two-phase activation exists to prevent, so the read side
// does not simply trust that the obligation was met.
func TestScheduledCutoverClampsTheEntry(t *testing.T) {
	p := DefaultStatusPolicy()

	t.Run("a cutover inside the peer's skew is refused, not shortened", func(t *testing.T) {
		// An entry that would arrive inside core's clock-skew allowance is one core
		// throws away, so serving it is a 503 whose stated reason is core's generic
		// "past its valid_until" rather than the cutover that caused it. Refusing
		// here names the cause and the r4-1 obligation the write side missed.
		snap := activeSnapshot()
		at := statusNow.Add(20 * time.Second)
		snap.Wallet.ActivationEffectiveAt = &at
		_, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
		if err == nil {
			t.Fatal("a 20s entry is inside the 1m skew allowance and must be refused")
		}
		if pe := AsProtocolError(err); pe.Code != CodeBillingUnavailable {
			t.Fatalf("code = %q, want %q", pe.Code, CodeBillingUnavailable)
		}
	})

	t.Run("a cutover just past the skew is refused too, because of the flight time", func(t *testing.T) {
		// THE BOUNDARY CASE, and the one a skew-only check got wrong. The anchor is
		// sampled before the read and truncated down, so core evaluates this answer
		// LATER than `statusNow` — by the dropped second plus the read and the hop.
		// An entry at skew + 1s clears a skew-only comparison here and is discarded
		// there, which turns a refusal that could have named the cutover into core's
		// generic one.
		for _, ahead := range []time.Duration{
			p.PeerClockSkew + time.Second,
			p.PeerClockSkew + p.PeerDeliveryAllowance,
		} {
			snap := activeSnapshot()
			at := statusNow.Add(ahead)
			snap.Wallet.ActivationEffectiveAt = &at
			// Fractional, because the anchor really is: the projection truncates it
			// down and the lost fraction is part of what the allowance covers.
			anchor := statusNow.Add(900 * time.Millisecond)
			if _, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, anchor); err == nil {
				t.Fatalf("an entry %s ahead does not clear the %s skew plus the %s delivery "+
					"allowance and must be refused", ahead, p.PeerClockSkew, p.PeerDeliveryAllowance)
			}
		}
	})

	t.Run("a cutover beyond the skew shortens the entry and the lease with it", func(t *testing.T) {
		snap := activeSnapshot()
		// Deliberately sub-second: the column is a timestamptz somebody wrote, the
		// wire carries whole seconds, and the clamp must truncate DOWN so the entry
		// expires no later than the cutover rather than being rounded past it.
		at := statusNow.Add(75*time.Second + 400*time.Millisecond)
		snap.Wallet.ActivationEffectiveAt = &at
		want := statusNow.Add(75 * time.Second)
		got, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Activation.ValidUntil.Equal(want) {
			t.Fatalf("valid_until = %s, want the cutover instant truncated down to %s",
				got.Activation.ValidUntil, want)
		}
		if got.Lease == nil {
			t.Fatal("a 75s window still fits a 30s lease")
		}
		if got.LeaseNotAfter.After(want) {
			t.Fatalf("the lease (%s) survives the cutover (%s)", got.LeaseNotAfter, want)
		}
	})

	t.Run("a past cutover clamps nothing", func(t *testing.T) {
		snap := activeSnapshot()
		at := statusNow.Add(-time.Hour)
		snap.Wallet.ActivationEffectiveAt = &at
		got, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
		if err != nil {
			t.Fatal(err)
		}
		if want := statusNow.Add(p.ActivationTTL); !got.Activation.ValidUntil.Equal(want) {
			t.Fatalf("valid_until = %s, want %s; the mode being reported IS the post-cutover one",
				got.Activation.ValidUntil, want)
		}
	})

	t.Run("a sub-second cutover is not lost to truncation", func(t *testing.T) {
		// THE REGRESSION. Truncating the cutover before asking whether it is still
		// ahead collapsed it onto the anchor: sampled at .100, a cutover at .400
		// became the same whole second, failed "is it after now", clamped nothing,
		// and the PRE-cutover mode was published with a full 90-second expiry. On a
		// SHADOW→ENFORCED cutover that is unbilled traffic for the life of the
		// cached entry — the stale-activation window two-phase activation exists to
		// close.
		//
		// The correct answer is a refusal: a cutover that close is inside any
		// clock-skew allowance, so the entry has no usable life and the margin check
		// says so with the cutover named.
		for _, tc := range []struct {
			name          string
			sampledOffset time.Duration
			cutoverOffset time.Duration
		}{
			{"cutover later in the same second", 100 * time.Millisecond, 400 * time.Millisecond},
			{"cutover in the next second", 900 * time.Millisecond, 1100 * time.Millisecond},
			{"cutover one nanosecond ahead", 0, time.Nanosecond},
		} {
			t.Run(tc.name, func(t *testing.T) {
				snap := activeSnapshot()
				at := statusNow.Add(tc.cutoverOffset)
				snap.Wallet.ActivationEffectiveAt = &at
				got, err := ProjectSubjectStatus("org_0123456789abcdef", snap,
					p, statusNow.Add(tc.sampledOffset))
				if err == nil {
					t.Fatalf("a cutover %s away was not clamped: valid_until = %s, which outlives "+
						"the cutover at %s", tc.cutoverOffset, got.Activation.ValidUntil, at)
				}
				if pe := AsProtocolError(err); pe.Code != CodeBillingUnavailable {
					t.Fatalf("code = %q, want %q", pe.Code, CodeBillingUnavailable)
				}
			})
		}
	})

	t.Run("a cutover due exactly now clamps nothing", func(t *testing.T) {
		// `activation_effective_at` at or before `now` means the cutover has
		// LANDED, so `activation_state` is already the post-cutover mode and there
		// is nothing left for the entry to outlive. The write side's obligation is
		// the other direction: schedule a FUTURE cutover beyond one cache lifetime
		// plus skew (r4-1).
		snap := activeSnapshot()
		at := statusNow
		snap.Wallet.ActivationEffectiveAt = &at
		got, err := ProjectSubjectStatus("org_0123456789abcdef", snap, p, statusNow)
		if err != nil {
			t.Fatal(err)
		}
		if want := statusNow.Add(p.ActivationTTL); !got.Activation.ValidUntil.Equal(want) {
			t.Fatalf("valid_until = %s, want %s", got.Activation.ValidUntil, want)
		}
	})
}

// TestProjectionRefusesAnUnusableEntryEvenOffTheBootPath pins the guard that
// stands behind StatusPolicy.Validate.
//
// The boot check is the primary defence, but the projection is an exported
// function and the branch it protects is the one that would hand core an entry
// that arrives already expired — a refusal core reports one hop later with a
// vaguer reason. Refusing here names the cause.
func TestProjectionRefusesAnUnusableEntryEvenOffTheBootPath(t *testing.T) {
	unusable := StatusPolicy{ActivationTTL: 0, LeaseTTL: 30 * time.Second}
	_, err := ProjectSubjectStatus("org_0123456789abcdef", activeSnapshot(), unusable, statusNow)
	if err == nil {
		t.Fatal("an entry with no lifetime must be refused, not served")
	}
	if pe := AsProtocolError(err); pe.Code != CodeBillingUnavailable {
		t.Fatalf("code = %q, want %q", pe.Code, CodeBillingUnavailable)
	}
}

// TestFractionalAnchorLeavesNoGapInTheFreePath is the sub-second regression this
// projection had and the reason both expiries come from ONE normalized anchor.
//
// Core derives its cache-refresh point from `valid_until − clock_skew` and its
// free-admission cutoff from `not_after`. When only the lease was truncated to
// the second, an anchor at .900 produced an entry core kept until X+30.900 and a
// lease that expired at X+30.000 — 900ms of free-model 503s, on every refresh
// cycle, with a healthy billing service. The hole is invisible at whole-second
// anchors, which is exactly why this test walks fractional ones.
func TestFractionalAnchorLeavesNoGapInTheFreePath(t *testing.T) {
	p := DefaultStatusPolicy()
	for _, frac := range []time.Duration{
		0, time.Nanosecond, 1 * time.Millisecond, 499 * time.Millisecond,
		500 * time.Millisecond, 900 * time.Millisecond,
		time.Second - time.Nanosecond,
	} {
		anchor := statusNow.Add(frac)
		got, err := ProjectSubjectStatus("org_0123456789abcdef", activeSnapshot(), p, anchor)
		if err != nil {
			t.Fatalf("frac %s: %v", frac, err)
		}
		if got.Lease == nil {
			t.Fatalf("frac %s: no lease", frac)
		}
		// The instant core stops serving the cached entry, which is the instant the
		// lease has to survive to.
		refreshAt := got.Activation.ValidUntil.Add(-p.PeerClockSkew)
		if got.LeaseNotAfter.Before(refreshAt) {
			t.Fatalf("frac %s: the lease expires at %s but the entry is served until %s; free "+
				"requests are refused for the %s in between",
				frac, got.LeaseNotAfter, refreshAt, refreshAt.Sub(got.LeaseNotAfter))
		}
		// Every published instant is on a whole second, because the wire carries
		// whole seconds and a value that is not already there would be rounded by
		// the encoder into a different deadline from the one that was decided.
		for name, at := range map[string]time.Time{
			"valid_until": got.Activation.ValidUntil,
			"issued_at":   got.LeaseIssuedAt,
			"not_after":   got.LeaseNotAfter,
		} {
			if at.Nanosecond() != 0 {
				t.Fatalf("frac %s: %s = %s carries sub-second precision", frac, name, at)
			}
		}
		// And the lease is never stamped later than the anchor the caller sampled
		// before reading the snapshot.
		if got.LeaseIssuedAt.After(anchor) {
			t.Fatalf("frac %s: issued_at %s postdates the anchor %s", frac, got.LeaseIssuedAt, anchor)
		}
	}
}

// TestLeaseIDIsDerivedFromTheFactsItCertifies pins the derivation. Two replicas
// answering the same subject from the same wallet version at the same second
// produce the same id, so a log line correlating leases across replicas means
// something; a change to any certified fact changes it.
func TestLeaseIDIsDerivedFromTheFactsItCertifies(t *testing.T) {
	p := DefaultStatusPolicy()
	base := activeSnapshot()
	first, err := ProjectSubjectStatus("org_0123456789abcdef", base, p, statusNow)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ProjectSubjectStatus("org_0123456789abcdef", base, p, statusNow)
	if err != nil {
		t.Fatal(err)
	}
	if first.Lease.LeaseID != again.Lease.LeaseID {
		t.Fatalf("the same snapshot produced two lease ids: %q and %q",
			first.Lease.LeaseID, again.Lease.LeaseID)
	}
	moved := base
	moved.Wallet.FreezeEpoch++
	changed, err := ProjectSubjectStatus("org_0123456789abcdef", moved, p, statusNow)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Lease.LeaseID == first.Lease.LeaseID {
		t.Fatal("a freeze-epoch bump must produce a different lease id")
	}
}
