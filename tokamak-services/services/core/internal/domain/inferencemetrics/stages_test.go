package inferencemetrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Every stage, outcome and endpoint has a fixed label, and an out-of-range
// value folds to "other" instead of minting a series.
func TestStageLabelsAreBounded(t *testing.T) {
	seen := map[string]bool{}
	for s := AdmissionStage(0); s < admissionStageCount; s++ {
		name := s.String()
		if name == "" || name == Other || seen[name] {
			t.Fatalf("stage %d has label %q (empty, other or duplicate)", s, name)
		}
		seen[name] = true
	}
	if got := AdmissionStage(200).String(); got != Other {
		t.Fatalf("out-of-range stage = %q", got)
	}
	if got := Outcome(9).String(); got != Other {
		t.Fatalf("out-of-range outcome = %q", got)
	}
	if got := Endpoint(77).String(); got != Other {
		t.Fatalf("out-of-range endpoint = %q", got)
	}
}

func TestEndpointFamily(t *testing.T) {
	for path, want := range map[string]Endpoint{
		"/v1/chat/completions":   EndpointChat,
		"/chat/completions":      EndpointChat,
		"/messages":              EndpointMessages,
		"/v1/messages":           EndpointMessages,
		"/messages/count_tokens": EndpointMessages,
		"/responses":             EndpointResponses,
		"/responses/compact":     EndpointResponses,
		"/images/generations":    EndpointImages,
		"/v1/images/edits":       EndpointImages,
		"/systemone":             EndpointSystemOne,
		"":                       EndpointOther,
		"/completions":           EndpointOther,
		"/messagesX":             EndpointOther,
		"/v1/models":             EndpointOther,
		"/chat/completions?x=1":  EndpointOther,
		"/org/123/chat":          EndpointOther,
	} {
		if got := EndpointFamily(path); got != want {
			t.Errorf("EndpointFamily(%q) = %s, want %s", path, got, want)
		}
	}
}

// The new series register, carry exactly their declared label names, and
// expose a bounded, pre-created set of children whose values are all on the
// allow-lists.
func TestStageSeriesRegistrationAndCardinality(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(PrometheusCollectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	stages := map[string]bool{}
	for s := AdmissionStage(0); s < admissionStageCount; s++ {
		stages[s.String()] = true
	}
	outcomes := map[string]bool{"ok": true, "rejected": true, "error": true}
	endpoints := map[string]bool{}
	for e := Endpoint(0); e < endpointCount; e++ {
		endpoints[e.String()] = true
	}
	streams := map[string]bool{"true": true, "false": true}
	routeKinds := map[string]bool{"": true, "direct": true, "auto": true}
	splitStages := 0
	for s := AdmissionStage(0); s < admissionStageCount; s++ {
		if s.SplitsByRoute() {
			splitStages++
		}
	}
	admissionChildren := (int(admissionStageCount) + splitStages*(int(routeKindCount)-1)) * int(outcomeCount)

	want := map[string]struct {
		labels  map[string]map[string]bool
		maxKids int
	}{
		"tokamak_inference_admission_stage_seconds":        {map[string]map[string]bool{"stage": stages, "outcome": outcomes, "route_kind": routeKinds}, admissionChildren},
		"tokamak_inference_upstream_headers_seconds":       {map[string]map[string]bool{"endpoint": endpoints, "stream": streams}, int(endpointCount) * 2},
		"tokamak_inference_upstream_first_byte_seconds":    {map[string]map[string]bool{"endpoint": endpoints, "stream": streams}, int(endpointCount) * 2},
		"tokamak_inference_upstream_first_content_seconds": {map[string]map[string]bool{"endpoint": endpoints, "stream": streams}, int(endpointCount) * 2},
	}
	found := map[string]int{}
	for _, fam := range families {
		spec, ok := want[fam.GetName()]
		if !ok {
			continue
		}
		found[fam.GetName()] = len(fam.GetMetric())
		if len(fam.GetMetric()) > spec.maxKids {
			t.Fatalf("%s has %d children, bound is %d", fam.GetName(), len(fam.GetMetric()), spec.maxKids)
		}
		for _, m := range fam.GetMetric() {
			if len(m.GetLabel()) != len(spec.labels) {
				t.Fatalf("%s child has labels %v", fam.GetName(), m.GetLabel())
			}
			for _, l := range m.GetLabel() {
				allowed, ok := spec.labels[l.GetName()]
				if !ok || !allowed[l.GetValue()] {
					t.Fatalf("%s carries label %s=%q outside its allow-list", fam.GetName(), l.GetName(), l.GetValue())
				}
			}
			if fam.GetName() == "tokamak_inference_admission_stage_seconds" {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				assertRouteKindOnlyOnSplitStages(t, labels["stage"], labels["route_kind"])
			}
		}
	}
	// Pre-created: every stage's ok child (both route kinds of a split stage)
	// and every endpoint/stream pair.
	if found["tokamak_inference_admission_stage_seconds"] < int(admissionStageCount)+splitStages {
		t.Fatalf("admission ok children not pre-created: %d", found["tokamak_inference_admission_stage_seconds"])
	}
	for _, name := range []string{"tokamak_inference_upstream_headers_seconds", "tokamak_inference_upstream_first_byte_seconds", "tokamak_inference_upstream_first_content_seconds"} {
		if found[name] != int(endpointCount)*2 {
			t.Fatalf("%s children = %d, want %d pre-created", name, found[name], int(endpointCount)*2)
		}
	}
}

// route_kind is set exactly on the stages the router's latency lands in;
// every other stage keeps the series it had before the label existed.
func assertRouteKindOnlyOnSplitStages(t *testing.T, stage, route string) {
	t.Helper()
	split := stage == AdmissionModelResolution.String() || stage == AdmissionTotal.String()
	if split != (route != "") {
		t.Fatalf("stage %q has route_kind %q", stage, route)
	}
}

func TestSplitStagesAreModelResolutionAndTotal(t *testing.T) {
	for s := AdmissionStage(0); s < admissionStageCount; s++ {
		want := s == AdmissionModelResolution || s == AdmissionTotal
		if s.SplitsByRoute() != want {
			t.Fatalf("%s SplitsByRoute = %v", s, !want)
		}
	}
	if RouteKind(9).String() != "direct" {
		t.Fatalf("out-of-range route kind = %q", RouteKind(9).String())
	}
}

// An auto request's model_resolution and total land on route_kind=auto and
// leave the direct children alone; a stage that does not split ignores the
// kind; the unlabelled reader sums both kinds.
func TestObserveAdmissionStageRoute(t *testing.T) {
	autoRes := AdmissionStageRouteSamples(AdmissionModelResolution, RouteAuto, OutcomeOK)
	directRes := AdmissionStageRouteSamples(AdmissionModelResolution, RouteDirect, OutcomeOK)
	allRes := AdmissionStageSamples(AdmissionModelResolution, OutcomeOK)
	autoRej := AdmissionStageRouteSamples(AdmissionModelResolution, RouteAuto, OutcomeRejected)
	gate := AdmissionStageSamples(AdmissionModelGate, OutcomeOK)

	ObserveAdmissionStageRoute(AdmissionModelResolution, RouteAuto, OutcomeOK, 150*time.Millisecond)
	ObserveAdmissionStageRoute(AdmissionModelResolution, RouteAuto, OutcomeRejected, time.Millisecond)
	ObserveAdmissionStage(AdmissionModelResolution, OutcomeOK, 300*time.Microsecond)
	ObserveAdmissionStageRoute(AdmissionModelGate, RouteAuto, OutcomeOK, time.Millisecond)

	if got := AdmissionStageRouteSamples(AdmissionModelResolution, RouteAuto, OutcomeOK) - autoRes; got != 1 {
		t.Fatalf("auto model_resolution delta = %d", got)
	}
	if got := AdmissionStageRouteSamples(AdmissionModelResolution, RouteDirect, OutcomeOK) - directRes; got != 1 {
		t.Fatalf("direct model_resolution delta = %d", got)
	}
	if got := AdmissionStageSamples(AdmissionModelResolution, OutcomeOK) - allRes; got != 2 {
		t.Fatalf("summed model_resolution delta = %d", got)
	}
	if got := AdmissionStageRouteSamples(AdmissionModelResolution, RouteAuto, OutcomeRejected) - autoRej; got != 1 {
		t.Fatalf("auto rejected delta = %d", got)
	}
	if got := AdmissionStageSamples(AdmissionModelGate, OutcomeOK) - gate; got != 1 {
		t.Fatalf("model_gate delta = %d", got)
	}
}

func TestModelRouterCountersAreBounded(t *testing.T) {
	before := ModelRouterClassifications(ClassificationCoalesced)
	ObserveModelRouterClassification(ClassificationCoalesced)
	if got := ModelRouterClassifications(ClassificationCoalesced) - before; got != 1 {
		t.Fatalf("coalesced delta = %v", got)
	}
	other := ModelRouterClassifications(Other)
	ObserveModelRouterClassification("org-42")
	if got := ModelRouterClassifications(Other) - other; got != 1 {
		t.Fatalf("an unknown result must fold to other: %v", got)
	}
	fallback := ModelRouterDecisions(RouterDecisionClassifierFailed)
	ObserveModelRouterDecision(RouterDecisionClassifierFailed)
	ObserveModelRouterDecision("anything")
	if got := ModelRouterDecisions(RouterDecisionClassifierFailed) - fallback; got != 1 {
		t.Fatalf("classifier_failed delta = %v", got)
	}
	if ModelRouterDecisions(Other) < 1 {
		t.Fatal("an unknown reason must fold to other")
	}
}

func TestObserveAdmissionStage(t *testing.T) {
	before := AdmissionStageSamples(AdmissionCreditAuthorize, OutcomeRejected)
	ObserveAdmissionStage(AdmissionCreditAuthorize, OutcomeRejected, 3*time.Millisecond)
	if got := AdmissionStageSamples(AdmissionCreditAuthorize, OutcomeRejected) - before; got != 1 {
		t.Fatalf("rejected sample delta = %d", got)
	}
	before = AdmissionStageSamples(AdmissionTotal, OutcomeOK)
	ObserveAdmissionSince(AdmissionTotal, OutcomeOK, time.Now().Add(-time.Millisecond))
	ObserveAdmissionStage(AdmissionTotal, OutcomeOK, -time.Second) // clock skew is clamped, not dropped
	if got := AdmissionStageSamples(AdmissionTotal, OutcomeOK) - before; got != 2 {
		t.Fatalf("ok sample delta = %d", got)
	}
	h0, f0, c0 := UpstreamSamples(Endpoint(99), true)
	ObserveUpstreamHeaders(Endpoint(99), true, time.Second)
	ObserveUpstreamFirstByte(Endpoint(99), true, time.Millisecond)
	ObserveUpstreamFirstContent(Endpoint(99), true, 2*time.Second)
	ObserveUpstreamFirstContent(Endpoint(99), true, -time.Second) // negative is dropped
	h1, f1, c1 := UpstreamSamples(EndpointOther, true)
	if h1-h0 != 1 || f1-f0 != 1 || c1-c0 != 1 {
		t.Fatalf("an out-of-range endpoint must land on other once each: %d/%d/%d", h1-h0, f1-f0, c1-c0)
	}
}

// The success-path observation is an array index and one histogram update.
func BenchmarkObserveAdmissionStageOK(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		ObserveAdmissionStage(AdmissionTrafficAcquire, OutcomeOK, 750*time.Microsecond)
	}
}

func BenchmarkObserveAdmissionStageRejected(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		ObserveAdmissionStage(AdmissionTrafficAcquire, OutcomeRejected, 750*time.Microsecond)
	}
}

func BenchmarkObserveUpstreamTimings(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		ObserveUpstreamHeaders(EndpointMessages, true, 800*time.Millisecond)
		ObserveUpstreamFirstByte(EndpointMessages, true, 2*time.Millisecond)
		ObserveUpstreamFirstContent(EndpointMessages, true, 1200*time.Millisecond)
	}
}

func BenchmarkEndpointFamily(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = EndpointFamily("/responses")
	}
}
