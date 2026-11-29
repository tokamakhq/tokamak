package modelrouter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/inferencemetrics"
)

// classifierBudgetGrace is how far past the policy's ClassifierTimeout the
// router itself stops waiting. The classifier enforces the timeout on its
// upstream call; this is the backstop for everything around that call (the
// classifier's own provider lookup, a classifier that ignores its deadline),
// so no auto-routed request waits longer than ClassifierTimeout plus this
// before it takes the fallback tier.
const classifierBudgetGrace = 100 * time.Millisecond

// ErrClassifierTimeout is matched (errors.Is) by every "no answer within the
// budget" failure, whichever side noticed it first.
var ErrClassifierTimeout = errors.New("classifier timed out")

// ClassifierTimeoutError is a classifier that gave no answer within Timeout.
type ClassifierTimeoutError struct {
	Timeout time.Duration
}

func (e *ClassifierTimeoutError) Error() string {
	return fmt.Sprintf("classifier gave no answer within %s", e.Timeout)
}

// Is makes errors.Is(err, ErrClassifierTimeout) hold.
func (e *ClassifierTimeoutError) Is(target error) bool { return target == ErrClassifierTimeout }

// classifySource is where a request's classification came from.
type classifySource uint8

const (
	// sourceCalled: this request's own classifier call, or the shared call
	// whose usage it claimed (classifyFlight.usageClaimed).
	sourceCalled classifySource = iota
	// sourceCache: an earlier request's call, from the cache.
	sourceCache
	// sourceCoalesced: an identical concurrent request's call, waited for.
	sourceCoalesced
)

// cachedClassification is a cached answer and the claim on its call's usage,
// shared with the flight that made it. A call whose every waiter went away
// before it answered has no decision to carry its tokens and latency; the
// first request that then reuses the answer claims them instead, so a
// completed call is counted exactly once either way.
type cachedClassification struct {
	cls   Classification
	usage *atomic.Bool
}

// source is sourceCalled for the hit that claims the call's still-unclaimed
// usage, and sourceCache for every other.
func (c cachedClassification) source() classifySource {
	if c.usage != nil && c.usage.CompareAndSwap(false, true) {
		return sourceCalled
	}
	return sourceCache
}

// classifyFlight is one classifier call that identical concurrent cache
// misses share. done is closed once cls/err are set. usageClaimed hands the
// call's tokens and latency to exactly one waiter: the first to receive the
// answer, whether or not it started the call, so the call is still counted
// once when the request that started it has gone away.
type classifyFlight struct {
	done         chan struct{}
	cls          Classification
	err          error
	usageClaimed atomic.Bool
}

// classify answers the tier question, from the cache when the same human
// turns of the same caller scope were classified under the same policy
// revision. A live miss joins an identical call already in progress rather
// than making its own (classifyShared); a preview always makes its own call
// and touches neither the cache nor the backoff.
func (r *Router) classify(ctx context.Context, policy *Policy, subject Subject, state State, live, cacheOnly bool) (Classification, classifySource, error) {
	if !live {
		cls, err := r.callClassifier(ctx, policy, state)
		return cls, sourceCalled, err
	}
	key := cacheKey(policy, subject, state)
	if hit, ok := r.cache.get(key); ok {
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationCacheHit)
		// A cache-only request (count_tokens) records no usage, so it reuses
		// the answer without claiming a call's pending usage; the next
		// generation does.
		if cacheOnly {
			return hit.cls, sourceCache, nil
		}
		return hit.cls, hit.source(), nil
	}
	if cacheOnly {
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationSkipped)
		return Classification{}, sourceCalled, errClassifierSkipped
	}
	if r.classifier == nil {
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationFailed)
		return Classification{}, sourceCalled, errors.New("no classifier is configured")
	}
	// Live traffic honours the backoff; a preview always asks, because it is
	// how an operator checks whether the classifier is back.
	if until, backingOff := r.backingOff(backoffKey(policy)); backingOff {
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationBackoff)
		return Classification{}, sourceCalled, fmt.Errorf("classifier skipped after a recent failure (retry after %s)", until.UTC().Format(time.RFC3339))
	}
	return r.classifyShared(ctx, policy, state, key)
}

// classifyShared makes the classifier call for key, or joins the one already
// in flight for it. The key is the full classification cache key, so only
// requests that would have reused each other's cached answer anyway — same
// caller scope, policy revision, classifier and extracted state — ever share
// a call.
//
// The call runs detached from every caller's cancellation: a caller that goes
// away stops waiting (its own context) but never cancels the answer the
// others are waiting for. It is bounded by the policy's classifier budget
// instead, and on its end the answer is cached (a valid tier) or the failure
// starts the backoff, exactly once whatever the number of waiters. A failure
// is handed only to the requests waiting at that moment; it is never cached,
// so the next request after the flight asks again (or meets the backoff).
func (r *Router) classifyShared(ctx context.Context, policy *Policy, state State, key string) (Classification, classifySource, error) {
	// A caller already gone neither waits nor starts a call on its behalf.
	if err := ctx.Err(); err != nil {
		return Classification{}, sourceCalled, err
	}
	r.flightMu.Lock()
	if f, ok := r.flights[key]; ok {
		r.flightMu.Unlock()
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationCoalesced)
		return waitFlight(ctx, f)
	}
	// A flight finishing between the cache read above and this lock has
	// already cached its answer (it caches before it leaves r.flights).
	if hit, ok := r.cache.get(key); ok {
		r.flightMu.Unlock()
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationCacheHit)
		return hit.cls, hit.source(), nil
	}
	f := &classifyFlight{done: make(chan struct{})}
	r.flights[key] = f
	r.flightMu.Unlock()

	go r.runFlight(context.WithoutCancel(ctx), policy, state, key, f)
	return waitFlight(ctx, f)
}

// waitFlight waits for a flight's answer or for the caller to go away. The
// first waiter to receive an answer reports it as its own call (sourceCalled,
// carrying the tokens and latency); every other waiter reports it shared.
func waitFlight(ctx context.Context, f *classifyFlight) (Classification, classifySource, error) {
	select {
	case <-f.done:
		if f.err == nil && f.usageClaimed.CompareAndSwap(false, true) {
			return f.cls, sourceCalled, nil
		}
		return f.cls, sourceCoalesced, f.err
	case <-ctx.Done():
		return Classification{}, sourceCoalesced, ctx.Err()
	}
}

// runFlight makes the shared call and publishes its result.
func (r *Router) runFlight(ctx context.Context, policy *Policy, state State, key string, f *classifyFlight) {
	defer func() {
		if p := recover(); p != nil {
			f.cls, f.err = Classification{}, fmt.Errorf("classifier panicked: %v", p)
			r.finishFlight(policy, key, f)
		}
	}()
	f.cls, f.err = r.callClassifierWithin(ctx, policy, state)
	r.finishFlight(policy, key, f)
}

// finishFlight records a flight's outcome once — the cache on a valid answer,
// the backoff on a failure — and then releases its waiters.
func (r *Router) finishFlight(policy *Policy, key string, f *classifyFlight) {
	switch {
	case f.err != nil && errors.Is(f.err, context.Canceled):
		// Nothing cancels the detached call; a classifier reporting a
		// cancellation is not evidence that it is down.
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationFailed)
	case f.err != nil:
		result := inferencemetrics.ClassificationFailed
		if errors.Is(f.err, ErrClassifierTimeout) {
			result = inferencemetrics.ClassificationTimeout
		}
		inferencemetrics.ObserveModelRouterClassification(result)
		// The call is detached from the callers, so its failure is the
		// classifier's, never a caller that went away.
		r.startBackoff(backoffKey(policy), policy.ClassifierModel, f.err)
	case policy.TierIndex(strings.ToLower(strings.TrimSpace(f.cls.Choice))) >= 0:
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationCalled)
		r.cache.put(key, cachedClassification{cls: f.cls, usage: &f.usageClaimed})
	default:
		// An answer that is no tier routes to the fallback and is not kept.
		inferencemetrics.ObserveModelRouterClassification(inferencemetrics.ClassificationFailed)
	}
	r.flightMu.Lock()
	delete(r.flights, key)
	r.flightMu.Unlock()
	close(f.done)
}

// classifierBudget is the longest the router waits for one classification.
func classifierBudget(policy *Policy) time.Duration {
	timeout := policy.ClassifierTimeout
	if timeout <= 0 {
		timeout = DefaultClassifierTimeout
	}
	return timeout + classifierBudgetGrace
}

// callClassifierWithin is callClassifier bounded by the classifier budget,
// even for a classifier that does not honour its context: past the budget the
// call is abandoned (its late answer discarded) and a ClassifierTimeoutError
// returned.
func (r *Router) callClassifierWithin(ctx context.Context, policy *Policy, state State) (Classification, error) {
	budget := classifierBudget(policy)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type result struct {
		cls Classification
		err error
	}
	out := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				out <- result{err: fmt.Errorf("classifier panicked: %v", p)}
			}
		}()
		cls, err := r.callClassifier(ctx, policy, state)
		out <- result{cls: cls, err: err}
	}()
	select {
	case res := <-out:
		if res.err != nil && errors.Is(res.err, context.DeadlineExceeded) {
			return Classification{}, &ClassifierTimeoutError{Timeout: budget}
		}
		return res.cls, res.err
	case <-ctx.Done():
		return Classification{}, &ClassifierTimeoutError{Timeout: budget}
	}
}

// callClassifier makes one classifier call.
func (r *Router) callClassifier(ctx context.Context, policy *Policy, state State) (Classification, error) {
	if r.classifier == nil {
		return Classification{}, errors.New("no classifier is configured")
	}
	started := r.now()
	cls, err := r.classifier.Classify(ctx, ClassifyRequest{
		Model:    policy.ClassifierModel,
		State:    state,
		Question: TierQuestion(policy.Tiers),
		Extra:    extraQuestions(policy, state),
		Timeout:  policy.ClassifierTimeout,
	})
	if err != nil {
		return Classification{}, err
	}
	if cls == nil {
		return Classification{}, errors.New("classifier returned no answer")
	}
	if cls.Latency == 0 {
		cls.Latency = r.now().Sub(started)
	}
	return *cls, nil
}

// extraQuestions are the questions asked beside the tier, in the same call:
// the kind of work when the policy names kinds, and on a follow-up whether it
// corrects an earlier answer when the policy acts on corrections
// (Policy.AsksCorrection). The correction question costs ~90 input tokens and,
// on the evaluation (eval5), changed no kind-of-work
// answer and 2 of 46 tier answers, both to the labelled tier — small, but not
// nothing, so a policy that uses neither follow-up setting is not asked it
// and routes exactly as it did.
func extraQuestions(policy *Policy, state State) map[string]ChoiceQuestion {
	var extra map[string]ChoiceQuestion
	add := func(id string, q ChoiceQuestion) {
		if extra == nil {
			extra = map[string]ChoiceQuestion{}
		}
		extra[id] = q
	}
	if len(policy.Tasks) > 0 {
		add(TaskQuestionID, TaskQuestion(policy.Tasks))
	}
	if policy.AsksCorrection() && len(state.EarlierRequests) > 0 {
		add(CorrectionQuestionID, CorrectionQuestion())
	}
	return extra
}

func (r *Router) backingOff(classifier string) (time.Time, bool) {
	r.backoffMu.Lock()
	defer r.backoffMu.Unlock()
	until, ok := r.backoff[classifier]
	if !ok {
		return time.Time{}, false
	}
	if !r.now().Before(until) {
		delete(r.backoff, classifier)
		return time.Time{}, false
	}
	return until, true
}

// backoffKey scopes a backoff to one policy's use of its classifier, so an
// organization whose own timeout is too short for the classifier backs off
// alone instead of sending every organization to its fallback tier.
func backoffKey(policy *Policy) string {
	org := uint(0)
	if policy.OrganizationID != nil {
		org = *policy.OrganizationID
	}
	return fmt.Sprintf("%s|%d|%s", policy.Scope(), org, policy.ClassifierModel)
}

// startBackoff records a failure. It is logged once per backoff window, not
// per request, so an outage reads as a handful of warnings.
func (r *Router) startBackoff(key, classifier string, err error) {
	r.backoffMu.Lock()
	r.backoff[key] = r.now().Add(classifierBackoff)
	r.backoffMu.Unlock()
	log.Warn().Err(err).Str("classifier", classifier).Str("policy", key).Dur("backoff", classifierBackoff).
		Msg("[model-router] classifier failed; routing to the fallback tier until it is retried")
}

// cacheKey is the classification cache key, and the key identical concurrent
// misses share one classifier call under. It hashes, and only these decide
// the answer or who may reuse it:
//
//   - the caller scope: the requester's organization, or for a principal with
//     no organization its user and API key. A platform-default policy governs
//     many organizations; without this an organization would reuse — and,
//     through `cached` and the latency it skipped, observe — another
//     organization's classification of the same text.
//   - the policy: scope, owning organization, revision (any edit of tiers,
//     tasks, follow-up settings or timeout advances it) and classifier model.
//     The classifier's answering version (jev-1.13.0 behind jev-latest) is
//     known only after the call; an alias moving is bounded by
//     classificationCacheMaxAge.
//   - the extracted state: the latest human turn and the two before it, as the
//     classifier sees them. Tool results, assistant turns, system prompts and
//     the wrappers coding agents inject are not in it, so every tool-loop
//     request of one human turn has the same key; which questions are asked
//     (extraQuestions) follows from the policy and the state.
//
// The user, team, API key (within an organization), session and the request
// body beyond the state are deliberately absent: none changes the answer, and
// what does differ per subject — access policies, the context window — is
// applied after classification, per request.
func cacheKey(policy *Policy, subject Subject, state State) string {
	h := sha256.New()
	policyOrg := uint(0)
	if policy.OrganizationID != nil {
		policyOrg = *policy.OrganizationID
	}
	if subject.OrganizationID != 0 {
		fmt.Fprintf(h, "org:%d|", subject.OrganizationID)
	} else {
		fmt.Fprintf(h, "caller:%d:%s|", subject.UserID, subject.APIKeyID)
	}
	fmt.Fprintf(h, "%s|%d|%d|%s|", policy.Scope(), policyOrg, policy.Version, policy.ClassifierModel)
	raw, _ := json.Marshal(state)
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// observeDecision counts one live routing outcome by reason; a request no
// candidate could serve is "unroutable".
func observeDecision(d *Decision, err error) {
	switch {
	case err != nil:
		inferencemetrics.ObserveModelRouterDecision(inferencemetrics.RouterDecisionUnroutable)
	case d != nil:
		inferencemetrics.ObserveModelRouterDecision(string(d.Reason))
	}
}
