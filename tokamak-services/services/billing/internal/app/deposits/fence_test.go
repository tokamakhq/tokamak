package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The inbox claim is a LEASE, so a worker can lose it while still holding the
// Go value it was handed. Everything that then writes on the strength of that
// value has to be fenced, or a stale worker silently overwrites the state of
// whoever owns the event now — including an operator's replay.

// claimOne claims exactly one event and returns the claim, without processing
// it. It is the state a worker is in for the duration of its work, which is the
// window every test below opens.
func claimOne(t *testing.T, h *harness, owner string, lease time.Duration) billing.PaymentEvent {
	t.Helper()
	events, err := h.store.ClaimInboxEvents(context.Background(), owner, lease, 1, h.now)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("claimed %d events, want 1", len(events))
	}
	return events[0]
}

// TestAStaleWorkerCannotFinishAReclaimedEvent is the core of the fence.
//
// `claimed_by` alone cannot express "I still hold this": it is a worker
// identity, and identities are reused — across a pod restart, and by a single
// replica overlapping itself when a run outlives its lease. The generation is
// what makes the claim a token.
func TestAStaleWorkerCannotFinishAReclaimedEvent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBB01)
	res := h.create(t, subject, "op-fence-finish", "25.00")
	paid := h.stripe.pay(res.SessionID)
	h.ingest(t, checkoutCompletedEvent("evt_fence_finish", paid, false))

	// The doomed worker claims, then stalls.
	stale := claimOne(t, h, "worker-a", time.Second)

	// Its lease expires and the SAME name claims again — the pod-restart shape,
	// where the owner string matches and the acquisition does not.
	h.advance(2 * time.Second)
	current := claimOne(t, h, "worker-a", time.Minute)
	if current.ClaimGeneration <= stale.ClaimGeneration {
		t.Fatalf("the generation did not advance on re-claim: %d -> %d",
			stale.ClaimGeneration, current.ClaimGeneration)
	}

	// The stale worker finally finishes. It must change nothing.
	err := h.store.FinishInboxEvent(context.Background(), stale.Claim(), billing.InboxResult{
		SettlementCommand: billing.DepositCreditCommand(res.DepositID),
		DepositID:         res.DepositID,
		Outcome:           billing.OutcomeCredited,
	}, h.now)
	if err == nil {
		t.Fatal("a stale claim must not be able to mark an event processed")
	}
	if pe := billing.AsProtocolError(err); pe == nil || pe.Code != billingcontract.CodeFencedOut {
		t.Errorf("error = %v, want a fenced_out refusal", err)
	}
	if state := h.inboxState(t, "evt_fence_finish"); state != "processing" {
		t.Errorf("inbox state = %q, want processing: the current holder still owns it", state)
	}

	// The CURRENT holder can finish normally, so the fence has not made the
	// event unfinishable.
	if err := h.store.FinishInboxEvent(context.Background(), current.Claim(), billing.InboxResult{
		SettlementCommand: billing.DepositCreditCommand(res.DepositID),
		DepositID:         res.DepositID,
		Outcome:           billing.OutcomeCredited,
	}, h.now); err != nil {
		t.Fatalf("the current holder must be able to finish: %v", err)
	}
	if state := h.inboxState(t, "evt_fence_finish"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
}

// TestAStaleWorkerCannotOverwriteAnOperatorReplay is the sharpest case.
//
// An operator replays a stuck event. A worker whose lease expired during the
// replay then records its failure, resetting the state to `failed` with a
// backoff — and the replay looks like it did nothing, which is the one thing an
// operator tool must never do.
func TestAStaleWorkerCannotOverwriteAnOperatorReplay(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBB02)
	res := h.create(t, subject, "op-fence-replay", "25.00")
	paid := h.stripe.pay(res.SessionID)
	h.ingest(t, checkoutCompletedEvent("evt_fence_replay", paid, false))

	stale := claimOne(t, h, "worker-a", time.Second)
	h.advance(2 * time.Second)

	replayed, err := h.store.ReplayInboxEvent(context.Background(), "evt_fence_replay",
		"oncall@tokamak.test", "", "customer reports no credit", h.now)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed.ClaimGeneration <= stale.ClaimGeneration {
		t.Fatalf("a replay must advance the fencing token: %d -> %d",
			stale.ClaimGeneration, replayed.ClaimGeneration)
	}

	// The stale worker's failure lands after the replay.
	ferr := h.store.FailInboxEvent(context.Background(), stale.Claim(),
		"whatever the stale worker thought", h.now.Add(time.Hour), "")
	if ferr == nil {
		t.Fatal("a stale claim must not be able to fail an event an operator just re-opened")
	}
	if state := h.inboxState(t, "evt_fence_replay"); state != "received" {
		t.Errorf("inbox state = %q, want received: the replay must survive", state)
	}

	// And the drain then does the work the operator asked for.
	h.drain(t)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestAFencedOutDrainDoesNotRecordAFailure pins the caller's half.
//
// Losing a claim is ORDINARY on a multi-replica deployment — that is what makes
// the lease renewable — so it must not be recorded as a processing failure. A
// drain that logged an error and stamped a backoff every time it lost a race
// would make the normal operation of N replicas look like an incident, and the
// backoff would delay the holder's own retry.
func TestAFencedOutDrainDoesNotRecordAFailure(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBB03)
	res := h.create(t, subject, "op-fence-drain", "25.00")
	sess := h.stripe.session(res.SessionID)
	// An event that will FAIL to process (an unbound intent with no product
	// binding), so the drain reaches its failure path.
	h.ingest(t, unboundIntentSucceededEvent("evt_fence_drain", "pi_fence_001", sess, false,
		subject, res.DepositID, ""))

	stale := claimOne(t, h, "worker-a", time.Second)
	h.advance(2 * time.Second)
	current := claimOne(t, h, "worker-b", time.Minute)

	// The stale worker's failure is fenced out and leaves the row alone.
	if err := h.store.FailInboxEvent(context.Background(), stale.Claim(),
		"stale failure", h.now.Add(time.Hour), ""); err == nil {
		t.Fatal("the stale failure must be refused")
	}
	if state := h.inboxState(t, "evt_fence_drain"); state != "processing" {
		t.Errorf("inbox state = %q, want processing", state)
	}
	// The current holder records the real failure.
	if err := h.store.FailInboxEvent(context.Background(), current.Claim(),
		"the real failure", h.now.Add(time.Hour), ""); err != nil {
		t.Fatalf("the current holder must be able to fail the event: %v", err)
	}
	if state := h.inboxState(t, "evt_fence_drain"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Errorf("credited %s along the way", d.CreditedPrincipal)
	}
}
