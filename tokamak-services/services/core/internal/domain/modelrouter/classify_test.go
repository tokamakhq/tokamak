package modelrouter

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
)

func slowRouter(cls *slowClassifier, p *Policy) (*Router, *memRepo) {
	r, repo := newTestRouter(p, nil, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	r.classifier = cls
	return r, repo
}

// N identical concurrent misses make one classifier call. Exactly one decision
// carries the call's cost; the rest are marked cached (and coalesced when they
// waited on the call), so summing classifier tokens still counts it once and
// the routing report does not count the shared turn N times.
func TestClassify_ConcurrentIdenticalMissesShareOneCall(t *testing.T) {
	cls := &slowClassifier{latency: 80 * time.Millisecond,
		answer: &Classification{Choice: "balanced", Confidence: 0.8, InputTokens: 600, Latency: 80 * time.Millisecond}}
	r, _ := slowRouter(cls, validPolicy())
	coalesced := inferencemetrics.ModelRouterClassifications(inferencemetrics.ClassificationCoalesced)

	_, decisions := burst(r, 24, 7, "refactor the billing module")

	require.EqualValues(t, 1, cls.calls.Load())
	paid, shared := 0, 0
	for _, d := range decisions {
		require.NotNil(t, d)
		require.Equal(t, "mock/medium", d.Model)
		require.Equal(t, ReasonClassified, d.Reason)
		if d.Cached {
			require.Zero(t, d.ClassifierInputTokens)
			require.Zero(t, d.ClassifierLatencyMS)
			if d.Coalesced {
				shared++
			}
			continue
		}
		paid++
		require.False(t, d.Coalesced)
		require.Equal(t, 600, d.ClassifierInputTokens)
	}
	require.Equal(t, 1, paid)
	require.Positive(t, shared)
	require.InDelta(t, float64(shared), inferencemetrics.ModelRouterClassifications(inferencemetrics.ClassificationCoalesced)-coalesced, 0)

	// The shared answer was cached: the next request of the turn calls nothing.
	_, decisions = burst(r, 1, 7, "refactor the billing module")
	require.True(t, decisions[0].Cached)
	require.False(t, decisions[0].Coalesced)
	require.EqualValues(t, 1, cls.calls.Load())
}

// The same text from two organizations under the one platform-default policy
// is two classifications: no call is shared and no answer is reused across
// organizations, concurrently or later.
func TestClassify_NeverSharedAcrossOrganizations(t *testing.T) {
	cls := &slowClassifier{latency: 50 * time.Millisecond, answer: classified("fast", 0.9)}
	r, _ := slowRouter(cls, validPolicy())

	var wg sync.WaitGroup
	for _, org := range []uint{7, 8} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, decisions := burst(r, 4, org, "hello there, summarise this file")
			for _, d := range decisions {
				assert.Equal(t, "mock/small", d.Model) // not require: off the test goroutine
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 2, cls.calls.Load(), "one call per organization")

	_, decisions := burst(r, 1, 9, "hello there, summarise this file")
	require.False(t, decisions[0].Cached, "a third organization does not reuse either answer")
	require.EqualValues(t, 3, cls.calls.Load())

	// A principal with no organization is scoped to itself, not to org 0.
	k1 := cacheKey(validPolicy(), Subject{UserID: 1, APIKeyID: "a"}, State{Request: "x"})
	k2 := cacheKey(validPolicy(), Subject{UserID: 2, APIKeyID: "b"}, State{Request: "x"})
	require.NotEqual(t, k1, k2)
	// Within an organization the user, team and key do not change the answer.
	team := uint(3)
	require.Equal(t,
		cacheKey(validPolicy(), Subject{OrganizationID: 7, UserID: 1, APIKeyID: "a"}, State{Request: "x"}),
		cacheKey(validPolicy(), Subject{OrganizationID: 7, UserID: 2, TeamID: &team, APIKeyID: "b"}, State{Request: "x"}))
}

// A caller that goes away stops waiting, but the call the others share runs
// to its end: they get the answer, it is cached, and no backoff starts.
func TestClassify_CancelledCallerDoesNotCancelTheSharedCall(t *testing.T) {
	cls := &slowClassifier{latency: 120 * time.Millisecond, answer: classified("frontier", 0.9)}
	r, _ := slowRouter(cls, validPolicy())
	body := chatBody("design the migration plan")

	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan *Decision, 1)
	go func() {
		d, _ := r.Route(leaderCtx, Request{Subject: Subject{OrganizationID: 7, UserID: 1}, Dialect: DialectChat, Body: body})
		leaderDone <- d
	}()
	require.Eventually(t, func() bool { return cls.calls.Load() == 1 }, time.Second, time.Millisecond)

	followerDone := make(chan *Decision, 1)
	go func() {
		d, _ := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 2}, Dialect: DialectChat, Body: body})
		followerDone <- d
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	leader := <-leaderDone
	require.Equal(t, ReasonClassifierFailed, leader.Reason, "the caller that left takes the fallback")
	require.Contains(t, leader.ClassifierError, context.Canceled.Error())

	follower := <-followerDone
	require.Equal(t, ReasonClassified, follower.Reason)
	require.Equal(t, "mock/large", follower.Model)
	// The request that started the call is gone, so the waiter that received
	// the answer carries the call's usage: the call is still counted once.
	require.False(t, follower.Cached)
	require.False(t, follower.Coalesced)
	require.Equal(t, 480, follower.ClassifierInputTokens)
	require.Positive(t, follower.ClassifierLatencyMS)
	require.Zero(t, cls.cancelled.Load(), "the shared call was not cancelled")
	_, backingOff := r.backingOff(backoffKey(validPolicy()))
	require.False(t, backingOff)

	// ...and its answer was cached for the rest of the turn.
	d, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 3}, Dialect: DialectChat, Body: body})
	require.NoError(t, err)
	require.True(t, d.Cached)
	require.EqualValues(t, 1, cls.calls.Load())
}

// A call whose only waiter went away still answers and is cached; with no
// decision to carry its usage, the first request that reuses the answer does,
// and later hits are ordinary cache hits. The call is counted once.
func TestClassify_AbandonedCallUsageIsClaimedByTheNextHit(t *testing.T) {
	cls := &slowClassifier{latency: 60 * time.Millisecond, answer: classified("frontier", 0.9)}
	r, _ := slowRouter(cls, validPolicy())
	body := chatBody("design the migration plan")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *Decision, 1)
	go func() {
		d, _ := r.Route(ctx, Request{Subject: Subject{OrganizationID: 7, UserID: 1}, Dialect: DialectChat, Body: body})
		done <- d
	}()
	require.Eventually(t, func() bool { return cls.calls.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	require.Equal(t, ReasonClassifierFailed, (<-done).Reason)
	require.Eventually(t, func() bool {
		r.flightMu.Lock()
		defer r.flightMu.Unlock()
		return len(r.flights) == 0
	}, time.Second, time.Millisecond, "the abandoned call still runs to its end")

	// A cache-only request (count_tokens, which records no usage) reuses the
	// answer but leaves the usage for the next generation.
	peek, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 2}, Dialect: DialectChat, Body: body, CacheOnly: true})
	require.NoError(t, err)
	require.True(t, peek.Cached)
	require.Zero(t, peek.ClassifierInputTokens)

	claimed, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 2}, Dialect: DialectChat, Body: body})
	require.NoError(t, err)
	require.False(t, claimed.Cached)
	require.Equal(t, 480, claimed.ClassifierInputTokens)

	hit, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 3}, Dialect: DialectChat, Body: body})
	require.NoError(t, err)
	require.True(t, hit.Cached)
	require.Zero(t, hit.ClassifierInputTokens)
	require.EqualValues(t, 1, cls.calls.Load())
}

// A failed shared call is handed to the requests waiting on it, starts the
// backoff once, and is not cached: once the backoff ends the same turn asks
// again.
func TestClassify_ErrorsAreSharedButNotCached(t *testing.T) {
	cls := &slowClassifier{latency: 40 * time.Millisecond, err: errors.New("upstream 502")}
	r, _ := slowRouter(cls, validPolicy())
	now := time.Unix(1_790_000_000, 0)
	var mu sync.Mutex
	r.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	fallbacks := inferencemetrics.ModelRouterDecisions(inferencemetrics.RouterDecisionClassifierFailed)

	_, decisions := burst(r, 6, 7, "explain this stack trace")
	require.EqualValues(t, 1, cls.calls.Load())
	for _, d := range decisions {
		require.Equal(t, ReasonClassifierFailed, d.Reason)
		require.Equal(t, "mock/large", d.Model)
	}
	require.InDelta(t, 6, inferencemetrics.ModelRouterDecisions(inferencemetrics.RouterDecisionClassifierFailed)-fallbacks, 0)

	// Backing off: no call.
	_, decisions = burst(r, 1, 7, "explain this stack trace")
	require.Contains(t, decisions[0].ClassifierError, "skipped after a recent failure")
	require.EqualValues(t, 1, cls.calls.Load())

	mu.Lock()
	now = now.Add(classifierBackoff)
	mu.Unlock()
	cls.err, cls.answer = nil, classified("fast", 0.9)
	_, decisions = burst(r, 1, 7, "explain this stack trace")
	require.Equal(t, ReasonClassified, decisions[0].Reason, "the failure was not cached")
	require.False(t, decisions[0].Cached)
	require.EqualValues(t, 2, cls.calls.Load())
}

// A classifier that never answers costs at most the policy timeout plus the
// router's grace before the fallback tier, even when it ignores its context;
// the timeout is counted and starts the backoff.
func TestClassify_SlowClassifierIsBoundedByTheBudget(t *testing.T) {
	cls := &slowClassifier{latency: 2 * time.Second, ignoreCtx: true, answer: classified("fast", 0.9)}
	p := validPolicy()
	p.ClassifierTimeout = MinClassifierTimeout
	r, _ := slowRouter(cls, p)
	timeouts := inferencemetrics.ModelRouterClassifications(inferencemetrics.ClassificationTimeout)

	lat, decisions := burst(r, 3, 7, "port the parser to rust")
	for i, d := range decisions {
		require.Equal(t, ReasonClassifierFailed, d.Reason)
		require.Equal(t, "mock/large", d.Model, "the fallback tier")
		require.Contains(t, d.ClassifierError, "classifier gave no answer within")
		require.Less(t, lat[i], MinClassifierTimeout+classifierBudgetGrace+150*time.Millisecond)
	}
	require.EqualValues(t, 1, cls.calls.Load())
	require.InDelta(t, 1, inferencemetrics.ModelRouterClassifications(inferencemetrics.ClassificationTimeout)-timeouts, 0)
	_, backingOff := r.backingOff(backoffKey(p))
	require.True(t, backingOff)
}

func TestClassifierTimeoutErrorMatches(t *testing.T) {
	err := error(&ClassifierTimeoutError{Timeout: 1500 * time.Millisecond})
	require.ErrorIs(t, err, ErrClassifierTimeout)
	require.Equal(t, "classifier gave no answer within 1.5s", err.Error())
	require.NotErrorIs(t, errors.New("other"), ErrClassifierTimeout)
}

// The classification cache slides: each reuse keeps a long agent turn's
// answer alive for another TTL, up to the max age.
func TestSlidingCacheExtendsOnUseUpToMaxAge(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	c := newSlidingTTLCache[string, int](4, 15*time.Minute, time.Hour, func() time.Time { return now })
	c.put("k", 1)
	for range 5 { // reused every 14 minutes: 70 minutes in all
		now = now.Add(14 * time.Minute)
		if now.Sub(time.Unix(1_790_000_000, 0)) >= time.Hour {
			_, ok := c.get("k")
			require.False(t, ok, "never past the max age")
			return
		}
		_, ok := c.get("k")
		require.True(t, ok)
	}
	t.Fatal("unreachable")
}

func TestSlidingCacheIdleEntryExpires(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	c := newSlidingTTLCache[string, int](4, 15*time.Minute, time.Hour, func() time.Time { return now })
	c.put("k", 1)
	now = now.Add(15 * time.Minute)
	_, ok := c.get("k")
	require.False(t, ok)

	// A plain ttlCache does not slide.
	plain := newTTLCache[string, int](4, 15*time.Minute, func() time.Time { return now })
	plain.put("k", 1)
	now = now.Add(10 * time.Minute)
	_, ok = plain.get("k")
	require.True(t, ok)
	now = now.Add(6 * time.Minute)
	_, ok = plain.get("k")
	require.False(t, ok)
}

// Every Reason is on the decision counter's allow-list, so no live reason is
// filed as "other".
func TestEveryReasonHasADecisionSeries(t *testing.T) {
	for _, reason := range []Reason{ReasonClassified, ReasonLowConfidence, ReasonClassifierFailed, ReasonNoRequestText,
		ReasonClassifierSkipped, ReasonContinuation, ReasonCorrectionEscalated} {
		before := inferencemetrics.ModelRouterDecisions(string(reason))
		observeDecision(&Decision{Reason: reason}, nil)
		require.InDelta(t, 1, inferencemetrics.ModelRouterDecisions(string(reason))-before, 0, reason)
	}
	before := inferencemetrics.ModelRouterDecisions(inferencemetrics.RouterDecisionUnroutable)
	observeDecision(nil, &NoCandidateError{})
	require.InDelta(t, 1, inferencemetrics.ModelRouterDecisions(inferencemetrics.RouterDecisionUnroutable)-before, 0)
}
