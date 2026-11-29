package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The persisted provider request, and the two cases it exists for.
//
// A provider idempotency key is bound to the request BODY. Persisting the key
// before the first call — which this service always did — is therefore only half
// the mechanism: a retry that RECOMPUTES the body presents the same key with
// different parameters and is rejected outright. The body used to carry an
// `expires_at` derived from the retrying process's clock, so it always differed.

// TestAmbiguousSuccessIsRecoveredByteIdentically is the case that cannot be
// resolved any other way.
//
// The provider created the session and the response was lost. The caller does not
// know whether it charged the customer, and both guesses are bad: give up and a
// paid session is abandoned; create again and there are two payable sessions for
// one deposit. The only correct move is to ask the same question and get the same
// answer, and that requires the same bytes.
func TestAmbiguousSuccessIsRecoveredByteIdentically(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBE01)

	// The session IS created at the provider; the response is dropped.
	h.stripe.setDropNextSessionResponse()
	if _, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: "op-ambiguous", Amount: "25.00", Currency: "USD",
	}); err == nil {
		t.Fatal("the create was supposed to lose its response")
	}
	_, created, _ := h.stripe.counts()
	if created != 1 {
		t.Fatalf("the provider created %d sessions, want 1", created)
	}

	// The deposit is durable with no session recorded — the ambiguous state.
	dep := h.sessionlessDeposit(t, subject)

	// The sweep re-drives. The body is the PERSISTED one, so the provider replays
	// its own answer instead of rejecting the key or minting a second session.
	h.advance(time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.Failed != 0 {
		t.Fatalf("the re-drive failed (%d); a persisted body must be accepted under the same key",
			out.Failed)
	}
	_, createdAfter, _ := h.stripe.counts()
	if createdAfter != 1 {
		t.Fatalf("the re-drive created a SECOND session (%d total)", createdAfter)
	}
	recovered := h.deposit(t, dep.DepositID)
	if recovered.ProviderSessionID == "" {
		t.Fatal("the re-drive must bind the session the first attempt created")
	}

	// And it is a usable session: the customer pays it and the deposit settles.
	h.stripe.pay(recovered.ProviderSessionID)
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, dep.DepositID, "25.00")
}

// TestASecretRotationDoesNotStrandAnInFlightDeposit is the other half.
//
// The product-binding tag is part of the request body, so rotating the minting
// secret changes the body for anything created afterwards. If the re-drive
// recomputed the tag, every deposit in flight across a rotation would present the
// same idempotency key with a different body and be rejected — a rotation would
// strand exactly the deposits that most need recovering. The persisted body makes
// the rotation a non-event for them.
func TestASecretRotationDoesNotStrandAnInFlightDeposit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBE02)

	h.stripe.setDropNextSessionResponse()
	if _, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: "op-rotate", Amount: "25.00", Currency: "USD",
	}); err == nil {
		t.Fatal("the create was supposed to lose its response")
	}
	dep := h.sessionlessDeposit(t, subject)

	// The operator rotates: a NEW minting secret, with the old one kept for
	// verification. This is the supported two-step shape.
	const newSecret = "b3-test-deposit-binding-secret-0002"
	rotated := h.serviceWith(t, func(c *deposits.Config) {
		c.BindingSecrets = []string{newSecret, testBindingSecret}
	})

	// The re-drive runs under the rotated service and must still succeed.
	h.advance(time.Hour)
	out, err := rotated.Scan(context.Background(), deposits.ScanOptions{
		Kind: deposits.ScanFull, Limit: 100, AlertAfter: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Failed != 0 {
		t.Fatalf("the re-drive failed across a secret rotation (%d); the persisted body is what "+
			"makes a rotation safe for in-flight deposits", out.Failed)
	}
	_, created, _ := h.stripe.counts()
	if created != 1 {
		t.Fatalf("the rotation produced a second session (%d total)", created)
	}
	recovered := h.deposit(t, dep.DepositID)
	if recovered.ProviderSessionID == "" {
		t.Fatal("the re-drive must bind the original session")
	}

	// The tag stored at the provider is the one minted under the OLD secret, and
	// the rotated binder still verifies it — so a later metadata-only recovery for
	// this deposit works too.
	stored := h.stripe.sessionMetadata(recovered.ProviderSessionID)
	tag := stored[billing.BindingMetadataKey]
	if tag == "" {
		t.Fatal("the session carries no product binding")
	}
	binder, berr := billing.NewDepositBinder([]string{newSecret, testBindingSecret})
	if berr != nil {
		t.Fatal(berr)
	}
	if !binder.Verify(billing.BindingOf(recovered), tag) {
		t.Error("a mid-rotation binder must verify a tag minted under the old secret")
	}
	// And the tag is the OLD one, not a re-minted one — which is what proves the
	// body was replayed rather than rebuilt.
	oldOnly, oerr := billing.NewDepositBinder([]string{testBindingSecret})
	if oerr != nil {
		t.Fatal(oerr)
	}
	if oldOnly.Sign(billing.BindingOf(recovered)) != tag {
		t.Error("the re-drive re-minted the binding tag instead of replaying the persisted one")
	}
}

// TestAParkedDepositLeavesTheSweepAndPagesOnce pins the park state.
//
// The previous shape refused, logged and left the row in the queue, so every
// sweep re-made the same unsafe decision and re-fired the same page — every
// fifteen minutes, about a condition only a human could change. An alert that
// repeats forever is an alert that gets filtered, which is how the loudest
// failure in the system becomes invisible.
func TestAParkedDepositLeavesTheSweepAndPagesOnce(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBE03)
	depositID := crashedCreate(t, h, subject, "op-park")

	// Past the provider's idempotency retention, so no safe automatic action
	// remains.
	h.advance(48 * time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.Failed != 1 {
		t.Fatalf("the first sweep reported %d failures, want 1", out.Failed)
	}
	parked := h.deposit(t, depositID)
	if !parked.Parked() {
		t.Fatal("a deposit with no safe automatic action must be parked")
	}
	if parked.ParkReason == "" {
		t.Error("a park must record why the machine stopped")
	}
	// Still nonterminal: the provider said nothing, so nothing may claim it did.
	if !parked.Nonterminal() {
		t.Error("parking must not invent a provider verdict")
	}

	// The sweeps do not visit it again — that is what makes the page an event.
	for i := 0; i < 3; i++ {
		h.advance(24 * time.Hour)
		if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
			t.Fatalf("sweep %d still visits a parked deposit (%d)", i, out.Visited)
		}
	}

	// But an OPERATOR can still see it, which is the other half: parking must not
	// mean hiding.
	listed, err := h.store.ListNonterminalDeposits(context.Background(),
		billing.DepositSweepQuery{Limit: 50, OldestFirst: true, IncludeParked: true, Now: h.now})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range listed {
		if d.DepositID == depositID {
			found = true
		}
	}
	if !found {
		t.Fatal("the ops listing must show parked deposits; nothing else ever will")
	}

	// And the operator's request is AUDITED without un-parking: un-parking to
	// attempt a read was the defect. Every automatic park is a session-less
	// deposit, so the read would refuse for the reason it was parked and the
	// un-park would hand the row back to a sweep that re-parks and re-pages it —
	// an operator action whose only effect is another alert.
	if _, err := h.store.RecordOperatorReconcile(context.Background(),
		billing.OperatorReconcileCommand{
			DepositID: depositID, Actor: "oncall@tokamak.test",
			Reason: "checking whether a payment exists", Now: h.now,
		}); err != nil {
		t.Fatalf("operator reconcile: %v", err)
	}
	if !h.deposit(t, depositID).Parked() {
		t.Error("the audited request must not un-park; only verified evidence may")
	}
	// With no candidate session there is nothing to look at, and the refusal says
	// so rather than pretending to have tried.
	if _, err := h.svc.ReconcileNow(context.Background(), depositID, billing.ReconcileCandidate{}); err == nil {
		t.Error("a session-less deposit has nothing to re-read; the operator must be told so")
	}
	if !h.deposit(t, depositID).Parked() {
		t.Error("a failed re-read must leave the deposit parked")
	}
}
