// Package inferencemetrics owns core's inference-path Prometheus series:
// how streams end, where requests are
// refused, how long an upstream 429 parks a scope, whether upstream
// connections are reused, and how often a client resends the same prompt in
// one session.
//
// The collectors live in a domain package, not in bootstrap, so the handlers
// (traffic-guard, the credit gate, the dialect routes) and the passthrough
// infrastructure can all observe without importing each other or bootstrap.
// bootstrap/runtime registers PrometheusCollectors on its explicit
// per-process registry; nothing here touches the global registerer.
//
// CARDINALITY: every label value is folded onto a fixed allow-list before it
// reaches a collector. No session id, org id, model string or raw error text
// can become a label; anything unrecognised is filed as "other".
package inferencemetrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract/billingcontract"
	domainmodel "tokamak/core/internal/domain/model"
)

// Other is the label value for anything outside an allow-list.
const Other = "other"

// Stream end reasons (`tokamak_inference_stream_end_total{reason}`).
const (
	StreamEndComplete      = "complete"
	StreamEndClientGone    = "client_gone"
	StreamEndIdleTimeout   = "idle_timeout"
	StreamEndMaxLifetime   = "max_lifetime"
	StreamEndUpstreamError = "upstream_error"
)

var streamEndReasons = map[string]bool{
	StreamEndComplete:      true,
	StreamEndClientGone:    true,
	StreamEndIdleTimeout:   true,
	StreamEndMaxLifetime:   true,
	StreamEndUpstreamError: true,
}

// liveStreamEndReasons are the reasons some producer in this build emits;
// they are pre-created at zero so the series exist before the first stream.
var liveStreamEndReasons = []string{StreamEndComplete, StreamEndClientGone, StreamEndUpstreamError, StreamEndIdleTimeout, StreamEndMaxLifetime}

// Repeat-prompt client labels (`tokamak_inference_repeat_prompt_total{client}`).
// Anything else is Other.
const (
	RepeatClientClaude = "claude"
	RepeatClientCodex  = "codex"
	RepeatClientOmp    = "omp"
)

var repeatClients = map[string]bool{RepeatClientClaude: true, RepeatClientCodex: true, RepeatClientOmp: true, Other: true}

// Stage is where on the inference path a request was refused
// (`tokamak_inference_reject_total{stage}`), in the order §2.1 runs them.
type Stage string

const (
	// StageGuard is core's traffic-guard middleware: the organization, user,
	// team and key buckets (§2.1 step 4).
	StageGuard Stage = "guard"
	// StageModel is model resolution: an unknown model or a failed
	// `tokamak/auto` route (§2.1 step 5).
	StageModel Stage = "model"
	// StageCooldown is the provider capacity step (§2.1 step 6), which is
	// where an upstream 429's cooldown is read. The code says whether the
	// cooldown or the provider's own concurrency or rate limit refused.
	StageCooldown Stage = "cooldown"
	// StageCredit is the credit gate: billing admission and usage limits
	// (§2.1 step 7).
	StageCredit Stage = "credit"
)

// Reject codes that are not billing's own.
const (
	CodeModelNotFound              = "model_not_found"
	CodeModelRoutingFailed         = "model_routing_failed"
	CodeUpstreamCooldown           = "upstream_cooldown"
	CodeConcurrencyLimit           = "concurrency_limit"
	CodeRateLimit                  = "rate_limit"
	CodeTrafficCapacityUnavailable = "traffic_capacity_unavailable"
	CodeTrafficTokenBoundRequired  = "traffic_token_bound_required"
	CodeRequestTooLarge            = "request_too_large"
	CodeAuthenticationRequired     = "authentication_required"
	// CodeUsageLimitExceeded is a usage-limit refusal from the credit gate. It
	// is a different system from money admission, and gets its own code so
	// the two are never summed by accident.
	CodeUsageLimitExceeded = "usage_limit_exceeded"
)

// rejectCodes is the fixed enum each stage can return.
var rejectCodes = func() map[Stage][]string {
	credit := []string{CodeUsageLimitExceeded}
	seen := map[string]bool{CodeUsageLimitExceeded: true}
	// Billing's refusals come from the ADR-0001 §9 table itself, so a code
	// added there is counted rather than filed as "other".
	for _, r := range billingcontract.AdmissionRefusals() {
		if !seen[r.Code] {
			seen[r.Code] = true
			credit = append(credit, r.Code)
		}
	}
	return map[Stage][]string{
		StageGuard: {
			CodeConcurrencyLimit, CodeRateLimit, CodeTrafficCapacityUnavailable,
			CodeTrafficTokenBoundRequired, CodeRequestTooLarge, CodeAuthenticationRequired,
		},
		StageModel: {CodeModelNotFound, CodeModelRoutingFailed},
		StageCooldown: {
			CodeUpstreamCooldown, CodeConcurrencyLimit, CodeRateLimit,
			CodeTrafficCapacityUnavailable, CodeTrafficTokenBoundRequired,
		},
		StageCredit: credit,
	}
}()

var rejectAllowed = func() map[Stage]map[string]bool {
	out := make(map[Stage]map[string]bool, len(rejectCodes))
	for stage, codes := range rejectCodes {
		set := make(map[string]bool, len(codes))
		for _, c := range codes {
			set[c] = true
		}
		out[stage] = set
	}
	return out
}()

// providerKinds is the provider_kind allow-list: the kinds core knows. A row
// with any other kind (the column is free text) is filed as "other".
var providerKinds = map[string]bool{}

func init() {
	for _, k := range []domainmodel.ProviderKind{
		domainmodel.ProviderJan, domainmodel.ProviderOpenAI, domainmodel.ProviderOpenRouter,
		domainmodel.ProviderAnthropic, domainmodel.ProviderGoogle, domainmodel.ProviderMistral,
		domainmodel.ProviderGroq, domainmodel.ProviderCohere, domainmodel.ProviderOllama,
		domainmodel.ProviderReplicate, domainmodel.ProviderAzureOpenAI, domainmodel.ProviderAWSBedrock,
		domainmodel.ProviderPerplexity, domainmodel.ProviderTogetherAI, domainmodel.ProviderHuggingFace,
		domainmodel.ProviderVercelAI, domainmodel.ProviderDeepInfra, domainmodel.ProviderCustom,
		domainmodel.ProviderOCR, domainmodel.ProviderJev,
	} {
		providerKinds[string(k)] = true
	}

	for _, reason := range liveStreamEndReasons {
		streamEndTotal.WithLabelValues(reason)
	}
	for stage, codes := range rejectCodes {
		for _, code := range codes {
			rejectTotal.WithLabelValues(string(stage), code)
		}
	}
	upstreamConnReused.WithLabelValues("true")
	upstreamConnReused.WithLabelValues("false")
	for client := range repeatClients {
		repeatPromptTotal.WithLabelValues(client)
	}
	for e := Endpoint(0); e < endpointCount; e++ {
		for _, path := range unknownModelPaths {
			unknownModelTotal.WithLabelValues(e.String(), path)
		}
	}
}

var (
	streamEndTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_inference_stream_end_total",
		Help: "Streamed inference responses by how they ended: complete, client_gone, upstream_error (idle_timeout and max_lifetime arrive with the stream-lifetime change).",
	}, []string{"reason"})

	rejectTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_inference_reject_total",
		Help: "Inference requests refused before an upstream answered, by stage (guard, model, cooldown, credit) and a fixed per-stage code; anything else is 'other'.",
	}, []string{"stage", "code"})

	cooldownParkSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_inference_cooldown_park_seconds",
		Help:    "How long one upstream 429 parked a capacity scope, after every clamp, by provider kind.",
		Buckets: []float64{1, 2, 5, 10, 15, 30, 45, 60, 120, 300, 600, 900},
	}, []string{"provider_kind"})

	upstreamConnReused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_upstream_conn_reused_total",
		Help: "Connections core obtained for an upstream provider request, by whether an idle pooled connection was reused.",
	}, []string{"reused"})

	repeatPromptTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_inference_repeat_prompt_total",
		Help: "Generation requests whose hashed session key and prompt id this replica saw within the last 60 s (client resends), by client (claude, codex, omp, other). Per-replica state, so it undercounts across replicas.",
	}, []string{"client"})

	unknownModelTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_inference_unknown_model_total",
		Help: "Inference requests answered 404 for a model nothing can serve, by endpoint family and by what answered: handler (the dialect handler, full admission path) or replayed (the model gate's cheap repeat answer, before the body is validated or parsed and before the user load). Every one of them is also in tokamak_inference_reject_total{stage=\"model\",code=\"model_not_found\"}.",
	}, []string{"endpoint", "path"})
)

// Unknown-model answer paths (`tokamak_inference_unknown_model_total{path}`).
const (
	// UnknownModelHandler: the dialect handler answered the 404 after the
	// full admission path (user load, body validation and parse).
	UnknownModelHandler = "handler"
	// UnknownModelReplayed: the model gate replayed the 404 it recorded for
	// the same organization, route and model.
	UnknownModelReplayed = "replayed"
)

var unknownModelPaths = []string{UnknownModelHandler, UnknownModelReplayed}

// ObserveUnknownModel counts one unknown-model 404 on endpoint, answered by
// path (UnknownModelHandler or UnknownModelReplayed; anything else is "other").
func ObserveUnknownModel(endpoint Endpoint, path string) {
	if path != UnknownModelHandler && path != UnknownModelReplayed {
		path = Other
	}
	unknownModelTotal.WithLabelValues(endpoint.String(), path).Inc()
}

// UnknownModelCount reads tokamak_inference_unknown_model_total{endpoint,path}.
func UnknownModelCount(endpoint Endpoint, path string) float64 {
	return read("tokamak_inference_unknown_model_total", map[string]string{"endpoint": endpoint.String(), "path": path}).counter
}

// PrometheusCollectors returns every collector this package owns, for the
// runtime to register on its explicit per-process registry.
func PrometheusCollectors() []prometheus.Collector {
	out := append([]prometheus.Collector{streamEndTotal, rejectTotal, cooldownParkSeconds, upstreamConnReused, repeatPromptTotal, unknownModelTotal},
		stageCollectors()...)
	out = append(out, modelRouterCollectors()...)
	return append(out, priceSourceCollectors()...)
}

// StreamEndReason folds a producer's reason onto the enum.
func StreamEndReason(reason string) string {
	if streamEndReasons[reason] {
		return reason
	}
	return Other
}

// ObserveStreamEnd counts one streamed response ending for reason.
func ObserveStreamEnd(reason string) {
	streamEndTotal.WithLabelValues(StreamEndReason(reason)).Inc()
}

// RejectCode folds a code onto the stage's enum. An unknown stage is itself
// refused as "other", so a typo cannot mint a new stage series.
func RejectCode(stage Stage, code string) (Stage, string) {
	allowed, ok := rejectAllowed[stage]
	if !ok {
		return Stage(Other), Other
	}
	if allowed[code] {
		return stage, code
	}
	return stage, Other
}

// ObserveReject counts one request refused at stage with code.
func ObserveReject(stage Stage, code string) {
	s, c := RejectCode(stage, code)
	rejectTotal.WithLabelValues(string(s), c).Inc()
}

// ProviderKindLabel folds a provider row's kind onto the allow-list.
func ProviderKindLabel(kind string) string {
	if providerKinds[kind] {
		return kind
	}
	return Other
}

// ObserveCooldownPark records how long one upstream 429 parked a scope. d is
// the duration actually stored, after every clamp.
func ObserveCooldownPark(providerKind string, d time.Duration) {
	if d <= 0 {
		return
	}
	cooldownParkSeconds.WithLabelValues(ProviderKindLabel(providerKind)).Observe(d.Seconds())
}

// ObserveUpstreamConn counts one connection obtained for an upstream request.
func ObserveUpstreamConn(reused bool) {
	label := "false"
	if reused {
		label = "true"
	}
	upstreamConnReused.WithLabelValues(label).Inc()
}

// RepeatClient folds a client label onto the repeat counter's allow-list.
func RepeatClient(client string) string {
	if repeatClients[client] {
		return client
	}
	return Other
}

// ObserveRepeatPrompt counts one repeated prompt from client.
func ObserveRepeatPrompt(client string) {
	repeatPromptTotal.WithLabelValues(RepeatClient(client)).Inc()
}

// The readers below exist for tests in other packages, which need a delta on
// one series without a module requirement on prometheus/testutil. They gather
// through a throwaway registry, so reading never creates a series.

// StreamEndCount reads tokamak_inference_stream_end_total{reason}.
func StreamEndCount(reason string) float64 {
	return read("tokamak_inference_stream_end_total", map[string]string{"reason": StreamEndReason(reason)}).counter
}

// RejectCount reads tokamak_inference_reject_total{stage,code}.
func RejectCount(stage Stage, code string) float64 {
	s, c := RejectCode(stage, code)
	return read("tokamak_inference_reject_total", map[string]string{"stage": string(s), "code": c}).counter
}

// UpstreamConnCount reads tokamak_upstream_conn_reused_total{reused}.
func UpstreamConnCount(reused bool) float64 {
	label := "false"
	if reused {
		label = "true"
	}
	return read("tokamak_upstream_conn_reused_total", map[string]string{"reused": label}).counter
}

// RepeatPromptCount reads tokamak_inference_repeat_prompt_total{client}.
func RepeatPromptCount(client string) float64 {
	return read("tokamak_inference_repeat_prompt_total", map[string]string{"client": RepeatClient(client)}).counter
}

// CooldownPark reads the sample count and sum of
// tokamak_inference_cooldown_park_seconds{provider_kind}.
func CooldownPark(providerKind string) (count uint64, sumSeconds float64) {
	v := read("tokamak_inference_cooldown_park_seconds", map[string]string{"provider_kind": ProviderKindLabel(providerKind)})
	return v.samples, v.sum
}

type sample struct {
	counter float64
	samples uint64
	sum     float64
}

func read(name string, labels map[string]string) sample {
	reg := prometheus.NewRegistry()
	for _, c := range PrometheusCollectors() {
		if err := reg.Register(c); err != nil {
			return sample{}
		}
	}
	families, err := reg.Gather()
	if err != nil {
		return sample{}
	}
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			// A label the child does not carry reads as "", the way
			// Prometheus stores an empty label value.
			have := make(map[string]string, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			match := true
			for name, value := range labels {
				if have[name] != value {
					match = false
				}
			}
			for name := range have {
				if _, ok := labels[name]; !ok {
					match = false
				}
			}
			if match {
				return sample{
					counter: m.GetCounter().GetValue(),
					samples: m.GetHistogram().GetSampleCount(),
					sum:     m.GetHistogram().GetSampleSum(),
				}
			}
		}
	}
	return sample{}
}
