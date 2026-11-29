package billingsettle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

// ── E2: a downgraded CAPTURE must be observable ─────────────────────────────
//
// The defect these tests pin is not an incorrect record. `plan()`'s downgrade is
// right, the resolution row is well-formed, and the reconciler calls it
// consistent — because it IS consistent. What was missing is any signal that it
// happened, so a bug that downgraded EVERY capture (this branch fixed one) ran
// unnoticed until somebody drove a browser at a real stack.
//
// The counters are package-level collectors, so every assertion below is a DELTA
// across the call under test. Reading absolute values would couple these tests to
// whatever else in the package happened to settle first.

// counterSnapshot reads the settlement collectors into a flat map keyed
// `name{label=value,...}`.
//
// It registers them in a THROWAWAY registry rather than reaching for the
// process-wide one: a collector may belong to several registries, the package
// deliberately does not use the global registerer, and a test that gathered from
// the live registry would depend on bootstrap having run.
func counterSnapshot(t *testing.T) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(PrometheusCollectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, fam := range families {
		for _, m := range fam.GetMetric() {
			var pairs []string
			for _, l := range m.GetLabel() {
				pairs = append(pairs, l.GetName()+"="+l.GetValue())
			}
			sort.Strings(pairs)
			key := fam.GetName()
			if len(pairs) > 0 {
				key += "{" + strings.Join(pairs, ",") + "}"
			}
			out[key] = m.GetCounter().GetValue()
		}
	}
	return out
}

// delta is the increase in one series across a snapshot pair. A series absent
// from both reads as zero, which is what "nothing was emitted" means.
func delta(before, after map[string]float64, key string) float64 {
	return after[key] - before[key]
}

// settlementKey spells the label set the same way the production code does, so a
// renamed label breaks the test rather than silently reading zero.
func settlementKey(resolution, outcome, evidence, downgraded string) string {
	return fmt.Sprintf(
		"tokamak_billing_settlements_total{downgraded=%s,evidence_kind=%s,outcome=%s,resolution=%s}",
		downgraded, evidence, outcome, resolution)
}

const chargeSeries = "tokamak_billing_settled_charge_usd_total"

// loggingSettler mirrors testSettler with a capturable logger, because the
// downgrade WARNING is half of what E2 delivers: the counter says how often, and
// the line says on which route, provider and outcome.
func loggingSettler(s *memStores, w *bytes.Buffer) *Settler {
	return NewSettler(Deps{
		Attempts:     memAttempts{s: s},
		UOW:          memUOW{s: s},
		Resolutions:  memResolutions{s: s},
		Observations: memObservations{s: s},
		Usage:        memUsage{s: s},
		Limits:       memLimits{s: s},
		Outbox:       memOutbox{s: s},
		Breaker:      memBreaker{s: s},
		BreakerWork:  memBreakerWork{s: s},
		Clock:        &fixedClock{at: testNow},
	}, zerolog.New(w))
}

// keysOf names the series a gather saw, so a failing assertion says what WAS
// emitted rather than only what was not.
func keysOf(m map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestADowngradedCaptureIsCountedAndLogged.
//
// Under AT-39 a downgrade is the system stating it could not prove a charge. The
// customer is not debited and the ceiling is booked as platform exposure — so
// every one of these is revenue given up, and the ONLY places the fact existed
// before this were a boolean local to plan() and a 64-character text column.
func TestADowngradedCaptureIsCountedAndLogged(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	var logged bytes.Buffer
	settler := loggingSettler(s, &logged)

	before := counterSnapshot(t)
	res, err := settler.Settle(context.Background(), SettleRequest{
		Attempt: a,
		Outcome: OutcomeProviderSuccess,
		Observed: Observed{
			RatedActualKnown: false,
			EvidenceKind:     billingcontract.EvidenceAbsent,
		},
		ServingProvider: "openai",
		Now:             testNow,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	after := counterSnapshot(t)

	// The settlement itself is unchanged — this is telemetry, not a behaviour change.
	if res.Resolution.Kind != billingcontract.ResolutionRelease {
		t.Fatalf("resolution = %s, want RELEASE", res.Resolution.Kind)
	}

	// THE COUNTER CARRIES downgraded=true AND THE EVIDENCE KIND. Without the
	// evidence label a downgrade cannot be told from a release the caller asked for,
	// and `absent` versus `partial` is the difference between "the provider reported
	// nothing" and "we saw some of it and could not rate it".
	key := settlementKey(
		string(billingcontract.ResolutionRelease),
		string(OutcomeProviderSuccess),
		string(billingcontract.EvidenceAbsent),
		"true")
	if got := delta(before, after, key); got != 1 {
		t.Errorf("%s moved by %v, want 1.\nA downgraded capture with no counter is exactly "+
			"the bug this branch shipped: correct, self-consistent, and invisible.\nSeries "+
			"seen: %v", key, got, keysOf(after))
	}

	// And it is NOT counted as an ordinary release, or the downgrade ratio an alert
	// reads would be diluted by every legitimate refusal.
	plain := settlementKey(
		string(billingcontract.ResolutionRelease),
		string(OutcomeProviderSuccess),
		string(billingcontract.EvidenceAbsent),
		"false")
	if got := delta(before, after, plain); got != 0 {
		t.Errorf("%s moved by %v, want 0", plain, got)
	}

	// Nothing was captured, so the charge total must not move. A downgrade that
	// still incremented the revenue series would hide itself in the one number
	// meant to catch it.
	if got := delta(before, after, chargeSeries); got != 0 {
		t.Errorf("%s moved by %v on a settlement that charged nothing", chargeSeries, got)
	}

	// The log line, at Warn, under a stable event name, naming where to look.
	line := logged.String()
	if !strings.Contains(line, SettlementDowngradedEvent) {
		t.Fatalf("no %q line; `no_provider_evidence` is then findable only by scanning the "+
			"resolutions table. Log was:\n%s", SettlementDowngradedEvent, line)
	}
	if !strings.Contains(line, `"level":"warn"`) {
		t.Errorf("the downgrade was not logged at warn level; log was:\n%s", line)
	}
	for _, want := range []string{
		`"provider":"openai"`,
		`"route_producer":"chat.completions"`,
		`"outcome":"provider_success"`,
		`"evidence_kind":"absent"`,
		`"release_reason":"no_provider_evidence"`,
		a.ExecutionID.String(),
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the downgrade line is missing %s; an operator cannot tell which route "+
				"is being served for free. Log was:\n%s", want, line)
		}
	}
	if n := strings.Count(line, SettlementDowngradedEvent); n != 1 {
		t.Errorf("the downgrade was logged %d times, want exactly one per settlement", n)
	}
}

// TestALawfulDowngradeIsCountedButNotWarned.
//
// A0 now settles on client disconnect, and `client_disconnect` carries
// `Chargeable: true` — so a dropped stream whose final usage frame never arrived
// downgrades exactly like the shipped bug did. It is NOT the same thing: AT-21
// settles independently of client delivery, so a downgrade here is the policy
// working, and it is routine production traffic.
//
// Two consequences this test pins. The counter still counts it, because the
// `outcome` label is what lets an alert scope itself to the suspicious case. And
// the line drops to Info, because warning on every cancelled stream is how the
// provider_success downgrades that DO matter get buried — this codebase's own
// rule, stated for the deposit grace window: an alert that fires on the normal
// case is an alert that gets muted.
func TestALawfulDowngradeIsCountedButNotWarned(t *testing.T) {
	for _, outcome := range []Outcome{
		OutcomeClientDisconnect,
		OutcomeProviderErrorAfterWork,
		OutcomeSafetyKillAfterWork,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			if !downgradeIsExpectedFor(outcome) {
				t.Fatalf("%s must be classified as an expected downgrade", outcome)
			}
			s := newStores()
			a := billableAttempt(s, "2.000000000000")
			var logged bytes.Buffer
			settler := loggingSettler(s, &logged)

			before := counterSnapshot(t)
			res, err := settler.Settle(context.Background(), SettleRequest{
				Attempt: a,
				Outcome: outcome,
				Observed: Observed{
					RatedActualKnown: false,
					EvidenceKind:     billingcontract.EvidenceAbsent,
				},
				ServingProvider: "openai",
				Now:             testNow,
			})
			if err != nil {
				t.Fatalf("Settle: %v", err)
			}
			if res.Resolution.Kind != billingcontract.ResolutionRelease {
				t.Fatalf("resolution = %s, want RELEASE", res.Resolution.Kind)
			}
			after := counterSnapshot(t)

			// COUNTED, and separated by the outcome label. Without the label the
			// downgrade ratio would be dominated by cancelled streams.
			key := settlementKey(
				string(billingcontract.ResolutionRelease), string(outcome),
				string(billingcontract.EvidenceAbsent), "true")
			if got := delta(before, after, key); got != 1 {
				t.Errorf("%s moved by %v, want 1.\nSeries seen: %v", key, got, keysOf(after))
			}

			// LOGGED, under the same event name, at Info.
			line := logged.String()
			if !strings.Contains(line, SettlementDowngradedEvent) {
				t.Errorf("a lawful downgrade must still be greppable by event name; "+
					"log was:\n%s", line)
			}
			if !strings.Contains(line, `"downgrade_expected":true`) {
				t.Errorf("the line does not mark the downgrade as expected, so an operator "+
					"will chase a cancelled stream; log was:\n%s", line)
			}
			if strings.Contains(line, `"level":"warn"`) {
				t.Errorf("%s downgraded at WARN. Every cancelled stream would raise one, "+
					"burying the provider_success downgrades that matter; log was:\n%s",
					outcome, line)
			}
			if !strings.Contains(line, `"level":"info"`) {
				t.Errorf("the downgrade was not logged at info level; log was:\n%s", line)
			}
		})
	}
}

// TestOnlyAnUnevidencedSuccessIsTreatedAsSuspicious pins the other half of the
// classification: the outcome where there is no benign story must NOT be exempted
// along with its neighbours, or the anomaly alert has nothing left to fire on.
func TestOnlyAnUnevidencedSuccessIsTreatedAsSuspicious(t *testing.T) {
	if downgradeIsExpectedFor(OutcomeProviderSuccess) {
		t.Error("a provider_success downgrade must stay suspicious: the provider served the " +
			"WHOLE request and reported nothing, which is the shape of the defect this " +
			"branch fixed")
	}
	// The outcomes that cannot downgrade at all (their policy row is not
	// chargeable) must not be silently classified as expected either — a future
	// row change would then arrive pre-exempted.
	for _, o := range []Outcome{
		OutcomeProviderRejectedBeforeWork,
		OutcomeLocalPolicyRejection,
		OutcomeEvidenceWindowExpired,
	} {
		if downgradeIsExpectedFor(o) {
			t.Errorf("%s is not chargeable, so it cannot downgrade; exempting it in advance "+
				"would hide the change if its policy row ever became chargeable", o)
		}
	}
}

// TestAnEvidencedCaptureCountsTheChargeAndDoesNotWarn is the control.
//
// If the downgrade series moved on a healthy capture the alert would be noise,
// and if the charge series did NOT move a revenue collapse would be undetectable.
func TestAnEvidencedCaptureCountsTheChargeAndDoesNotWarn(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	var logged bytes.Buffer
	settler := loggingSettler(s, &logged)

	before := counterSnapshot(t)
	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt:         a,
		Outcome:         OutcomeProviderSuccess,
		Observed:        observedCost("1.500000000000"),
		ServingProvider: "openai",
		Now:             testNow,
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	after := counterSnapshot(t)

	// A CAPTURE states no evidence (AT-19c), so the recorded kind is the
	// unspecified zero value — rendered as a word rather than as an empty label,
	// which every query language shows as a blank.
	key := settlementKey(
		string(billingcontract.ResolutionCapture),
		string(OutcomeProviderSuccess),
		"unspecified", "false")
	if got := delta(before, after, key); got != 1 {
		t.Errorf("%s moved by %v, want 1.\nSeries seen: %v", key, got, keysOf(after))
	}
	if got := delta(before, after, chargeSeries); got != 1.5 {
		t.Errorf("%s moved by %v, want 1.5 — a collapse in captured amount is only "+
			"detectable if the healthy case moves it", chargeSeries, got)
	}
	if strings.Contains(logged.String(), SettlementDowngradedEvent) {
		t.Errorf("a fully evidenced capture logged a downgrade; log was:\n%s", logged.String())
	}
}

// TestARolledBackSettlementEmitsNothing is the reason the hook is after the
// commit and not inside it.
//
// A counter lives in process memory and a transaction does not, so an increment
// written inside the settle transaction SURVIVES the rollback — leaving a series
// claiming money moved that no row anywhere supports. Reconciling the metric
// against the database then finds a discrepancy that is entirely an artefact of
// the metric, which is worse than having no metric at all: it spends the
// credibility of the one number an operator has.
func TestARolledBackSettlementEmitsNothing(t *testing.T) {
	// Every write inside the transaction, one per run. The outbox append is the
	// LAST one before the commit, so it is the case where the most work had already
	// succeeded — and the one an "increment as we go" implementation would get wrong.
	for _, failAt := range []string{
		"attempts.Apply",
		"resolutions.Insert",
		"usage.Record",
		"limits.Finalize",
		"outbox.Append",
	} {
		t.Run(failAt, func(t *testing.T) {
			s := newStores()
			a := billableAttempt(s, "2.000000000000")
			s.failAt = failAt
			var logged bytes.Buffer
			settler := loggingSettler(s, &logged)

			before := counterSnapshot(t)
			_, err := settler.Settle(context.Background(), SettleRequest{
				Attempt: a,
				Outcome: OutcomeProviderSuccess,
				Observed: Observed{
					RatedActualKnown: false,
					EvidenceKind:     billingcontract.EvidenceAbsent,
				},
				ServingProvider: "openai",
				Now:             testNow,
			})
			if err == nil {
				t.Fatalf("the injected failure at %s did not fail the settlement", failAt)
			}
			if !errors.Is(err, errBoom) {
				t.Fatalf("Settle returned %v, want the injected crash", err)
			}
			if _, settled := s.resolutions[a.ExecutionID]; settled {
				t.Fatal("the fake committed a resolution the transaction rolled back")
			}
			after := counterSnapshot(t)

			for key, v := range after {
				if v != before[key] {
					t.Errorf("%s moved from %v to %v on a settlement that ROLLED BACK; a "+
						"counter that outlives its transaction reports money that no row "+
						"supports", key, before[key], v)
				}
			}
			if strings.Contains(logged.String(), SettlementDowngradedEvent) {
				t.Errorf("a rolled-back settlement announced a downgrade that never "+
					"committed; log was:\n%s", logged.String())
			}
		})
	}
}

// TestAnAlreadySettledAttemptEmitsNothing.
//
// The idempotent-success path answers with the STORED resolution: nothing was
// settled by this call. Counting it would inflate every series by however many
// times a handler retried, which is precisely the shape of a metric that cannot
// be reconciled against the table.
func TestAnAlreadySettledAttemptEmitsNothing(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	settler := testSettler(s)
	req := SettleRequest{
		Attempt:         a,
		Outcome:         OutcomeProviderSuccess,
		Observed:        observedCost("1.500000000000"),
		ServingProvider: "openai",
		Now:             testNow,
	}
	if _, err := settler.Settle(context.Background(), req); err != nil {
		t.Fatalf("first Settle: %v", err)
	}

	before := counterSnapshot(t)
	res, err := settler.Settle(context.Background(), req)
	if err != nil {
		t.Fatalf("second Settle: %v", err)
	}
	if !res.Stored {
		t.Fatal("the second call should have answered from the stored resolution")
	}
	after := counterSnapshot(t)
	for key, v := range after {
		if v != before[key] {
			t.Errorf("%s moved from %v to %v on an idempotent replay; the series would then "+
				"count handler retries rather than settlements", key, before[key], v)
		}
	}
}

// TestASettlementRefusedBeforeTheTransactionEmitsNothing: `plan()` runs outside
// the transaction and can refuse. Reporting from there would announce a
// settlement that never opened a transaction, let alone committed.
func TestASettlementRefusedBeforeTheTransactionEmitsNothing(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	// A zero ceiling with nothing rated is the AT-28h refusal: there is nothing to
	// bound the platform's exposure with.
	zero := decimal.Zero
	a.AuthorizedAmount = &zero
	s.attempts[a.ExecutionID] = *a
	settler := testSettler(s)

	before := counterSnapshot(t)
	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt: a,
		Outcome: OutcomeProviderSuccess,
		Observed: Observed{
			RatedActualKnown: false,
			EvidenceKind:     billingcontract.EvidenceAbsent,
		},
		ServingProvider: "openai",
		Now:             testNow,
	}); err == nil {
		t.Fatal("a zero ceiling with no rated figure must be refused (AT-28h)")
	}
	after := counterSnapshot(t)
	for key, v := range after {
		if v != before[key] {
			t.Errorf("%s moved on a settlement refused before the transaction opened", key)
		}
	}
}

// TestTheOutcomeLabelsAreABoundedClosedSet.
//
// Every label on settlementsTotal is a build-time enum, and the bound is
// arithmetic over the enumerations themselves so that adding an outcome moves it
// rather than leaving a stale number in a comment. The assertion exists because
// an unbounded label on a money metric is how a metrics backend falls over on a
// bad deploy — and the tempting labels here (subject, route, provider, model,
// release reason) are all per-request.
func TestTheOutcomeLabelsAreABoundedClosedSet(t *testing.T) {
	// 3 resolutions × 7 outcomes × 4 evidence kinds (3 named + unspecified) × 2.
	if maxSettlementSeries != 3*7*4*2 {
		t.Fatalf("maxSettlementSeries = %d; the enumerations changed shape, so re-check "+
			"that the label set is still bounded", maxSettlementSeries)
	}
	if maxSettlementSeries > 1000 {
		t.Errorf("maxSettlementSeries = %d, which is no longer a bounded label set",
			maxSettlementSeries)
	}
	// The zero value has to render as something an operator can select on.
	if evidenceLabel(billingcontract.EvidenceUnspecified) == "" {
		t.Error("the unspecified evidence kind renders as an empty label value, which every " +
			"dashboard shows as a blank — indistinguishable from a label nobody set")
	}
	for _, k := range billingcontract.AllEvidenceKinds() {
		if evidenceLabel(k) != string(k) {
			t.Errorf("evidenceLabel(%q) = %q; a named evidence kind must render verbatim",
				k, evidenceLabel(k))
		}
	}
}

const chargeWithoutUsageSeriesPrefix = "tokamak_billing_settlements_charge_without_usage_total"

func chargeWithoutUsageKey(outcome string) string {
	return fmt.Sprintf("%s{outcome=%s}", chargeWithoutUsageSeriesPrefix, outcome)
}

// TestAChargeOverNoObservedUsageIsCountedAndLogged: a positive charge over four zero token figures and no images is a
// debit the evidence cannot explain; before Observed carried an image count this
// detector could not be built without paging on every picture.
func TestAChargeOverNoObservedUsageIsCountedAndLogged(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	var logged bytes.Buffer
	settler := loggingSettler(s, &logged)

	obs := observedCost("1.500000000000")
	obs.PromptTokens, obs.CompletionTokens = 0, 0 // rated, charged, and nothing observed

	before := counterSnapshot(t)
	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt: a, Outcome: OutcomeProviderSuccess, Observed: obs,
		ServingProvider: "openai", Now: testNow,
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	after := counterSnapshot(t)

	key := chargeWithoutUsageKey(string(OutcomeProviderSuccess))
	if got := delta(before, after, key); got != 1 {
		t.Errorf("%s moved by %v, want 1.\nSeries seen: %v", key, got, keysOf(after))
	}
	if !strings.Contains(logged.String(), ChargeWithoutUsageEvent) {
		t.Errorf("no %s line was logged; log was:\n%s", ChargeWithoutUsageEvent, logged.String())
	}
}

// TestAnImageChargeIsNotAChargeWithoutUsage — the false positive the detector
// was abandoned over the first time: image generation is priced per image and
// legitimately reports no tokens. The image count on Observed is what tells it
// apart.
func TestAnImageChargeIsNotAChargeWithoutUsage(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	var logged bytes.Buffer
	settler := loggingSettler(s, &logged)

	obs := observedCost("1.500000000000")
	obs.PromptTokens, obs.CompletionTokens = 0, 0
	obs.Images = 2

	before := counterSnapshot(t)
	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt: a, Outcome: OutcomeProviderSuccess, Observed: obs,
		ServingProvider: "openai", Now: testNow,
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	after := counterSnapshot(t)
	if got := delta(before, after, chargeWithoutUsageKey(string(OutcomeProviderSuccess))); got != 0 {
		t.Errorf("an image charge moved the charge-without-usage counter by %v; it must not", got)
	}
	if strings.Contains(logged.String(), ChargeWithoutUsageEvent) {
		t.Errorf("an image charge logged %s", ChargeWithoutUsageEvent)
	}
}

// TestAnOrdinaryTokenChargeIsNotAChargeWithoutUsage — and neither is the common
// case, or the series would be noise.
func TestAnOrdinaryTokenChargeIsNotAChargeWithoutUsage(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2.000000000000")
	settler := testSettler(s)

	before := counterSnapshot(t)
	if _, err := settler.Settle(context.Background(), SettleRequest{
		Attempt: a, Outcome: OutcomeProviderSuccess, Observed: observedCost("1.500000000000"),
		ServingProvider: "openai", Now: testNow,
	}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	after := counterSnapshot(t)
	if got := delta(before, after, chargeWithoutUsageKey(string(OutcomeProviderSuccess))); got != 0 {
		t.Errorf("a token charge moved the charge-without-usage counter by %v", got)
	}
}
