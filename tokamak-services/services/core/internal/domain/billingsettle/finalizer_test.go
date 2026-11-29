package billingsettle

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingroute"
)

// ── Evidence fakes ──────────────────────────────────────────────────────────

// stubEvidence is a ProviderEvidence whose three answers are the three cases
// AT-26 distinguishes: not queryable, queryable-and-found, queryable-and-absent.
type stubEvidence struct {
	queryable bool
	found     bool
	obs       Observed
	err       error

	calls int
}

func (s *stubEvidence) Lookup(context.Context, string, string) (Observed, bool, bool, error) {
	s.calls++
	return s.obs, s.queryable, s.found, s.err
}

func testFinalizer(st *memStores, providers *memProviders, ev ProviderEvidence, clock Clock) *Finalizer {
	return NewFinalizer(testSettler(st), memAttempts{s: st}, providers, ev, clock,
		FinalizerConfig{Batch: 10, Lease: time.Minute, OwnerID: "finalizer-test"}, zerolog.Nop())
}

// annotatedChild attaches a provider child carrying the usage the provider
// reported. It is the fallback evidence AT-26 permits: the record was committed
// before the outbound call and annotated afterwards.
func annotatedChild(p *memProviders, a *billingattempt.Attempt, provider, rated string, requestID *string) {
	amount := decimal.RequireFromString(rated)
	prompt, completion := 80, 40
	child := &billingattempt.ProviderAttempt{
		ExecutionID:       a.ExecutionID,
		ProviderKey:       provider,
		ProviderRequestID: requestID,
		PricingVersion:    "pv1",
		RatedActualKnown:  true,
		RatedActual:       &amount,
		Billable:          true,
		PromptTokens:      &prompt,
		CompletionTokens:  &completion,
		StartedAt:         testNow,
	}
	if _, err := p.AppendProvider(context.Background(), child); err != nil {
		panic(err)
	}
}

// TestTheFinalizerAndALiveHandlerCannotBothSettle is AT-23/AT-24 and the single
// most important property of the fence.
//
// The finalizer claims a strictly higher token; the handler still holds the one it
// read at admission. Exactly one of them commits, the loser writes NOTHING, and the
// winner's envelope is the only one — so billing is told once.
func TestTheFinalizerAndALiveHandlerCannotBothSettle(t *testing.T) {
	t.Run("the finalizer wins the race", func(t *testing.T) {
		s := newStores()
		providers := newProviders()
		a := abandon(s, billableAttempt(s, "2.000000000000"))
		annotatedChild(providers, a, "openai", "1.000000000000", nil)
		// The handler's own copy of the row, read before the finalizer touched it.
		handlerCopy := *a

		fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
		out, err := fin.Sweep(context.Background())
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if out.Settled != 1 {
			t.Fatalf("the finalizer settled %d attempts, want 1 (result %+v)", out.Settled, out)
		}

		// The handler now finishes and tries to settle under its stale token.
		_, err = testSettler(s).Settle(context.Background(), SettleRequest{
			Attempt:         &handlerCopy,
			Outcome:         OutcomeProviderSuccess,
			Observed:        observedCost("1.900000000000"),
			ServingProvider: "openai",
			Now:             testNow,
		})
		if err != nil && !errors.Is(err, ErrFencedOut) {
			t.Fatalf("the handler must either lose the fence or find the stored resolution, "+
				"got %v", err)
		}
		if len(s.resolutions) != 1 || len(s.envelopes) != 1 {
			t.Fatalf("%d resolutions and %d envelopes; exactly one of each may exist "+
				"(AT-18, AT-I11)", len(s.resolutions), len(s.envelopes))
		}
	})

	t.Run("the handler wins the race", func(t *testing.T) {
		s := newStores()
		providers := newProviders()
		a := abandon(s, billableAttempt(s, "2.000000000000"))
		annotatedChild(providers, a, "openai", "1.000000000000", nil)

		if _, err := testSettler(s).Settle(context.Background(), SettleRequest{
			Attempt:         a,
			Outcome:         OutcomeProviderSuccess,
			Observed:        observedCost("1.900000000000"),
			ServingProvider: "openai",
			Now:             testNow,
		}); err != nil {
			t.Fatalf("the handler's settlement: %v", err)
		}

		// The finalizer sweeps afterwards. A SETTLED attempt is terminal, so it is not
		// even a candidate — which is what keeps a settled charge from being touched.
		fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
		out, err := fin.Sweep(context.Background())
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if out.Claimed != 0 || out.Settled != 0 {
			t.Fatalf("the finalizer touched a settled attempt: %+v", out)
		}
		if len(s.resolutions) != 1 || len(s.envelopes) != 1 {
			t.Fatalf("%d resolutions and %d envelopes, want one of each",
				len(s.resolutions), len(s.envelopes))
		}
	})
}

// TestALiveRequestIsNotTheFinalizersBusiness is the regression test for the worst
// defect this package had.
//
// PROVIDER_ACCEPTED is the NORMAL state of a live streaming request between the
// provider's first byte and the settlement at the end of the response, and it holds
// no settlement lease — so a candidate query that filtered only on the lease
// returned every in-flight request in the fleet. The finalizer, running every 30
// seconds, would claim their fences; the handler that actually watched the
// generation would be fenced out and its evidence discarded; and the settlement
// would be made from the child record's partial figures or released as EXPOSURE_ONLY
// platform loss when there was none. On every long request.
//
// `stale_after` is the bound that makes it a finalizer rather than a race:
// MarkDispatching writes `now + max_request_duration + clock_skew`, and past it a
// request cannot legitimately still be running.
func TestALiveRequestIsNotTheFinalizersBusiness(t *testing.T) {
	s := newStores()
	providers := newProviders()
	// A live request: PROVIDER_ACCEPTED, no lease, stale_after in the future.
	live := billableAttempt(s, "2.000000000000")
	annotatedChild(providers, live, "openai", "1.000000000000", nil)
	// And one that really is abandoned, so the pass is not trivially empty.
	stale := abandon(s, billableAttempt(s, "2.000000000000"))
	annotatedChild(providers, stale, "openai", "1.000000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if out.Claimed != 1 || out.Settled != 1 {
		t.Fatalf("the pass must claim ONLY the abandoned attempt: %+v", out)
	}
	if _, ok := s.resolutions[live.ExecutionID]; ok {
		t.Fatal("the finalizer settled a request that may still be streaming; its handler is " +
			"about to settle it with better evidence and would now be fenced out")
	}
	if got := s.attempts[live.ExecutionID].SettlementFenceToken; got != 0 {
		t.Fatalf("the live attempt's fence was raised to %d, so its handler's settle will "+
			"match zero rows", got)
	}
	if _, ok := s.resolutions[stale.ExecutionID]; !ok {
		t.Fatal("the abandoned attempt was not settled, so its hold is still standing")
	}

	// Past its stale_after the live one becomes the finalizer's business, because by
	// then its request cannot still be running.
	later := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow.Add(12 * time.Minute)})
	out2, err := later.Sweep(context.Background())
	if err != nil {
		t.Fatalf("later sweep: %v", err)
	}
	if out2.Settled != 1 {
		t.Fatalf("an attempt past its stale_after must be finalized: %+v", out2)
	}
}

// TestALiveLeaseExcludesASecondFinalizer.
//
// The lease is what makes two finalizer pods not duplicate work. It is not a
// correctness requirement — ClaimFence would refuse anyway — but a pass that
// returned rows the claim rejects would look like a batch of failures.
func TestALiveLeaseExcludesASecondFinalizer(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := abandon(s, billableAttempt(s, "2.000000000000"))
	// No evidence anywhere and the window still open, so the first pass DEFERS and
	// leaves its lease in place.
	a.EvidenceWindowUntil = ptrTime(testNow.Add(time.Hour))
	s.attempts[a.ExecutionID] = *a

	first := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	out, err := first.Sweep(context.Background())
	if err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	if out.Claimed != 1 || out.Deferred != 1 {
		t.Fatalf("the first pass should claim and defer: %+v", out)
	}

	second := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow.Add(time.Second)})
	out2, err := second.Sweep(context.Background())
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if out2.Claimed != 0 {
		t.Fatalf("a live lease must exclude a second worker: %+v", out2)
	}

	// Once the lease EXPIRES the work becomes claimable again, or a crashed
	// finalizer would park an attempt forever.
	third := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow.Add(2 * time.Minute)})
	out3, err := third.Sweep(context.Background())
	if err != nil {
		t.Fatalf("third sweep: %v", err)
	}
	if out3.Claimed != 1 {
		t.Fatalf("an expired lease must be re-claimable: %+v", out3)
	}
}

// TestTheFinalizerPrefersAuthoritativeEvidence is AT-26's ordering, asserted as an
// ordering rather than as "it used something".
func TestTheFinalizerPrefersAuthoritativeEvidence(t *testing.T) {
	requestID := "prov-req-1"

	t.Run("the provider's own figure wins over the child record", func(t *testing.T) {
		s := newStores()
		providers := newProviders()
		a := abandon(s, billableAttempt(s, "2.000000000000"))
		annotatedChild(providers, a, "openai", "0.500000000000", &requestID)

		ev := &stubEvidence{
			queryable: true, found: true,
			obs: Observed{
				RatedActualKnown: true,
				RatedActual:      decimal.RequireFromString("1.250000000000"),
				PromptTokens:     111,
			},
		}
		fin := testFinalizer(s, providers, ev, &fixedClock{at: testNow})
		if _, err := fin.Sweep(context.Background()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		res := s.resolutions[a.ExecutionID]
		if !res.Money.CustomerCharge.Equal(decimal.RequireFromString("1.25")) {
			t.Errorf("charged %s; the provider's authoritative figure must win over the "+
				"child's annotation (AT-26)", res.Money.CustomerCharge)
		}
		if ev.calls != 1 {
			t.Errorf("the provider was queried %d times, want exactly 1", ev.calls)
		}
	})

	t.Run("a queryable provider that never billed us yields a known ZERO", func(t *testing.T) {
		s := newStores()
		providers := newProviders()
		a := abandon(s, billableAttempt(s, "2.000000000000"))
		annotatedChild(providers, a, "openai", "0.500000000000", &requestID)

		fin := testFinalizer(s, providers, &stubEvidence{queryable: true, found: false},
			&fixedClock{at: testNow})
		if _, err := fin.Sweep(context.Background()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		res := s.resolutions[a.ExecutionID]
		// A provider that has a lookup surface and does not recognise the request is
		// making a POSITIVE statement: it never billed us. That is the one path that
		// legitimately produces a zero-cost capture rather than a release.
		if res.Kind != billingcontract.ResolutionCapture {
			t.Errorf("resolution = %s, want CAPTURE of zero: the provider positively "+
				"stated it never billed us", res.Kind)
		}
		if !res.Money.CustomerCharge.IsZero() {
			t.Errorf("charged %s, want zero", res.Money.CustomerCharge)
		}
	})

	t.Run("with no queryable provider the child record is used and recorded as PARTIAL", func(t *testing.T) {
		s := newStores()
		providers := newProviders()
		a := abandon(s, billableAttempt(s, "2.000000000000"))
		annotatedChild(providers, a, "openai", "0.750000000000", &requestID)

		fin := testFinalizer(s, providers, &stubEvidence{queryable: false},
			&fixedClock{at: testNow})
		if _, err := fin.Sweep(context.Background()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		res := s.resolutions[a.ExecutionID]
		if !res.Money.CustomerCharge.Equal(decimal.RequireFromString("0.75")) {
			t.Errorf("charged %s, want the child's figure 0.75", res.Money.CustomerCharge)
		}
		// AT-26 requires the FALLBACK to be recorded, not merely permitted. The
		// evidence kind on a CAPTURE is unspecified per AZ-6b, so what records the
		// fallback is the release reason on the settlement — asserted below via the
		// usage row's source, which is the operator-visible half.
		if got := s.usage[a.ExecutionID].Source; got != "settlement_finalizer" {
			t.Errorf("usage source = %q, want settlement_finalizer so an operator can tell a "+
				"finalizer-written row from a handler-written one", got)
		}
		// And the row is ATTRIBUTABLE, which is the whole reason the attempt carries
		// the analytics identity: a row with user 0 and an empty model would poison
		// three trigger-maintained rollups that cannot be recomputed.
		if got := s.usage[a.ExecutionID]; got.UserID != 7 || got.Model != "gpt-5" ||
			got.Provider != "openai" {
			t.Errorf("the finalizer's usage row is not attributable: %+v", got)
		}
	})
}

// TestNoEvidenceInsideTheWindowIsDeferredRatherThanAbsorbed.
//
// Settling now would turn every transient provider outage into a wave of
// platform-absorbed releases, which is AT-34's window existing for no reason. The
// row stays UNCERTAIN and keeps alarming, which is what AT-11 asks for.
func TestNoEvidenceInsideTheWindowIsDeferredRatherThanAbsorbed(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := billableAttempt(s, "2.000000000000")
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(time.Hour))
	s.attempts[a.ExecutionID] = *a

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if out.Deferred != 1 || out.Settled != 0 {
		t.Fatalf("an attempt with no evidence inside its window must be deferred: %+v", out)
	}
	if len(s.resolutions) != 0 {
		t.Fatal("nothing may be settled")
	}
	if got := s.attempts[a.ExecutionID].State; got != billingcontract.AttemptUncertain {
		t.Errorf("the attempt is %s, want UNCERTAIN so it keeps alarming (AT-11)", got)
	}
	// AT-11 makes the backlog an open alert rather than a gauge somebody may consult.
	if out.Backlog != 1 {
		t.Errorf("backlog = %d, want 1", out.Backlog)
	}
}

// TestTheEvidenceWindowExpiryIsAnAuditedRelease is AT-36.
//
// It is the one place the platform deliberately eats an unknown rather than hold a
// customer's credit indefinitely, and the conservative direction is the customer's:
// nobody is charged for a generation nobody can evidence.
func TestTheEvidenceWindowExpiryIsAnAuditedRelease(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := billableAttempt(s, "2.000000000000")
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if out.Settled != 1 {
		t.Fatalf("an expired window must be resolved rather than left: %+v", out)
	}
	res := s.resolutions[a.ExecutionID]
	if res.Kind != billingcontract.ResolutionRelease {
		t.Errorf("resolution = %s, want RELEASE", res.Kind)
	}
	if !res.Money.CustomerCharge.IsZero() {
		t.Errorf("the customer was charged %s for a generation nobody could evidence",
			res.Money.CustomerCharge)
	}
	if res.Money.LossKind != billingcontract.LossExposureOnly {
		t.Errorf("loss kind = %s, want EXPOSURE_ONLY: AT-29 forbids aggregating an "+
			"evidence-free ceiling as realized loss", res.Money.LossKind)
	}
	if !res.Money.ExposureBound.Equal(*a.AuthorizedAmount) {
		t.Errorf("exposure bound = %s, want the full ceiling %s", res.Money.ExposureBound,
			a.AuthorizedAmount)
	}
	if res.ReleaseReason != "evidence_window_expired" {
		t.Errorf("release reason = %q, want evidence_window_expired", res.ReleaseReason)
	}
	// The customer is UNBLOCKED: the envelope that releases the hold exists and is
	// queued, which is the half that actually gives the credit back.
	if _, ok := s.envelopes[a.ExecutionID]; !ok {
		t.Fatal("no envelope: the hold would stand forever and the customer stays blocked")
	}
}

// TestANilEvidenceWindowIsNotTreatedAsExpired.
//
// The window is written on the DISPATCHING edge, so a nil one on a post-dispatch
// row should not happen — and if it does, the absence of a deadline is not evidence
// that time has run out. Treating it as expired would release holds for LIVE
// requests, which is a revenue leak dressed as a cleanup.
func TestANilEvidenceWindowIsNotTreatedAsExpired(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := billableAttempt(s, "2.000000000000")
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = nil
	s.attempts[a.ExecutionID] = *a

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow.Add(365 * 24 * time.Hour)})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if out.Settled != 0 || out.Deferred != 1 {
		t.Fatalf("a nil window must defer rather than release: %+v", out)
	}
}

// TestOneResolutionForAnUncertainAttemptAcrossManyPasses is AT-34's "resolves
// exactly once", driven the way it would actually break: repeated passes.
func TestOneResolutionForAnUncertainAttemptAcrossManyPasses(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := billableAttempt(s, "2.000000000000")
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a
	requestID := "prov-req-2"
	annotatedChild(providers, a, "openai", "1.000000000000", &requestID)

	for i := 0; i < 5; i++ {
		fin := testFinalizer(s, providers, &stubEvidence{},
			&fixedClock{at: testNow.Add(time.Duration(i) * 5 * time.Minute)})
		if _, err := fin.Sweep(context.Background()); err != nil {
			t.Fatalf("sweep %d: %v", i, err)
		}
	}
	if len(s.resolutions) != 1 {
		t.Fatalf("%d resolutions after five passes; AT-34 permits exactly one",
			len(s.resolutions))
	}
	if len(s.envelopes) != 1 {
		t.Fatalf("%d envelopes after five passes; AT-I11 permits exactly one",
			len(s.envelopes))
	}
	if len(s.usage) != 1 {
		t.Fatalf("%d usage rows; two would double-count the cost in three "+
			"trigger-maintained rollups", len(s.usage))
	}
}

// TestOneFailingAttemptDoesNotAbortThePass.
//
// One attempt whose provider is unreachable must not stop every other attempt's
// hold from being released.
func TestOneFailingAttemptDoesNotAbortThePass(t *testing.T) {
	s := newStores()
	providers := newProviders()

	broken := billableAttempt(s, "2.000000000000")
	broken.State = billingcontract.AttemptUncertain
	broken.SettlementPolicyVersion = "bm-v0-unknown-to-this-build"
	broken.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[broken.ExecutionID] = *broken

	healthy := billableAttempt(s, "2.000000000000")
	healthy.State = billingcontract.AttemptUncertain
	healthy.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[healthy.ExecutionID] = *healthy

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep returned an error; one bad attempt must not abort the pass: %v", err)
	}
	if out.Failed != 1 || out.Settled != 1 {
		t.Fatalf("want one failure and one settlement, got %+v", out)
	}
	if _, ok := s.resolutions[healthy.ExecutionID]; !ok {
		t.Error("the healthy attempt was not settled, so its customer's hold is still standing")
	}
	if _, ok := s.resolutions[broken.ExecutionID]; ok {
		t.Error("the attempt naming an unknown policy version must stay unsettled (AT-40)")
	}
}

// TestTheServingChildIsTheLastOne is AT-13 plus AT-39's fallback row.
//
// A fallback appends a second child, and the provider that actually served the
// request is the later one. Attributing the settlement to the first would name a
// provider that may have been perfectly healthy — and the AZ-29 breaker is keyed on
// that name.
func TestTheServingChildIsTheLastOne(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := billableAttempt(s, "2.000000000000")
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	// The primary failed with no figure; the fallback served and reported one.
	failed := &billingattempt.ProviderAttempt{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		PricingVersion: "pv1", StartedAt: testNow, Outcome: "rate_limited",
	}
	if _, err := providers.AppendProvider(context.Background(), failed); err != nil {
		t.Fatalf("append: %v", err)
	}
	annotatedChild(providers, a, "minimax", "1.000000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	// The usage row keeps the attempt's admission-time provider label, which is
	// analytics. The MONEY side is what has to name the serving interaction, and the
	// resolution's pricing version is where that is visible without a breaker trip.
	res, ok := s.resolutions[a.ExecutionID]
	if !ok {
		t.Fatal("the attempt was not settled")
	}
	// The fallback child carries its own pricing version (annotatedChild writes
	// "pv1", and the attempt's is "pv1" too, so this asserts the plumbing rather than
	// a difference) — the sharper assertion is the breaker key, below.
	if res.PricingVersion == "" {
		t.Error("the resolution carries no pricing version")
	}

	// AND THE BREAKER KEY. A capped capture on the same attempt must name the
	// FALLBACK's provider and the FALLBACK's pricing version, or a mispriced fallback
	// takes the primary's healthy route offline (AT-13, AZ-29).
	s2 := newStores()
	providers2 := newProviders()
	b := abandon(s2, billableAttempt(s2, "1.000000000000"))
	b.State = billingcontract.AttemptUncertain
	b.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s2.attempts[b.ExecutionID] = *b
	failedPrimary := &billingattempt.ProviderAttempt{
		ExecutionID: b.ExecutionID, ProviderKey: "anthropic",
		PricingVersion: "pv-primary", StartedAt: testNow, Outcome: "rate_limited",
	}
	if _, err := providers2.AppendProvider(context.Background(), failedPrimary); err != nil {
		t.Fatalf("append: %v", err)
	}
	fallback := &billingattempt.ProviderAttempt{
		ExecutionID: b.ExecutionID, ProviderKey: "minimax",
		PricingVersion:   "pv-fallback",
		RatedActualKnown: true,
		RatedActual:      ptrDecimal("2.500000000000"),
		Billable:         true,
		StartedAt:        testNow,
	}
	if _, err := providers2.AppendProvider(context.Background(), fallback); err != nil {
		t.Fatalf("append: %v", err)
	}
	fin2 := testFinalizer(s2, providers2, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin2.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(s2.trips) != 1 {
		t.Fatalf("%d breaker trips, want 1 for a capped capture", len(s2.trips))
	}
	if got := s2.trips[0]; got.provider != "minimax" || got.pricingVersion != "pv-fallback" {
		t.Errorf("the trip named (%s, %s); it must name the FALLBACK that served, or a "+
			"mispriced fallback takes the primary's healthy route offline",
			got.provider, got.pricingVersion)
	}
	if got := s2.resolutions[b.ExecutionID].PricingVersion; got != "pv-fallback" {
		t.Errorf("the resolution's pricing version is %q, want the serving child's", got)
	}
}

// ptrDecimal is the pointer-to-decimal helper a provider child's rated figure needs.
func ptrDecimal(v string) *decimal.Decimal {
	d := decimal.RequireFromString(v)
	return &d
}

// TestSweepWithNothingToDoIsCheap guards the inert case: every deployment starts
// these loops, and a deployment where nothing settles must not pay for it.
func TestSweepWithNothingToDoIsCheap(t *testing.T) {
	s := newStores()
	fin := testFinalizer(s, newProviders(), &stubEvidence{}, &fixedClock{at: testNow})
	out, err := fin.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if out.Claimed != 0 || out.Settled != 0 || out.Backlog != 0 {
		t.Fatalf("an empty sweep did something: %+v", out)
	}
	// And a nil finalizer is safe, because the job registers unconditionally.
	var nilFin *Finalizer
	if _, err := nilFin.Sweep(context.Background()); err != nil {
		t.Fatalf("a nil finalizer must be inert, got %v", err)
	}
	if _, err := (&Finalizer{}).Sweep(context.Background()); err != nil {
		t.Fatalf("a zero finalizer must be inert, got %v", err)
	}
	_ = uuid.Nil
}

// TestAFailedProviderTripsItsOwnBreaker is AT-14's safety half.
//
// A provider that failed AFTER doing work still cost the platform money. Its cost is
// not in the settlement's rated figure — that figure is the serving child's, and the
// ADR-0001 envelope has room for exactly one — so the LEDGER half of AT-14 is a
// cross-module gap. The breaker half is not: without it, the AZ-29 breaker is armed
// only for whichever provider happened to rescue the request, so a primary that
// keeps failing expensively accumulates unbounded platform loss with nothing to stop
// it serving.
func TestAFailedProviderTripsItsOwnBreaker(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := abandon(s, billableAttempt(s, "1.000000000000"))
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	// The primary did expensive work and then failed; the fallback served cheaply and
	// stayed WITHIN the hold, so the settlement itself owes no trip.
	failedPrimary := &billingattempt.ProviderAttempt{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		PricingVersion:   "pv-primary",
		RatedActualKnown: true,
		RatedActual:      ptrDecimal("4.000000000000"),
		Outcome:          "upstream_timeout",
		StartedAt:        testNow,
	}
	if _, err := providers.AppendProvider(context.Background(), failedPrimary); err != nil {
		t.Fatalf("append: %v", err)
	}
	annotatedChild(providers, a, "minimax", "0.500000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	res, ok := s.resolutions[a.ExecutionID]
	if !ok {
		t.Fatal("the attempt was not settled")
	}
	// The CUSTOMER pays for what served them and no more: the failed primary's cost
	// is platform loss, not a debit.
	if !res.Money.CustomerCharge.Equal(decimal.RequireFromString("0.5")) {
		t.Errorf("charged %s; the failed primary's cost must not reach the customer",
			res.Money.CustomerCharge)
	}
	// THE TRIP IS OWED AS DURABLE WORK, not attempted inline. Neither the customer's
	// authorization nor the settle transaction depends on the breaker store being
	// reachable — see billingsettle.BreakerWork for the two shapes that came before.
	if len(s.breakerWork) != 1 {
		t.Fatalf("%d owed trips recorded, want exactly 1 — the failed primary's",
			len(s.breakerWork))
	}
	if len(s.trips) != 0 {
		t.Fatalf("%d trips were attempted inside the settlement; the work is committed "+
			"with it and discharged after", len(s.trips))
	}

	// The DRAIN discharges it, naming the failed interaction's own triple.
	drained, failed, err := testSettler(s).DrainBreakerWork(context.Background(), 10)
	if err != nil {
		t.Fatalf("DrainBreakerWork: %v", err)
	}
	if drained != 1 || failed != 0 {
		t.Fatalf("drained %d and failed %d, want 1 and 0", drained, failed)
	}
	if len(s.trips) != 1 {
		t.Fatalf("%d breaker trips after the drain, want 1", len(s.trips))
	}
	got := s.trips[0]
	if got.provider != "anthropic" || got.pricingVersion != "pv-primary" {
		t.Errorf("the trip named (%s, %s); it must name the FAILED interaction's own "+
			"triple, not the fallback that rescued the request",
			got.provider, got.pricingVersion)
	}
	if !got.excess.Equal(decimal.RequireFromString("3")) {
		t.Errorf("the excess is %s, want 4 - 1 = 3", got.excess)
	}

	// AND A SECOND DRAIN DOES NOTHING, because the work is closed. Re-tripping would
	// be harmless (the breaker is idempotent on the triple) and re-doing it forever
	// would not be.
	drained, _, err = testSettler(s).DrainBreakerWork(context.Background(), 10)
	if err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if drained != 0 {
		t.Fatalf("the second drain discharged %d rows; the work was already closed", drained)
	}
}

// TestABreakerStoreOutageDoesNotHoldTheCustomersCredit is the liveness property the
// durable work exists for.
//
// An earlier version tripped inside the settle transaction, which made the customer's
// authorization the retry lease for somebody else's route protection: while the
// breaker write kept failing, the route kept serving ANYWAY — the trip was not
// landing either way — so holding their credit bought no safety and could hold it
// indefinitely, because a permanent constraint error never converges.
func TestABreakerStoreOutageDoesNotHoldTheCustomersCredit(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := abandon(s, billableAttempt(s, "1.000000000000"))
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	failedPrimary := &billingattempt.ProviderAttempt{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		PricingVersion:   "pv-primary",
		RatedActualKnown: true,
		RatedActual:      ptrDecimal("4.000000000000"),
		Outcome:          "upstream_timeout",
		StartedAt:        testNow,
	}
	if _, err := providers.AppendProvider(context.Background(), failedPrimary); err != nil {
		t.Fatalf("append: %v", err)
	}
	annotatedChild(providers, a, "minimax", "0.500000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	// THE SETTLEMENT COMMITTED. The customer's hold is resolved and their usage-limit
	// reservation is finalized, whatever the breaker store is doing.
	if _, ok := s.resolutions[a.ExecutionID]; !ok {
		t.Fatal("the settlement did not commit, so the customer's credit is still held")
	}

	// The breaker store is down. The drain reports the failure and RETAINS the work.
	s.failAt = "breaker.Trip"
	drained, failed, err := testSettler(s).DrainBreakerWork(context.Background(), 10)
	if err != nil {
		t.Fatalf("DrainBreakerWork: %v", err)
	}
	if drained != 0 || failed != 1 {
		t.Fatalf("drained %d and failed %d, want 0 and 1", drained, failed)
	}
	if len(s.breakerDeferred) != 1 {
		t.Fatal("the failure must be recorded on the row so the next pass backs off")
	}

	// And the next pass discharges it once the store is back.
	drained, failed, err = testSettler(s).DrainBreakerWork(context.Background(), 10)
	if err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if drained != 1 || failed != 0 {
		t.Fatalf("drained %d and failed %d after recovery, want 1 and 0", drained, failed)
	}
}

// TestTheOwedTripSurvivesARetriedSettlement.
//
// Enqueue is idempotent on (execution_id, child_seq): one failed interaction owes ONE
// trip however many times the settlement is attempted, or a crash-retry would trip
// the same route twice and reset a backoff the drain had already advanced.
func TestTheOwedTripSurvivesARetriedSettlement(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "1.000000000000")
	settler := testSettler(s)
	req := SettleRequest{
		Attempt:         a,
		Outcome:         OutcomeProviderSuccess,
		Observed:        observedCost("0.500000000000"),
		ServingProvider: "minimax",
		FailedInteractions: []FailedInteraction{{
			ChildSeq: 1, ProviderKey: "anthropic", PricingVersion: "pv-primary",
			RatedActual: decimal.RequireFromString("4.000000000000"),
		}},
		Now: testNow,
	}

	// The first attempt crashes on the outbox append, so nothing commits.
	s.failAt = "outbox.Append"
	if _, err := settler.Settle(context.Background(), req); err == nil {
		t.Fatal("the injected crash must surface")
	}
	if len(s.breakerWork) != 0 {
		t.Fatal("the owed trip must roll back with the settlement that recorded it")
	}

	// The retry commits, and records the trip once.
	if _, err := settler.Settle(context.Background(), req); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(s.breakerWork) != 1 {
		t.Fatalf("%d owed trips after one settlement, want 1", len(s.breakerWork))
	}
}

// hangingBreaker never answers. It is the failure the error-returning fake could not
// express: a store that accepts the call and then holds it until the deadline.
type hangingBreaker struct{ started chan struct{} }

func (b *hangingBreaker) Trip(ctx context.Context, _ billingroute.Producer,
	_, _ string, _ decimal.Decimal, _ string) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

// ctxAwareWork is memBreakerWork with the one property the real repository has and the
// fake did not: a write on a finished context FAILS. Without it a test cannot tell a
// deferral written on a live context from one written on the context the trip just
// exhausted — which is exactly the bug.
type ctxAwareWork struct{ memBreakerWork }

func (w ctxAwareWork) Defer(ctx context.Context, id uuid.UUID, seq int, reason string,
	next time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.memBreakerWork.Defer(ctx, id, seq, reason, next)
}

// TestAHungBreakerStoreCannotStarveTheSweepBehindIt.
//
// The drain shares the finalizer's loop, and for one release it shared its deadline
// too. A single Trip that blocked until that deadline left the settlement sweep with
// an already-expired context AND lost the deferral that would have backed the row off
// — so the row stayed immediately due and every later pass repeated the stall, holding
// other customers' abandoned authorizations behind somebody else's route protection.
//
// Two properties, and the second is the one that makes the first survive a restart:
// the pass RETURNS, and the failure is RECORDED.
func TestAHungBreakerStoreCannotStarveTheSweepBehindIt(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "1.000000000000")
	breaker := &hangingBreaker{started: make(chan struct{}, 1)}
	settler := NewSettler(Deps{
		Attempts:     memAttempts{s: s},
		UOW:          memUOW{s: s},
		Resolutions:  memResolutions{s: s},
		Observations: memObservations{s: s},
		Usage:        memUsage{s: s},
		Limits:       memLimits{s: s},
		Outbox:       memOutbox{s: s},
		Breaker:      breaker,
		BreakerWork:  ctxAwareWork{memBreakerWork{s: s}},
		Clock:        &fixedClock{at: testNow},
	}, zerolog.Nop())

	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt:         a,
		Outcome:         OutcomeProviderSuccess,
		Observed:        observedCost("0.500000000000"),
		ServingProvider: "minimax",
		FailedInteractions: []FailedInteraction{{
			ChildSeq: 1, ProviderKey: "anthropic", PricingVersion: "pv-primary",
			RatedActual: decimal.RequireFromString("4.000000000000"),
		}},
		Now: testNow,
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	var drained, failed int
	var err error
	go func() {
		drained, failed, err = settler.DrainBreakerWork(ctx, 10)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not return; a hung breaker store must cost one row's " +
			"timeout and not the pass")
	}
	if err != nil {
		t.Fatalf("DrainBreakerWork: %v", err)
	}
	if drained != 0 || failed != 1 {
		t.Fatalf("drained %d and failed %d, want 0 and 1", drained, failed)
	}

	// THE DEFERRAL LANDED even though the trip consumed the caller's deadline. Written
	// on the caller's context it would have been dropped, leaving the row immediately
	// due and the next pass repeating the same stall.
	if len(s.breakerDeferred) != 1 {
		t.Fatal("the failed attempt must be recorded so the row backs off; writing it " +
			"under the exhausted context is what made the stall permanent")
	}
}

// TestADrainStopsWhenItsDeadlineIsGoneRatherThanStartingAnotherTrip.
func TestADrainStopsWhenItsDeadlineIsGoneRatherThanStartingAnotherTrip(t *testing.T) {
	s := newStores()
	breaker := &hangingBreaker{started: make(chan struct{}, 1)}
	settler := NewSettler(Deps{
		Attempts:    memAttempts{s: s},
		UOW:         memUOW{s: s},
		Breaker:     breaker,
		BreakerWork: ctxAwareWork{memBreakerWork{s: s}},
		Clock:       &fixedClock{at: testNow},
	}, zerolog.Nop())

	for i := 1; i <= 3; i++ {
		s.breakerWork[uuid.Nil.String()+":"+strconv.Itoa(i)] = PendingTrip{
			ExecutionID: uuid.Nil, ChildSeq: i,
			RouteProducer: billingroute.ProducerChatCompletions, ProviderKey: "anthropic",
			PricingVersion: "pv", Excess: decimal.RequireFromString("1"), Reason: "hung",
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-breaker.started
		cancel()
	}()
	_, failed, err := settler.DrainBreakerWork(ctx, 10)
	if err != nil {
		t.Fatalf("DrainBreakerWork: %v", err)
	}
	if failed != 1 {
		t.Fatalf("failed %d, want 1: a cancelled pass must stop rather than start trips "+
			"it cannot finish", failed)
	}
}

// TestAFailedProviderUnderTheHoldTripsNothing, because the breaker exists to stop a
// MISPRICED route and an interaction that stayed inside the ceiling is not evidence
// of one. Tripping here would take a healthy provider offline every time it timed
// out.
func TestAFailedProviderUnderTheHoldTripsNothing(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := abandon(s, billableAttempt(s, "5.000000000000"))
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	cheapFailure := &billingattempt.ProviderAttempt{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		PricingVersion:   "pv-primary",
		RatedActualKnown: true,
		RatedActual:      ptrDecimal("0.200000000000"),
		Outcome:          "upstream_timeout",
		StartedAt:        testNow,
	}
	if _, err := providers.AppendProvider(context.Background(), cheapFailure); err != nil {
		t.Fatalf("append: %v", err)
	}
	annotatedChild(providers, a, "minimax", "0.500000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(s.breakerWork) != 0 {
		t.Fatalf("%d owed trips; a failed interaction inside the ceiling is not evidence "+
			"of a mispriced route", len(s.breakerWork))
	}
}

// TestAFailedChildWithNoEvidencedCostTripsNothing is AT-28l once more: not knowing
// what an interaction cost is not the same as it having cost nothing, and neither is
// an overage.
func TestAFailedChildWithNoEvidencedCostTripsNothing(t *testing.T) {
	s := newStores()
	providers := newProviders()
	a := abandon(s, billableAttempt(s, "1.000000000000"))
	a.State = billingcontract.AttemptUncertain
	a.EvidenceWindowUntil = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a

	unratedFailure := &billingattempt.ProviderAttempt{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		PricingVersion: "pv-primary", Outcome: "connection_reset", StartedAt: testNow,
	}
	if _, err := providers.AppendProvider(context.Background(), unratedFailure); err != nil {
		t.Fatalf("append: %v", err)
	}
	annotatedChild(providers, a, "minimax", "0.500000000000", nil)

	fin := testFinalizer(s, providers, &stubEvidence{}, &fixedClock{at: testNow})
	if _, err := fin.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(s.breakerWork) != 0 {
		t.Fatalf("%d owed trips for an interaction with no rated figure", len(s.breakerWork))
	}
}
