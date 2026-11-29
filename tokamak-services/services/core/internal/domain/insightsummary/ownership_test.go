package insightsummary

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDurableSummaryTwoWorkersDoNotGenerateTheSameCaptures(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	gen := &ownershipGen{complete: func(ctx context.Context, _ uint, n int) (string, error) {
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return ownershipAnswer, nil
	}}
	first, second := ownershipService(store, gen), ownershipService(store, gen)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := first.SummarizePending(ctx); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first worker did not reach generation")
	}
	n, err := second.SummarizePending(ctx)
	close(release)
	if firstErr := <-done; firstErr != nil || err != nil {
		t.Fatalf("workers failed: %v %v", firstErr, err)
	}
	if gen.count(1) != 1 || n != 0 {
		t.Fatalf("duplicate generation across workers: calls=%d second_completed=%d; want 1 and 0", gen.count(1), n)
	}
}

func TestDurableSummaryPoisonWorkDoesNotStarveTheNextSession(t *testing.T) {
	store := newOwnershipStore()
	store.add("a-poison", 1, 1)
	store.add("b-healthy", 2, 2)
	gen := &ownershipGen{complete: func(_ context.Context, org uint, _ int) (string, error) {
		if org == 1 {
			return "not JSON", nil
		}
		return ownershipAnswer, nil
	}}
	svc := ownershipService(store, gen)
	svc.pendingBatch = 1
	for i := 0; i < 2; i++ {
		if _, err := svc.SummarizePending(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gen.count(2) != 1 {
		t.Fatalf("poison work monopolized the batch: poison_calls=%d healthy_calls=%d", gen.count(1), gen.count(2))
	}
}

func TestDurableSummaryCapturesArrivingDuringGenerationSurvive(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	gen := &ownershipGen{complete: func(_ context.Context, _ uint, n int) (string, error) {
		if n == 1 {
			store.lock.Lock()
			store.capturesBy["a"] = append(store.capturesBy["a"], Capture{ID: 2, OccurredAt: t0.Add(time.Minute), Prompt: "A newly arriving synthetic prompt"})
			store.lock.Unlock()
		}
		return ownershipAnswer, nil
	}}
	if err := ownershipService(store, gen).SummarizeSession(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	captures, _ := store.Captures(context.Background(), "a")
	if len(captures) != 1 || captures[0].ID != 2 {
		t.Fatalf("new arrival deleted: %+v", captures)
	}
	if err := ownershipService(store, gen).SummarizeSession(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	summary, _ := store.GetSessionSummary(context.Background(), 1, "a")
	if len(summary.Requests) != 2 || summary.PromptsCovered != 2 || summary.PromptsPending != 0 {
		t.Fatalf("later captures did not fold previous history: %+v", summary)
	}
}

func TestDurableSummaryProviderOutageKeepsPrompts(t *testing.T) {
	store := newOwnershipStore()
	store.add("a", 1, 1)
	gen := &ownershipGen{complete: func(context.Context, uint, int) (string, error) {
		return "", errors.New("synthetic provider unavailable")
	}}
	if err := ownershipService(store, gen).SummarizeSession(context.Background(), "a"); err == nil {
		t.Fatal("provider outage accepted as a summary")
	}
	captures, _ := store.Captures(context.Background(), "a")
	if len(captures) != 1 {
		t.Fatal("provider outage consumed prompts")
	}
}
