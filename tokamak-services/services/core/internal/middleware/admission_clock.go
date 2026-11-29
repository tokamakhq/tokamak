package middlewares

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/inferencemetrics"
)

// admissionClockKey holds the per-request admission clock of an inference
// request (tokamak_inference_admission_stage_seconds).
const admissionClockKey = "tokamak.inference.admission_clock"

// admissionClock is when core's handler chain first saw an inference request.
// One per generation request, nil (absent) for everything else, so a stage
// helper called on any other route is a single map miss.
type admissionClock struct {
	start          time.Time
	identityMarked bool
	dispatched     bool
	// route is RouteAuto once the request was handed to the `tokamak/auto`
	// router; it labels model_resolution and total.
	route inferencemetrics.RouteKind
}

// isInferenceGeneration is the generation route set traffic-guard protects
// (trafficguard.IsGeneration, which this package cannot import).
func isInferenceGeneration(method, fullPath string) bool {
	if method != http.MethodPost {
		return false
	}
	switch fullPath {
	case "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/images/edits", "/v1/systemone":
		return true
	}
	return false
}

// InferenceAdmissionClock starts the admission clock for a generation request.
// Mount it as early as possible on the engine that serves /v1: everything from
// here to the upstream dispatch is "admission" (stage=total).
func InferenceAdmissionClock() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isInferenceGeneration(c.Request.Method, c.FullPath()) {
			c.Set(admissionClockKey, &admissionClock{start: time.Now()})
		}
		c.Next()
	}
}

func clockOf(c *gin.Context) *admissionClock {
	if c == nil {
		return nil
	}
	v, ok := c.Get(admissionClockKey)
	if !ok {
		return nil
	}
	clock, _ := v.(*admissionClock)
	return clock
}

// AdmissionTimed reports whether c is an inference request whose admission
// stages are timed. Callers use it to skip even the time.Now of a stage on
// every other route.
func AdmissionTimed(c *gin.Context) bool { return clockOf(c) != nil }

// ObserveAdmissionStage records one stage of a timed inference request,
// measured from start. A request without the clock records nothing.
func ObserveAdmissionStage(c *gin.Context, stage inferencemetrics.AdmissionStage, outcome inferencemetrics.Outcome, start time.Time) {
	clock := clockOf(c)
	if clock == nil {
		return
	}
	inferencemetrics.ObserveAdmissionRouteSince(stage, clock.route, outcome, start)
}

// MarkAdmissionAutoRoute records that a timed inference request named
// `tokamak/auto`, so its model_resolution and total carry route_kind=auto.
// Call it before those stages are observed.
func MarkAdmissionAutoRoute(c *gin.Context) {
	if clock := clockOf(c); clock != nil {
		clock.route = inferencemetrics.RouteAuto
	}
}

// AdmissionIdentityMark closes the identity stage: clock start to here. Mount
// it as the first middleware of the /v1 group, after the auth chain.
func AdmissionIdentityMark() gin.HandlerFunc {
	return func(c *gin.Context) {
		if clock := clockOf(c); clock != nil && !clock.identityMarked {
			clock.identityMarked = true
			inferencemetrics.ObserveAdmissionSince(inferencemetrics.AdmissionIdentity, inferencemetrics.OutcomeOK, clock.start)
		}
		c.Next()
	}
}

// ObserveAdmissionDispatch closes stage=total for a request that is about to
// be sent upstream. Only the first call per request counts, so a BYOK
// forward that falls back to the platform path is one admission, measured to
// its first dispatch.
func ObserveAdmissionDispatch(c *gin.Context) {
	clock := clockOf(c)
	if clock == nil || clock.dispatched {
		return
	}
	clock.dispatched = true
	inferencemetrics.ObserveAdmissionRouteSince(inferencemetrics.AdmissionTotal, clock.route, inferencemetrics.OutcomeOK, clock.start)
}
