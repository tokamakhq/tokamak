package middlewares

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// allow consumes the burst and blocks once drained, then recovers as tokens refill.
func TestRateLimiterAllowConsumesAndBlocks(t *testing.T) {
	rl := newRateLimiter(60) // burst 60, 1 token/sec
	now := time.Now()

	for i := 0; i < 60; i++ {
		if !rl.allow("k", now) {
			t.Fatalf("request %d within burst was blocked", i+1)
		}
	}
	if rl.allow("k", now) {
		t.Fatal("request past the burst should be blocked")
	}
	// ~1 token refills after a second.
	if !rl.allow("k", now.Add(time.Second)) {
		t.Fatal("request after a 1s refill should be allowed")
	}
}

// sweep drops buckets that are idle and fully refilled, keeps recently-used ones.
func TestRateLimiterSweepEvictsIdleFullBuckets(t *testing.T) {
	rl := newRateLimiter(60)
	now := time.Now()

	rl.allow("active", now)                    // touched now
	rl.allow("idle", now.Add(-10*time.Minute)) // touched 10m ago -> fully refilled by now

	if len(rl.buckets) != 2 {
		t.Fatalf("expected 2 buckets before sweep, got %d", len(rl.buckets))
	}

	rl.sweep(now, rateSweepInterval)

	if _, ok := rl.buckets["idle"]; ok {
		t.Error("idle, fully-refilled bucket should have been evicted")
	}
	if _, ok := rl.buckets["active"]; !ok {
		t.Error("recently-used bucket should have been kept")
	}
	if len(rl.buckets) != 1 {
		t.Fatalf("expected 1 bucket after sweep, got %d", len(rl.buckets))
	}
}

// sweep must not evict an idle bucket that is still drained (would reset its debt).
func TestRateLimiterSweepKeepsIdleDrainedBucket(t *testing.T) {
	rl := newRateLimiter(600) // 10 tokens/sec
	base := time.Now()

	// Drain the bucket completely at t=base.
	for i := 0; i < 600; i++ {
		rl.allow("k", base)
	}
	if rl.allow("k", base) {
		t.Fatal("bucket should be drained")
	}

	// 10s later it has only refilled ~100/600 tokens: idle but NOT full.
	rl.sweep(base.Add(10*time.Second), 5*time.Second)
	if _, ok := rl.buckets["k"]; !ok {
		t.Fatal("a drained (not-yet-refilled) bucket must not be evicted")
	}
}

// -race guard: concurrent allow() and sweep() must not race on the shared map.
func TestRateLimiterConcurrentAllowAndSweep(t *testing.T) {
	rl := newRateLimiter(1000)

	stop := make(chan struct{})
	var sweeper sync.WaitGroup
	sweeper.Add(1)
	go func() {
		defer sweeper.Done()
		for {
			select {
			case <-stop:
				return
			default:
				rl.sweep(time.Now(), time.Millisecond)
			}
		}
	}()

	var workers sync.WaitGroup
	for g := 0; g < 8; g++ {
		workers.Add(1)
		go func(id int) {
			defer workers.Done()
			for i := 0; i < 2000; i++ {
				rl.allow(fmt.Sprintf("k%d-%d", id, i%64), time.Now())
			}
		}(g)
	}

	workers.Wait()
	close(stop)
	sweeper.Wait()
}
