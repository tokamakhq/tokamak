package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/infrastructure/ledger"
)

// listGateStore is the ledger store with one seam: a hook that runs after the
// auto top-up candidate scan has answered. Every other method is the real
// store's, promoted through the embedding, so the service discovers the same
// optional ports it would in production.
type listGateStore struct {
	*ledger.Store
	afterList func()
}

func (s listGateStore) ListAutoTopupCandidates(ctx context.Context, now time.Time, limit int) ([]billing.AutoTopupCandidate, error) {
	out, err := s.Store.ListAutoTopupCandidates(ctx, now, limit)
	if s.afterList != nil {
		s.afterList()
	}
	return out, err
}

// TestOverlappingAutoTopupPassesChargeAWalletOnce reproduces the shedlock
// overrun.
//
// The job's lease has no renewal. A pass that outlives `atMostFor` (it works its
// candidates serially, one provider round trip each) loses the lease, another
// replica takes it, and the two passes overlap. They sit in DIFFERENT idempotency
// buckets, so the `(subject, client key)` uniqueness that makes a same-bucket race
// a replay does not apply. What stood between them and a second charge was the
// candidate scan's "no auto top-up in flight" conjunct — read with no lock, by
// the old pass, before the new pass's deposit existed.
//
// The interleaving is forced, not hoped for:
//
//  1. the OLD pass scans and is parked right after its scan (wallet selected);
//  2. the NEW pass, one bucket later, scans, claims and reaches the provider,
//     where the fake parks its charge — the deposit is durable and in flight,
//     the balance not yet credited;
//  3. the old pass resumes and works the wallet it selected in (1).
//
// At most one card charge may result.
func TestOverlappingAutoTopupPassesChargeAWalletOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2530)
	h.saveCard(t, subject, "si-overlap", "visa", "4242")
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "10", Amount: "20",
	}); err != nil {
		t.Fatalf("enable: %v", err)
	}

	// Two replicas over the same store and provider. Each has its OWN fixed
	// clock, so the passes land in different 30-second buckets without anyone
	// writing the shared harness clock while a pass is running.
	base := h.now
	oldListed := make(chan struct{})
	oldGo := make(chan struct{})
	oldStore := listGateStore{Store: h.store, afterList: func() {
		close(oldListed)
		<-oldGo
	}}
	oldPass, err := deposits.New(oldStore, h.registry, h.depositConfig(), deposits.NewMetrics(),
		func() time.Time { return base })
	if err != nil {
		t.Fatal(err)
	}
	newPass, err := deposits.New(h.store, h.registry, h.depositConfig(), deposits.NewMetrics(),
		func() time.Time { return base.Add(3 * time.Minute) })
	if err != nil {
		t.Fatal(err)
	}

	intentsBefore, _, _, _, _ := h.stripe.selfServeCounts()

	var oldRes, newRes deposits.AutoTopupResult
	var oldErr, newErr error
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		oldRes, oldErr = oldPass.RunAutoTopup(ctx, 30*time.Second)
	}()
	<-oldListed // (1) the old pass has selected the wallet

	hold := h.stripe.holdNext(&h.stripe.intentHold)
	newDone := make(chan struct{})
	go func() {
		defer close(newDone)
		newRes, newErr = newPass.RunAutoTopup(ctx, 30*time.Second)
	}()
	select { // (2) the new pass's charge is parked at the provider
	case <-hold.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the new pass never reached the provider")
	}

	// (3) the old pass works its stale candidate while the new charge is in
	// flight. It must finish on its own: nothing it needs is held across the
	// parked provider call.
	close(oldGo)
	select {
	case <-oldDone:
	case <-time.After(20 * time.Second):
		close(hold.release)
		t.Fatal("the old pass blocked behind the new pass's in-flight provider call")
	}
	close(hold.release)
	<-newDone

	if oldErr != nil || newErr != nil {
		t.Fatalf("passes: old err=%v new err=%v", oldErr, newErr)
	}
	intentsAfter, _, _, _, _ := h.stripe.selfServeCounts()
	deps, err := h.store.ListDepositsBySubject(ctx, billing.DepositHistoryQuery{SubjectID: subject})
	if err != nil {
		t.Fatalf("list deposits: %v", err)
	}
	t.Logf("old pass %+v; new pass %+v; provider intent creates %d; deposits %d",
		oldRes, newRes, intentsAfter-intentsBefore, len(deps))
	if got := intentsAfter - intentsBefore; got != 1 {
		t.Fatalf("overlapping passes asked the provider to charge the card %d times; want exactly 1", got)
	}
	if len(deps) != 1 || deps[0].Kind != billing.DepositKindAutoTopup {
		t.Fatalf("deposits = %+v; want exactly one auto top-up", deps)
	}
	if oldRes.Charged+newRes.Charged != 1 {
		t.Fatalf("charged old=%d new=%d; want exactly one", oldRes.Charged, newRes.Charged)
	}
	h.assertCreditedOnce(t, subject, deps[0].DepositID, "20")
	h.assertInvariants(t)
}
