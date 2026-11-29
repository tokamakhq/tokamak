package inferencemetrics

import "github.com/prometheus/client_golang/prometheus"

// `tokamak/auto` routing (domain/modelrouter): how live auto-routed
// requests got their classification, and how often they took the fallback
// tier. Both label sets are fixed enums; anything else is "other".

// Classification results (`tokamak_model_router_classifications_total{result}`).
const (
	// ClassificationCacheHit: an earlier classification of the same turns.
	ClassificationCacheHit = "cache_hit"
	// ClassificationCoalesced: waited for an identical concurrent call.
	ClassificationCoalesced = "coalesced"
	// ClassificationCalled: a classifier call that returned a usable tier.
	ClassificationCalled = "called"
	// ClassificationTimeout: a classifier call that gave no answer within the
	// policy's budget.
	ClassificationTimeout = "timeout"
	// ClassificationFailed: a classifier call that failed otherwise (an error,
	// an answer that is no tier) or no classifier at all.
	ClassificationFailed = "failed"
	// ClassificationBackoff: not called, the classifier is backing off after a
	// recent failure.
	ClassificationBackoff = "backoff"
	// ClassificationSkipped: not called, a count_tokens request with no earlier
	// classification of its turns.
	ClassificationSkipped = "skipped"
)

// Router decision reasons (`tokamak_model_router_decisions_total{reason}`):
// domain/modelrouter's Reason values, plus RouterDecisionUnroutable.
const (
	RouterDecisionClassified          = "classified"
	RouterDecisionLowConfidence       = "low_confidence_escalated"
	RouterDecisionClassifierFailed    = "classifier_failed"
	RouterDecisionNoRequestText       = "no_request_text"
	RouterDecisionClassifierSkipped   = "classifier_skipped"
	RouterDecisionContinuation        = "continuation"
	RouterDecisionCorrectionEscalated = "correction_escalated"
	// RouterDecisionUnroutable: no candidate could serve the request.
	RouterDecisionUnroutable = "unroutable"
)

var (
	classificationResults = []string{
		ClassificationCacheHit, ClassificationCoalesced, ClassificationCalled, ClassificationTimeout,
		ClassificationFailed, ClassificationBackoff, ClassificationSkipped,
	}
	routerDecisionReasons = []string{
		RouterDecisionClassified, RouterDecisionLowConfidence, RouterDecisionClassifierFailed,
		RouterDecisionNoRequestText, RouterDecisionClassifierSkipped, RouterDecisionContinuation,
		RouterDecisionCorrectionEscalated, RouterDecisionUnroutable,
	}
	classificationAllowed  = allowSet(classificationResults)
	routerDecisionsAllowed = allowSet(routerDecisionReasons)
)

var (
	modelRouterClassifications = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_model_router_classifications_total",
		Help: "How live tokamak/auto requests that needed a classification got it: cache_hit, coalesced (waited for an identical concurrent call), called, or not — timeout, failed, backoff, skipped (count_tokens). Every result but cache_hit, coalesced and called routes to the policy's fallback tier.",
	}, []string{"result"})

	modelRouterDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_model_router_decisions_total",
		Help: "Live tokamak/auto routing decisions by reason. classifier_failed, classifier_skipped and no_request_text are the fallback tier; unroutable is a request no candidate could serve.",
	}, []string{"reason"})
)

func init() {
	for _, r := range classificationResults {
		modelRouterClassifications.WithLabelValues(r)
	}
	for _, r := range routerDecisionReasons {
		modelRouterDecisions.WithLabelValues(r)
	}
}

func allowSet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[v] = true
	}
	return out
}

func modelRouterCollectors() []prometheus.Collector {
	return []prometheus.Collector{modelRouterClassifications, modelRouterDecisions}
}

// ObserveModelRouterClassification counts one classification result.
func ObserveModelRouterClassification(result string) {
	if !classificationAllowed[result] {
		result = Other
	}
	modelRouterClassifications.WithLabelValues(result).Inc()
}

// ObserveModelRouterDecision counts one live routing decision by reason.
func ObserveModelRouterDecision(reason string) {
	if !routerDecisionsAllowed[reason] {
		reason = Other
	}
	modelRouterDecisions.WithLabelValues(reason).Inc()
}

// ModelRouterClassifications reads the classification counter, for tests.
func ModelRouterClassifications(result string) float64 {
	return read("tokamak_model_router_classifications_total", map[string]string{"result": result}).counter
}

// ModelRouterDecisions reads the decision counter, for tests.
func ModelRouterDecisions(reason string) float64 {
	return read("tokamak_model_router_decisions_total", map[string]string{"reason": reason}).counter
}
