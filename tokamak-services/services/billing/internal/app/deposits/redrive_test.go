package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The provider's idempotency key is CRASH RECOVERY WITH AN EXPIRY.
//
// A deposit is written before Stripe is contacted, with the idempotency key it
// will present, so a crash between "we decided to charge" and "we charged" is
// recoverable: the retry presents the same key and Stripe replays its own
// answer. That guarantee is Stripe's, and Stripe keeps a key for 24 hours.
//
// Past the window the key is just a string and the "retry" is an unconditional
// create. If the original create had actually SUCCEEDED before the crash, the
// re-drive makes a SECOND live session for one deposit — two chances to pay —
// and the deposit's session column is write-once, so a customer paying on
// whichever session was not recorded presents an id that disagrees with the
// bound one. Verification refuses and the money is taken with no credit. That is
// the worst outcome in the system, reached by a retry that looks like recovery.

// crashedCreate produces the state the window governs: a durable deposit with no
// checkout session, because the provider call failed.
func crashedCreate(t *testing.T, h *harness, subject, key string) string {
	t.Helper()
	h.stripe.setFailNextSessionCreate()
	_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: key, Amount: "25.00", Currency: "USD",
	})
	if err == nil {
		t.Fatal("the create was supposed to fail at the provider")
	}
	// The deposit is durable even though the provider call failed — that is the
	// PENDING-before-provider ordering, and it is what makes any recovery
	// possible at all.
	deps, lerr := h.store.ListNonterminalDeposits(context.Background(),
		billing.DepositSweepQuery{Limit: 10, Now: h.now})
	if lerr != nil {
		t.Fatal(lerr)
	}
	for _, d := range deps {
		if d.SubjectID == subject && d.ProviderSessionID == "" {
			return d.DepositID
		}
	}
	t.Fatal("no session-less deposit was left behind by the crashed create")
	return ""
}

// TestACrashedCreateIsRedrivenInsideTheWindow is the recovery the persisted key
// exists for, and the control for the test below.
func TestACrashedCreateIsRedrivenInsideTheWindow(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBC01)
	depositID := crashedCreate(t, h, subject, "op-redrive-ok")

	h.advance(time.Hour) // well inside Stripe's 24h retention
	out := h.sweep(t, deposits.ScanFull)
	if out.Failed != 0 {
		t.Fatalf("the sweep failed %d deposits; a re-drive inside the window must succeed", out.Failed)
	}
	d := h.deposit(t, depositID)
	if d.ProviderSessionID == "" {
		t.Fatal("the sweep must re-drive a session-less deposit inside the window")
	}
	// And it settles normally afterwards, so the re-drive produced a usable
	// session rather than merely a row update.
	h.stripe.pay(d.ProviderSessionID)
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, depositID, "25.00")
}

// TestACrashedCreatePastTheWindowIsParked pins the gate.
//
// The machine stops driving and says so, loudly, rather than making an unsafe
// create. The deposit stays nonterminal with its reason recorded and is listed by
// AGE on the ops surface, which is what "parked for operator review" means with
// no new state to model.
func TestACrashedCreatePastTheWindowIsParked(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBC02)
	depositID := crashedCreate(t, h, subject, "op-redrive-late")

	h.advance(48 * time.Hour) // past Stripe's retention
	out := h.sweep(t, deposits.ScanFull)
	if out.Failed != 1 {
		t.Fatalf("the sweep reported %d failures, want 1: an unsafe re-drive must be refused",
			out.Failed)
	}
	d := h.deposit(t, depositID)
	if d.ProviderSessionID != "" {
		t.Fatalf("a session was created past the idempotency window: %q", d.ProviderSessionID)
	}
	if d.LastError == "" {
		t.Error("a parked deposit must record why the machine stopped")
	}
	// Nonterminal on purpose: the provider never said anything, so nothing may
	// claim it did. Only an operator close ends it.
	if !d.Nonterminal() {
		t.Error("parking must not invent a terminal provider verdict")
	}
	if !d.CreditedPrincipal.IsZero() {
		t.Errorf("credited %s for a deposit that never had a session", d.CreditedPrincipal)
	}

	// A client retry with the same key gets the refusal too, rather than a second
	// checkout URL — the interactive path shares the gate.
	_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: "op-redrive-late", Amount: "25.00", Currency: "USD",
	})
	if err == nil {
		t.Fatal("a retry past the window must not mint a second session")
	}
	if pe := billing.AsProtocolError(err); pe == nil || pe.Code != billing.CodeOperatorReview {
		t.Errorf("error = %v, want %s", err, billing.CodeOperatorReview)
	}

	// And an operator can still resolve it, which is the whole point of parking
	// rather than looping.
	if _, err := h.store.CloseDepositManually(context.Background(), billing.CloseDepositCommand{
		DepositID: depositID, Actor: "oncall@tokamak.test",
		Reason: "crashed create past the idempotency window; no session ever existed",
		Now:    h.now,
	}); err != nil {
		t.Fatalf("an operator must be able to close a parked deposit: %v", err)
	}
	if again := h.sweep(t, deposits.ScanFull); again.Visited != 0 {
		t.Errorf("a closed deposit is still swept (%d)", again.Visited)
	}
}

// TestAutomaticRedriveCanBeDisabled pins the off-position.
//
// A deployment that would rather have a human look at every crashed create says
// so with a negative window. Zero cannot mean "off" for the usual reason: it is
// what an unset variable produces.
func TestAutomaticRedriveCanBeDisabled(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBC03)
	depositID := crashedCreate(t, h, subject, "op-redrive-off")

	svc := h.serviceWithProviderWindow(t, -1)
	h.advance(time.Minute) // well inside any window
	out, err := svc.Scan(context.Background(), deposits.ScanOptions{
		Kind: deposits.ScanFull, Limit: 100, AlertAfter: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Failed != 1 {
		t.Fatalf("with re-drive disabled the sweep reported %d failures, want 1", out.Failed)
	}
	if d := h.deposit(t, depositID); d.ProviderSessionID != "" {
		t.Errorf("a session was created with automatic re-drive disabled: %q",
			d.ProviderSessionID)
	}
}
