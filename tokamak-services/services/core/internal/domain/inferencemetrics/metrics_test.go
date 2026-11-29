package inferencemetrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Every label is folded onto an allow-list, so a caller-controlled string (a
// model name, a provider row's free-text kind, an unknown refusal code) can
// never mint a series.
func TestLabelsAreBounded(t *testing.T) {
	if got := ProviderKindLabel("anthropic"); got != "anthropic" {
		t.Fatalf("known provider kind folded to %q", got)
	}
	for _, raw := range []string{"", "Anthropic", "my-custom-thing", "anthropic\n"} {
		if got := ProviderKindLabel(raw); got != Other {
			t.Fatalf("ProviderKindLabel(%q) = %q, want other", raw, got)
		}
	}
	if s, c := RejectCode(StageCredit, "insufficient_credit"); s != StageCredit || c != "insufficient_credit" {
		t.Fatalf("a billing table code was not kept: %s/%s", s, c)
	}
	if s, c := RejectCode(StageGuard, "upstream_cooldown"); s != StageGuard || c != Other {
		t.Fatalf("a code the guard cannot return was kept: %s/%s", s, c)
	}
	if s, c := RejectCode(Stage("gateway"), "rate_limit"); s != Stage(Other) || c != Other {
		t.Fatalf("an unknown stage minted a series: %s/%s", s, c)
	}
	if got := StreamEndReason("eof"); got != Other {
		t.Fatalf("StreamEndReason(eof) = %q, want other", got)
	}
}

// Every code in the billing admission table is a credit-stage code, so a
// refusal billing can return is never filed as "other".
func TestEveryAdmissionRefusalIsACreditCode(t *testing.T) {
	for _, code := range []string{"insufficient_credit", "billing_frozen", "billing_unavailable", "not_safely_billable", "principal_provisioning", CodeUsageLimitExceeded} {
		if _, c := RejectCode(StageCredit, code); c != code {
			t.Fatalf("credit code %q folded to %q", code, c)
		}
	}
}

// The series whose producers exist in this build are present at zero before
// the first event, so "series present on stag" does not wait for traffic.
func TestLiveSeriesArePreCreated(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(PrometheusCollectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	labels := map[string]map[string]bool{}
	for _, fam := range families {
		set := map[string]bool{}
		for _, m := range fam.GetMetric() {
			key := ""
			for _, l := range m.GetLabel() {
				key += l.GetName() + "=" + l.GetValue() + ","
			}
			set[key] = true
		}
		labels[fam.GetName()] = set
	}
	for _, want := range []string{"reason=complete,", "reason=client_gone,", "reason=upstream_error,", "reason=idle_timeout,", "reason=max_lifetime,"} {
		if !labels["tokamak_inference_stream_end_total"][want] {
			t.Fatalf("stream end series %q missing: %v", want, labels["tokamak_inference_stream_end_total"])
		}
	}
	for _, want := range []string{
		"code=model_not_found,stage=model,",
		"code=rate_limit,stage=guard,",
		"code=upstream_cooldown,stage=cooldown,",
		"code=insufficient_credit,stage=credit,",
	} {
		if !labels["tokamak_inference_reject_total"][want] {
			t.Fatalf("reject series %q missing", want)
		}
	}
	for _, want := range []string{"reused=true,", "reused=false,"} {
		if !labels["tokamak_upstream_conn_reused_total"][want] {
			t.Fatalf("conn reuse series %q missing", want)
		}
	}
}

func TestObserversMoveTheirSeries(t *testing.T) {
	before := RejectCount(StageModel, CodeModelNotFound)
	ObserveReject(StageModel, CodeModelNotFound)
	if got := RejectCount(StageModel, CodeModelNotFound); got != before+1 {
		t.Fatalf("reject delta = %v", got-before)
	}

	endBefore := StreamEndCount(StreamEndClientGone)
	ObserveStreamEnd(StreamEndClientGone)
	if got := StreamEndCount(StreamEndClientGone); got != endBefore+1 {
		t.Fatalf("stream end delta = %v", got-endBefore)
	}

	n, sum := CooldownPark("groq")
	ObserveCooldownPark("groq", 60*time.Second)
	ObserveCooldownPark("groq", 0) // nothing was parked; not a sample
	if n2, sum2 := CooldownPark("groq"); n2 != n+1 || sum2-sum != 60 {
		t.Fatalf("cooldown park samples %d->%d, sum %v->%v", n, n2, sum, sum2)
	}

	reused := UpstreamConnCount(true)
	ObserveUpstreamConn(true)
	if got := UpstreamConnCount(true); got != reused+1 {
		t.Fatalf("conn reuse delta = %v", got-reused)
	}
}
