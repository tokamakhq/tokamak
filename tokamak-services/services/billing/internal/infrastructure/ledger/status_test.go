package ledger

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ── The core-facing status read, against the real store ─────────────────────
//
// These tests exist against Postgres rather than a fake because every property
// under test is a property of the ROW: that the wallet and its lifecycle state
// come out of ONE snapshot, and that the projection over that snapshot passes the
// checks the peer will make on it. A fake store would assert only that this
// package's own structs are copied correctly.
//
// The AZ-34 epoch transitions the lease rests on are pinned next door in
// freezeepoch_test.go, because they are a property of the wallet primitive rather
// than of this read.

// TestReadSubjectStatusReadsWalletAndLifecycleTogether pins the shape of the
// one-round-trip read: the wallet AND the A0 §1.3 lifecycle state, from one
// statement.
func TestReadSubjectStatusReadsWalletAndLifecycleTogether(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5701)
	h.deposit(t, subject, "dep-status-1", "40", nil)

	snap, err := h.store.ReadSubjectStatus(ctx, subject)
	if err != nil {
		t.Fatalf("read subject status: %v", err)
	}
	if snap.Wallet.OrgPublicID != subject {
		t.Fatalf("wallet = %q, want %q", snap.Wallet.OrgPublicID, subject)
	}
	if snap.SubjectState != billing.SubjectActive {
		t.Fatalf("lifecycle state = %q, want ACTIVE; a status read must carry the state, not "+
			"assume it", snap.SubjectState)
	}
	if snap.Wallet.LedgerBalance != money.MustParse("40") {
		t.Fatalf("ledger_balance = %s", snap.Wallet.LedgerBalance)
	}
	if snap.Wallet.AdmissionStatus() != billingcontract.SubjectStatusOK {
		t.Fatalf("admission status = %q, want OK", snap.Wallet.AdmissionStatus())
	}
}

// TestReadSubjectStatusRefusesAnUnprovisionedSubject pins that a status read
// never provisions. Provisioning on read would turn a misrouted request into a
// payer, and the answer for a subject billing has never seen is "I cannot tell
// you", not "here is an empty wallet".
func TestReadSubjectStatusRefusesAnUnprovisionedSubject(t *testing.T) {
	h := newHarness(t)
	_, err := h.store.ReadSubjectStatus(context.Background(), "org_00000000deadbeef")
	if err == nil {
		t.Fatal("an unprovisioned subject must not read as a wallet")
	}
	if pe := billing.AsProtocolError(err); pe.Code != billing.CodeWalletNotFound {
		t.Fatalf("code = %q, want %q", pe.Code, billing.CodeWalletNotFound)
	}
}

// TestStatusSnapshotSeesTheFreezeAndItsEpochTogether is the reason the read is
// one statement.
//
// Two reads are two MVCC snapshots, and a freeze committing between them yields a
// lease that says OK while carrying the epoch bump that was supposed to
// invalidate it — AZ-34 defeated by a race rather than by a bug in the rule. One
// statement makes the pairing structural.
func TestStatusSnapshotSeesTheFreezeAndItsEpochTogether(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5706)
	h.deposit(t, subject, "dep-pair", "10", nil)

	before, err := h.store.ReadSubjectStatus(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetFreeze(ctx, billing.FreezeCommand{
		SubjectID: subject, Freeze: true, Reason: "pairing", Actor: "test", Now: fixedNow,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.ReadSubjectStatus(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if after.Wallet.AdmissionStatus() != billingcontract.SubjectStatusFrozen {
		t.Fatalf("status = %q, want FROZEN", after.Wallet.AdmissionStatus())
	}
	if after.Wallet.FreezeEpoch <= before.Wallet.FreezeEpoch {
		t.Fatalf("the FROZEN snapshot carries epoch %d and the OK one carried %d; the state and "+
			"the epoch that invalidates it must move together",
			after.Wallet.FreezeEpoch, before.Wallet.FreezeEpoch)
	}
}

// TestProjectedStatusIsAdmissibleByTheCoreSideChecks runs the projection over a
// real wallet and applies, verbatim, the checks core makes on the answer.
//
// It is the contract test proper: every one of these is a refusal on the core
// side, so a projection that fails any of them is a deployment where the paid
// path 503s or the free path never admits — and neither failure is visible from
// this side without asserting the peer's rules here.
func TestProjectedStatusIsAdmissibleByTheCoreSideChecks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x5707)
	h.deposit(t, subject, "dep-project", "12.5", nil)

	snap, err := h.store.ReadSubjectStatus(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	policy := billing.DefaultStatusPolicy()
	answer, err := billing.ProjectSubjectStatus(subject, snap, policy, fixedNow)
	if err != nil {
		t.Fatalf("project: %v", err)
	}

	// r4-1: the expiry is authority-issued and must be usable when it arrives.
	if !answer.Activation.ValidUntil.After(fixedNow) {
		t.Fatalf("valid_until %s is not in the future", answer.Activation.ValidUntil)
	}
	// The floor core's clock-skew allowance puts under the TTL. Core refuses an
	// entry whose valid_until is inside its skew window, and its default is 1m.
	if answer.Activation.ValidUntil.Sub(fixedNow) <= time.Minute {
		t.Fatalf("valid_until is only %s ahead; core's default clock-skew allowance is 1m and it "+
			"REFUSES an entry that arrives inside it, so every status read would fail",
			answer.Activation.ValidUntil.Sub(fixedNow))
	}
	if answer.Lease == nil {
		t.Fatal("a funded, unfrozen, ACTIVE subject must get a lease; without one every free " +
			"model request is refused 503 (AT-5)")
	}
	// AZ-35, as core evaluates it: an ABSOLUTE comparison against the entry, and a
	// span inside the configured ceiling.
	if answer.LeaseNotAfter.After(answer.Activation.ValidUntil) {
		t.Fatalf("the lease (not_after %s) outlives the activation entry (valid_until %s); AZ-35 "+
			"forbids it", answer.LeaseNotAfter, answer.Activation.ValidUntil)
	}
	bound := int64(policy.LeaseTTL / time.Second)
	if problem, ok := answer.Lease.ValidateLeaseBound(bound, bound); !ok {
		t.Fatalf("the lease fails the contract's own bound check: %s", problem)
	}
	// AZ-33: the lease must actually admit for a subject that is fine.
	if !answer.Lease.LeaseAdmits(fixedNow.Unix(), 0) {
		t.Fatalf("the lease refuses a funded, unfrozen subject (status %q, not_after %d)",
			answer.Lease.Status, answer.Lease.NotAfterUnix)
	}
	if answer.Available != money.MustParse("12.5") {
		t.Fatalf("available = %s", answer.Available)
	}
}
