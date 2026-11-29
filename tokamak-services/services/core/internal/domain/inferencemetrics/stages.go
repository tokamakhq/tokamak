package inferencemetrics

import (
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Request-stage latency: where an inference request
// spends its time between core's handler entry and the upstream dispatch, and
// how long the upstream then takes to answer.
//
// CARDINALITY: stage, outcome, endpoint family and stream are code-owned
// enums. Nothing derived from a tenant, user, key, session, model or request
// can reach a label: AdmissionStage, Outcome and Endpoint are small integers
// whose String forms are fixed, and EndpointFamily folds any path it does not
// recognise onto "other".
//
// HOT PATH: every series an accepted request touches is resolved once at init
// into a fixed array, so an observation is an array index and one atomic
// histogram update, with no label hashing and no allocation.

// AdmissionStage is one timed step between handler entry and upstream dispatch.
type AdmissionStage uint8

const (
	// AdmissionIdentity is core's inbound identity chain: delegation-JWT
	// acceptance, the auth middleware, the authorized-request population and
	// the internal/invited email check — from the admission clock to the /v1
	// group's first middleware.
	AdmissionIdentity AdmissionStage = iota
	// AdmissionUserLoad is the app-user load (the users row, self-heal
	// provisioning when it is missing, and the RBAC snapshot attach).
	AdmissionUserLoad
	// AdmissionModelGate is the pre-traffic-guard model gate (handlers/modelgate),
	// which resolves the model once and memoizes it.
	AdmissionModelGate
	// AdmissionModelResolution is the dialect handler's own resolution:
	// `tokamak/auto` routing and provider-model selection (usually a memo hit).
	AdmissionModelResolution
	// AdmissionTrafficAcquire is traffic-guard's organization/user/team/key
	// capacity transaction.
	AdmissionTrafficAcquire
	// AdmissionBYOKRoute is the organization-key (bring your own key) lookup.
	AdmissionBYOKRoute
	// AdmissionPoolCredential is the Claude Pool credential selection.
	AdmissionPoolCredential
	// AdmissionGuardrailInput is the guardrail request (input) screen.
	AdmissionGuardrailInput
	// AdmissionProviderCapacity is the provider capacity acquire (cooldowns,
	// the provider's own concurrency and rate scopes).
	AdmissionProviderCapacity
	// AdmissionUsageLimitReserve is the usage-limit reservation on the path
	// billing does not authorize (billing off, the org not enrolled, an org key).
	AdmissionUsageLimitReserve
	// AdmissionCreditAuthorize is billing admission through the coordinator.
	// With billing enabled the usage-limit reservation is taken inside the
	// same transaction, so it is part of this stage, not of usage_limit_reserve.
	AdmissionCreditAuthorize
	// AdmissionBillingDispatch is the credit gate's pre-dispatch saga step
	// (marking the attempt dispatched) before the upstream request is issued.
	AdmissionBillingDispatch
	// AdmissionTotal is handler entry (the admission clock) to the upstream
	// dispatch. Observed only for requests that reached the upstream.
	AdmissionTotal

	admissionStageCount
)

var admissionStageNames = [admissionStageCount]string{ //nolint:gosec // G101: metric stage labels, not credentials
	AdmissionIdentity:          "identity",
	AdmissionUserLoad:          "user_load",
	AdmissionModelGate:         "model_gate",
	AdmissionModelResolution:   "model_resolution",
	AdmissionTrafficAcquire:    "traffic_acquire",
	AdmissionBYOKRoute:         "byok_route",
	AdmissionPoolCredential:    "pool_credential",
	AdmissionGuardrailInput:    "guardrail_input",
	AdmissionProviderCapacity:  "provider_capacity",
	AdmissionUsageLimitReserve: "usage_limit_reserve",
	AdmissionCreditAuthorize:   "credit_authorize",
	AdmissionBillingDispatch:   "billing_dispatch",
	AdmissionTotal:             "total",
}

// String is the stage's label value; an out-of-range stage is "other".
func (s AdmissionStage) String() string {
	if s < admissionStageCount {
		return admissionStageNames[s]
	}
	return Other
}

// RouteKind is whether a request named `tokamak/auto` (and so may have waited
// for the classifier) or a model directly. It labels only the stages the
// router's latency lands in — model_resolution and total — so the auto tail is
// visible on its own; every other stage carries an empty route_kind, which
// Prometheus stores as no label at all, so those series are unchanged.
type RouteKind uint8

const (
	// RouteDirect: the request named a model (or the router was not consulted).
	RouteDirect RouteKind = iota
	// RouteAuto: the request named `tokamak/auto` and was handed to the router
	// (whether or not the organization has the router enabled).
	RouteAuto

	routeKindCount
)

var routeKindNames = [routeKindCount]string{RouteDirect: "direct", RouteAuto: "auto"}

// String is the route kind's label value; an out-of-range kind is "direct".
func (k RouteKind) String() string {
	if k < routeKindCount {
		return routeKindNames[k]
	}
	return routeKindNames[RouteDirect]
}

// SplitsByRoute reports whether stage carries a non-empty route_kind.
func (s AdmissionStage) SplitsByRoute() bool {
	return s == AdmissionModelResolution || s == AdmissionTotal
}

// routeLabel is stage's route_kind value for kind: the kind on a split stage,
// "" elsewhere.
func routeLabel(stage AdmissionStage, kind RouteKind) string {
	if !stage.SplitsByRoute() {
		return ""
	}
	return kind.String()
}

func routeIndex(kind RouteKind) RouteKind {
	if kind < routeKindCount {
		return kind
	}
	return RouteDirect
}

// Outcome is how a timed stage ended.
type Outcome uint8

const (
	// OutcomeOK: the stage let the request continue.
	OutcomeOK Outcome = iota
	// OutcomeRejected: the stage refused the request on its merits (a limit,
	// a block, an unknown model, a credit refusal) — a customer-visible answer.
	OutcomeRejected
	// OutcomeError: the stage failed for an infrastructure reason.
	OutcomeError

	outcomeCount
)

var outcomeNames = [outcomeCount]string{OutcomeOK: "ok", OutcomeRejected: "rejected", OutcomeError: "error"}

// String is the outcome's label value; an out-of-range outcome is "other".
func (o Outcome) String() string {
	if o < outcomeCount {
		return outcomeNames[o]
	}
	return Other
}

// Endpoint is an inference endpoint family.
type Endpoint uint8

const (
	EndpointOther Endpoint = iota
	EndpointChat
	EndpointMessages
	EndpointResponses
	EndpointImages
	EndpointSystemOne

	endpointCount
)

var endpointNames = [endpointCount]string{
	EndpointOther:     Other,
	EndpointChat:      "chat",
	EndpointMessages:  "messages",
	EndpointResponses: "responses",
	EndpointImages:    "images",
	EndpointSystemOne: "systemone",
}

// String is the family's label value.
func (e Endpoint) String() string {
	if e < endpointCount {
		return endpointNames[e]
	}
	return Other
}

// EndpointFamily folds an inference path onto its family. It accepts either
// the public route ("/v1/chat/completions") or the upstream suffix a forward
// appends to the provider endpoint ("/chat/completions", "/messages",
// "/responses/compact"). Anything else is EndpointOther. It does not allocate.
func EndpointFamily(path string) Endpoint {
	p := strings.TrimPrefix(path, "/v1")
	switch {
	case p == "/chat/completions":
		return EndpointChat
	case p == "/messages" || strings.HasPrefix(p, "/messages/"):
		return EndpointMessages
	case p == "/responses" || strings.HasPrefix(p, "/responses/"):
		return EndpointResponses
	case strings.HasPrefix(p, "/images/"):
		return EndpointImages
	case p == "/systemone":
		return EndpointSystemOne
	}
	return EndpointOther
}

// Buckets. Admission stages are mostly sub-millisecond cache hits with a tail
// of database and billing round trips; the upstream series are network and
// model latency.
var (
	admissionBuckets     = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}
	upstreamWaitBuckets  = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120}
	upstreamFirstBuckets = []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
)

var (
	admissionStageSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_inference_admission_stage_seconds",
		Help:    "Time an inference request spent in each admission stage between core's handler entry and the upstream dispatch, by stage and outcome (ok, rejected, error). stage=total is handler entry to dispatch, for dispatched requests only. route_kind (auto, direct) is set on model_resolution and total only: auto is a request that named tokamak/auto, whose model_resolution includes the classifier.",
		Buckets: admissionBuckets,
	}, []string{"stage", "outcome", "route_kind"})

	upstreamHeadersSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_inference_upstream_headers_seconds",
		Help:    "Upstream dispatch to the response headers of the attempt whose answer was relayed (capacity re-acquires and credential rotations included), by endpoint family and stream.",
		Buckets: upstreamWaitBuckets,
	}, []string{"endpoint", "stream"})

	upstreamFirstByteSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_inference_upstream_first_byte_seconds",
		Help:    "Upstream response headers to the first response byte relayed to the client, by endpoint family and stream.",
		Buckets: upstreamFirstBuckets,
	}, []string{"endpoint", "stream"})

	upstreamFirstContentSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_inference_upstream_first_content_seconds",
		Help:    "Upstream dispatch to the first server-sent event carrying generated content (a text, reasoning or tool-call delta), for successful event-stream answers, by endpoint family and stream.",
		Buckets: upstreamWaitBuckets,
	}, []string{"endpoint", "stream"})
)

// Pre-resolved children. The ok outcome of every stage (of both route kinds on
// the stages that split by route) and every endpoint/stream pair are created
// at init, so they exist at zero before the
// first request and observing them never hashes a label. Rejected and error
// outcomes are resolved on first use: they are off the success path, and
// pre-creating them would triple the stage series for combinations that
// mostly never occur.
var (
	admissionOK      [admissionStageCount][routeKindCount]prometheus.Observer
	upstreamHeaders  [endpointCount][2]prometheus.Observer
	upstreamFirst    [endpointCount][2]prometheus.Observer
	upstreamContent  [endpointCount][2]prometheus.Observer
	streamLabelValue = [2]string{"false", "true"}
)

func init() {
	for s := AdmissionStage(0); s < admissionStageCount; s++ {
		for k := RouteKind(0); k < routeKindCount; k++ {
			admissionOK[s][k] = admissionStageSeconds.WithLabelValues(s.String(), OutcomeOK.String(), routeLabel(s, k))
		}
	}
	for e := Endpoint(0); e < endpointCount; e++ {
		for i, stream := range streamLabelValue {
			upstreamHeaders[e][i] = upstreamHeadersSeconds.WithLabelValues(e.String(), stream)
			upstreamFirst[e][i] = upstreamFirstByteSeconds.WithLabelValues(e.String(), stream)
			upstreamContent[e][i] = upstreamFirstContentSeconds.WithLabelValues(e.String(), stream)
		}
	}
}

// stageCollectors are this file's collectors, appended to PrometheusCollectors.
func stageCollectors() []prometheus.Collector {
	return []prometheus.Collector{admissionStageSeconds, upstreamHeadersSeconds, upstreamFirstByteSeconds, upstreamFirstContentSeconds}
}

// ObserveAdmissionStage records d against stage with outcome for a direct
// request. Out-of-range values fold to "other" rather than minting a series.
func ObserveAdmissionStage(stage AdmissionStage, outcome Outcome, d time.Duration) {
	ObserveAdmissionStageRoute(stage, RouteDirect, outcome, d)
}

// ObserveAdmissionStageRoute records d against stage with outcome; kind
// labels model_resolution and total and is ignored on every other stage.
func ObserveAdmissionStageRoute(stage AdmissionStage, kind RouteKind, outcome Outcome, d time.Duration) {
	if d < 0 {
		d = 0
	}
	kind = routeIndex(kind)
	if stage < admissionStageCount && outcome == OutcomeOK {
		admissionOK[stage][kind].Observe(d.Seconds())
		return
	}
	admissionStageSeconds.WithLabelValues(stage.String(), outcome.String(), routeLabel(stage, kind)).Observe(d.Seconds())
}

// ObserveAdmissionSince is ObserveAdmissionStage(stage, outcome, time.Since(start)).
func ObserveAdmissionSince(stage AdmissionStage, outcome Outcome, start time.Time) {
	ObserveAdmissionStage(stage, outcome, time.Since(start))
}

// ObserveAdmissionRouteSince is ObserveAdmissionStageRoute(stage, kind,
// outcome, time.Since(start)).
func ObserveAdmissionRouteSince(stage AdmissionStage, kind RouteKind, outcome Outcome, start time.Time) {
	ObserveAdmissionStageRoute(stage, kind, outcome, time.Since(start))
}

func streamIndex(stream bool) int {
	if stream {
		return 1
	}
	return 0
}

func endpointIndex(e Endpoint) Endpoint {
	if e < endpointCount {
		return e
	}
	return EndpointOther
}

// ObserveUpstreamHeaders records dispatch → response headers.
func ObserveUpstreamHeaders(e Endpoint, stream bool, d time.Duration) {
	if d < 0 {
		return
	}
	upstreamHeaders[endpointIndex(e)][streamIndex(stream)].Observe(d.Seconds())
}

// ObserveUpstreamFirstByte records response headers → first byte relayed.
func ObserveUpstreamFirstByte(e Endpoint, stream bool, d time.Duration) {
	if d < 0 {
		return
	}
	upstreamFirst[endpointIndex(e)][streamIndex(stream)].Observe(d.Seconds())
}

// ObserveUpstreamFirstContent records dispatch → first content event.
func ObserveUpstreamFirstContent(e Endpoint, stream bool, d time.Duration) {
	if d < 0 {
		return
	}
	upstreamContent[endpointIndex(e)][streamIndex(stream)].Observe(d.Seconds())
}

// AdmissionStageSamples reads the sample count of
// tokamak_inference_admission_stage_seconds{stage,outcome}, summed over
// route_kind, for tests in other packages.
func AdmissionStageSamples(stage AdmissionStage, outcome Outcome) uint64 {
	if !stage.SplitsByRoute() {
		return AdmissionStageRouteSamples(stage, RouteDirect, outcome)
	}
	var n uint64
	for k := RouteKind(0); k < routeKindCount; k++ {
		n += AdmissionStageRouteSamples(stage, k, outcome)
	}
	return n
}

// AdmissionStageRouteSamples reads the sample count of one
// tokamak_inference_admission_stage_seconds{stage,outcome,route_kind} child.
func AdmissionStageRouteSamples(stage AdmissionStage, kind RouteKind, outcome Outcome) uint64 {
	return read("tokamak_inference_admission_stage_seconds", map[string]string{
		"stage": stage.String(), "outcome": outcome.String(), "route_kind": routeLabel(stage, routeIndex(kind)),
	}).samples
}

// UpstreamSamples reads the sample counts of the three upstream timing
// histograms for one endpoint family and stream value, for tests.
func UpstreamSamples(e Endpoint, stream bool) (headers, firstByte, firstContent uint64) {
	labels := map[string]string{"endpoint": endpointIndex(e).String(), "stream": streamLabelValue[streamIndex(stream)]}
	return read("tokamak_inference_upstream_headers_seconds", labels).samples,
		read("tokamak_inference_upstream_first_byte_seconds", labels).samples,
		read("tokamak_inference_upstream_first_content_seconds", labels).samples
}
