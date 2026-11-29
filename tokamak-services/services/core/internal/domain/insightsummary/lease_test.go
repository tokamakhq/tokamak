package insightsummary

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func waitOwnershipSignal(t *testing.T, ctx context.Context, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("ownership synchronization timed out")
	}
}

func manualRenewals(svc *Service) chan time.Time {
	ticks := make(chan time.Time, 1)
	svc.renewTicks = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	return ticks
}

func TestDurableSummaryExpiredWorkerCannotCompleteOrReleaseSuccessor(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, n int) (string, error) {
		if n == 1 {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return ownershipAnswer, nil
	}}
	first, second := ownershipService(store, gen), ownershipService(store, gen)
	manualRenewals(first)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- first.SummarizeSession(ctx, "a") }()
	waitOwnershipSignal(t, ctx, entered)
	old := store.state("a").claim
	store.advance(SessionClaimLease + time.Second)
	if err := second.SummarizeSession(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	fresh := store.state("a")
	if fresh.claim.Fence != old.Fence+1 || fresh.claim.Token != "" {
		t.Fatalf("successor state = %+v", fresh)
	}
	store.lock.Lock()
	store.capturesBy["a"] = []Capture{{ID: 2, OccurredAt: t0.Add(time.Hour), Prompt: "Arrived after the successor completed"}}
	store.lock.Unlock()
	close(resume)
	if err := <-done; !errors.Is(err, ErrClaimLost) {
		t.Fatalf("expired completion = %v", err)
	}
	captures, _ := store.Captures(ctx, "a")
	if len(captures) != 1 || captures[0].ID != 2 || store.state("a").claim.Fence != fresh.claim.Fence {
		t.Fatalf("stale worker changed successor/new arrivals: %+v", captures)
	}
	if changed, err := store.RenewSessionClaim(ctx, old, SessionClaimLease); changed || err != nil {
		t.Fatalf("stale renewal = %v %v", changed, err)
	}
	if changed, err := store.ReleaseSessionClaim(ctx, old, 0); changed || err != nil {
		t.Fatalf("stale release = %v %v", changed, err)
	}
}

func TestDurableSummaryHeartbeatKeepsLiveGenerationExcluded(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	store.renewed = make(chan struct{}, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, _ int) (string, error) {
		close(entered)
		select {
		case <-resume:
			return ownershipAnswer, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	first, second := ownershipService(store, gen), ownershipService(store, gen)
	ticks := manualRenewals(first)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- first.SummarizeSession(ctx, "a") }()
	waitOwnershipSignal(t, ctx, entered)
	oldExpiry := store.state("a").claim.LeaseUntil
	store.advance(40 * time.Second)
	ticks <- store.clock()
	waitOwnershipSignal(t, ctx, store.renewed)
	store.advance(21 * time.Second)
	if !store.clock().After(oldExpiry) || !store.state("a").claim.LeaseUntil.After(store.clock()) {
		t.Fatal("fixture did not cross the original expiry")
	}
	if n, err := second.SummarizePending(ctx); err != nil || n != 0 || gen.count(1) != 1 {
		t.Fatalf("live renewal ignored: %d %v calls=%d", n, err, gen.count(1))
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDurableSummaryRenewalsStopAtAcquisitionDeadline(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	store.renewed = make(chan struct{}, 1)
	entered := make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, _ int) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}}
	svc := ownershipService(store, gen)
	ticks := manualRenewals(svc)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.SummarizeSession(ctx, "a") }()
	waitOwnershipSignal(t, ctx, entered)
	deadline := store.state("a").deadline
	for i := 0; i < 6; i++ {
		store.advance(50 * time.Second)
		ticks <- store.clock()
		waitOwnershipSignal(t, ctx, store.renewed)
		if store.state("a").claim.LeaseUntil.After(deadline) {
			t.Fatal("renewal exceeded the absolute lifetime")
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrClaimLost) {
			t.Fatalf("deadline expiry = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("lost ownership did not cancel generation")
	}
	captures, _ := store.Captures(ctx, "a")
	if len(captures) != 1 {
		t.Fatal("deadline expiry consumed raw prompts")
	}
}

func TestDurableSummaryPersistenceOutageCancelsGenerationAndRetainsPrompts(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	store.renewalErr = errors.New("synthetic persistence unavailable")
	store.renewed = make(chan struct{}, 1)
	entered := make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, _ int) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}}
	svc := ownershipService(store, gen)
	ticks := manualRenewals(svc)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.SummarizeSession(ctx, "a") }()
	waitOwnershipSignal(t, ctx, entered)
	ticks <- store.clock()
	waitOwnershipSignal(t, ctx, store.renewed)
	select {
	case err := <-done:
		if !errors.Is(err, store.renewalErr) {
			t.Fatalf("renewal outage = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("renewal outage did not cancel generation")
	}
	captures, _ := store.Captures(ctx, "a")
	if len(captures) != 1 || store.state("a").claim.Token != "" {
		t.Fatal("outage consumed prompts or stranded its live claim")
	}
	store.claimErr = errors.New("synthetic claim unavailable")
	if _, err := svc.SummarizePending(ctx); !errors.Is(err, store.claimErr) {
		t.Fatalf("claim outage = %v", err)
	}
}

func TestDurableSummaryGenerationBoundIsSharedBySweepsAndDirectCalls(t *testing.T) {
	store := newOwnershipStore()
	for i := 1; i <= 12; i++ {
		store.add(fmt.Sprintf("s%02d", i), uint(i), int64(i))
	}
	var mu sync.Mutex
	active, peak := 0, 0
	entered, resume := make(chan struct{}, 12), make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, _ int) (string, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		defer func() { mu.Lock(); active--; mu.Unlock() }()
		entered <- struct{}{}
		select {
		case <-resume:
			return ownershipAnswer, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	svc := ownershipService(store, gen)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := svc.SummarizePending(ctx); errs <- err }()
	}
	for i := 9; i <= 12; i++ {
		id := fmt.Sprintf("s%02d", i)
		wg.Add(1)
		go func() { defer wg.Done(); errs <- svc.SummarizeSession(ctx, id) }()
	}
	for i := 0; i < SessionGenerationConcurrency; i++ {
		waitOwnershipSignal(t, ctx, entered)
	}
	if len(svc.sessionSlots) != SessionGenerationConcurrency {
		t.Fatal("generation slots are not held across provider work")
	}
	close(resume)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if peak != SessionGenerationConcurrency {
		t.Fatalf("generation peak=%d; want %d", peak, SessionGenerationConcurrency)
	}
}

func TestDurableSummaryMissingModelIsFilteredOrDeferred(t *testing.T) {
	store := newOwnershipStore()
	store.add("a-missing", 1, 1)
	store.add("b-ready", 2, 2)
	store.missingModel = map[uint]bool{1: true}
	gen := &ownershipGen{requireOrgModel: true, complete: func(_ context.Context, org uint, n int) (string, error) {
		if org == 1 && n == 1 {
			return "", ErrNoModel
		}
		return ownershipAnswer, nil
	}}
	svc := ownershipService(store, gen)
	if n, err := svc.SummarizePending(context.Background()); err != nil || n != 1 || gen.count(1) != 0 {
		t.Fatalf("model filter = %d %v calls=%d", n, err, gen.count(1))
	}
	if err := svc.SummarizeSession(context.Background(), "a-missing"); !errors.Is(err, ErrNoModel) {
		t.Fatalf("missing model = %v", err)
	}
	if got := store.state("a-missing").next.Sub(store.clock()); got != NoModelRetry {
		t.Fatalf("missing-model delay = %v", got)
	}
	delete(store.missingModel, 1)
	if n, err := svc.SummarizePending(context.Background()); err != nil || n != 0 {
		t.Fatalf("deferred model retried early: %d %v", n, err)
	}
	store.advance(NoModelRetry)
	if n, err := svc.SummarizePending(context.Background()); err != nil || n != 1 || gen.count(1) != 2 {
		t.Fatalf("configured model did not resume: %d %v", n, err)
	}
}

func TestDurableSummaryFailedWorkIsDelayedBehindUnattemptedWork(t *testing.T) {
	store := newOwnershipStore()
	store.add("a-old-outage", 1, 1)
	gen := &ownershipGen{complete: func(_ context.Context, org uint, _ int) (string, error) {
		if org == 1 {
			return "", errors.New("synthetic outage")
		}
		return ownershipAnswer, nil
	}}
	svc := ownershipService(store, gen)
	svc.pendingBatch = 1
	if _, err := svc.SummarizePending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.SummarizePending(context.Background()); err != nil || n != 0 || gen.count(1) != 1 {
		t.Fatalf("outage hot-looped: %d %v", n, err)
	}
	store.advance(SummaryRetryMin)
	store.add("z-new-healthy", 2, 2)
	if n, err := svc.SummarizePending(context.Background()); err != nil || n != 1 || gen.count(1) != 1 {
		t.Fatalf("retry displaced unattempted work: %d %v", n, err)
	}
	if _, err := svc.SummarizePending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.state("a-old-outage").next.Sub(store.clock()); got != 2*SummaryRetryMin {
		t.Fatalf("second retry delay=%v", got)
	}
	if got := summaryRetry(32, errors.New("outage")); got != SummaryRetryMax {
		t.Fatalf("unbounded retry delay=%v", got)
	}
}
