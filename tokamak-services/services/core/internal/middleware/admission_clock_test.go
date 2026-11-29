package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/inferencemetrics"
)

func admissionEngine(handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(InferenceAdmissionClock())
	v1 := r.Group("/v1")
	v1.Use(AdmissionIdentityMark())
	for _, p := range []string{"/chat/completions", "/messages", "/models"} {
		v1.POST(p, handler)
	}
	v1.GET("/messages", handler)
	return r
}

// Only generation requests carry the clock; the stage helpers record nothing
// for any other route, and identity and total are observed once per request.
func TestAdmissionClockScopesAndOnce(t *testing.T) {
	var timed bool
	r := admissionEngine(func(c *gin.Context) {
		timed = AdmissionTimed(c)
		ObserveAdmissionStage(c, inferencemetrics.AdmissionUsageLimitReserve, inferencemetrics.OutcomeOK, time.Now())
		ObserveAdmissionDispatch(c)
		ObserveAdmissionDispatch(c) // a fallback's second dispatch does not count
		c.Status(http.StatusNoContent)
	})
	cases := []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/v1/chat/completions", true},
		{http.MethodPost, "/v1/messages", true},
		{http.MethodGet, "/v1/messages", false},
		{http.MethodPost, "/v1/models", false},
	}
	for _, tc := range cases {
		identity := inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionIdentity, inferencemetrics.OutcomeOK)
		total := inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionTotal, inferencemetrics.OutcomeOK)
		reserve := inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionUsageLimitReserve, inferencemetrics.OutcomeOK)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		var wantDelta uint64
		if tc.want {
			wantDelta = 1
		}
		if timed != tc.want {
			t.Fatalf("%s %s: timed = %v", tc.method, tc.path, timed)
		}
		for name, got := range map[string]uint64{
			"identity": inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionIdentity, inferencemetrics.OutcomeOK) - identity,
			"total":    inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionTotal, inferencemetrics.OutcomeOK) - total,
			"reserve":  inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionUsageLimitReserve, inferencemetrics.OutcomeOK) - reserve,
		} {
			if got != wantDelta {
				t.Fatalf("%s %s: %s delta = %d, want %d", tc.method, tc.path, name, got, wantDelta)
			}
		}
	}
	// Nil-safe for handler unit tests that build no gin context.
	ObserveAdmissionStage(nil, inferencemetrics.AdmissionUserLoad, inferencemetrics.OutcomeOK, time.Now())
	ObserveAdmissionDispatch(nil)
}

// A request handed to the tokamak/auto router records its model_resolution and
// total under route_kind=auto; a direct request under direct; stages that do
// not split by route are unaffected by the mark.
func TestAdmissionRouteKindLabelsResolutionAndTotal(t *testing.T) {
	for _, auto := range []bool{true, false} {
		kind, other := inferencemetrics.RouteDirect, inferencemetrics.RouteAuto
		if auto {
			kind, other = other, kind
		}
		r := admissionEngine(func(c *gin.Context) {
			start := time.Now()
			if auto {
				MarkAdmissionAutoRoute(c)
			}
			ObserveAdmissionStage(c, inferencemetrics.AdmissionModelResolution, inferencemetrics.OutcomeOK, start)
			ObserveAdmissionStage(c, inferencemetrics.AdmissionTrafficAcquire, inferencemetrics.OutcomeOK, start)
			ObserveAdmissionDispatch(c)
			c.Status(http.StatusNoContent)
		})
		read := func(stage inferencemetrics.AdmissionStage, k inferencemetrics.RouteKind) uint64 {
			return inferencemetrics.AdmissionStageRouteSamples(stage, k, inferencemetrics.OutcomeOK)
		}
		res, total, resOther, totalOther := read(inferencemetrics.AdmissionModelResolution, kind), read(inferencemetrics.AdmissionTotal, kind),
			read(inferencemetrics.AdmissionModelResolution, other), read(inferencemetrics.AdmissionTotal, other)
		acquire := inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionTrafficAcquire, inferencemetrics.OutcomeOK)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		if read(inferencemetrics.AdmissionModelResolution, kind)-res != 1 || read(inferencemetrics.AdmissionTotal, kind)-total != 1 {
			t.Fatalf("auto=%v: model_resolution/total not recorded under %s", auto, kind)
		}
		if read(inferencemetrics.AdmissionModelResolution, other) != resOther || read(inferencemetrics.AdmissionTotal, other) != totalOther {
			t.Fatalf("auto=%v: %s children moved", auto, other)
		}
		if inferencemetrics.AdmissionStageSamples(inferencemetrics.AdmissionTrafficAcquire, inferencemetrics.OutcomeOK)-acquire != 1 {
			t.Fatalf("auto=%v: traffic_acquire not recorded once", auto)
		}
	}
	MarkAdmissionAutoRoute(nil) // nil-safe
}

func benchContext(path string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	if path == "/v1/chat/completions" {
		c.Set(admissionClockKey, &admissionClock{start: time.Now()})
	}
	return c
}

// One stage observation as the handlers make it: time.Now at the seam plus the
// helper, on an inference request and on a request without the clock.
func BenchmarkObserveAdmissionStage(b *testing.B) {
	for _, tc := range []struct{ name, path string }{{"inference", "/v1/chat/completions"}, {"other_route", "/v1/models"}} {
		c := benchContext(tc.path)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				start := time.Now()
				ObserveAdmissionStage(c, inferencemetrics.AdmissionTrafficAcquire, inferencemetrics.OutcomeOK, start)
			}
		})
	}
}

// The clock middleware itself, on a generation route and on any other.
func BenchmarkInferenceAdmissionClock(b *testing.B) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ name, path string }{{"inference", "/v1/chat/completions"}, {"other_route", "/v1/models"}} {
		r := gin.New()
		r.Use(InferenceAdmissionClock(), AdmissionIdentityMark())
		r.POST(tc.path, func(c *gin.Context) { ObserveAdmissionDispatch(c) })
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			w := httptest.NewRecorder()
			for b.Loop() {
				r.ServeHTTP(w, req)
			}
		})
	}
}

// Baseline for BenchmarkInferenceAdmissionClock: the same engine without the
// two admission middlewares.
func BenchmarkInferenceAdmissionClockBaseline(b *testing.B) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/chat/completions", func(c *gin.Context) {})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	b.ReportAllocs()
	w := httptest.NewRecorder()
	for b.Loop() {
		r.ServeHTTP(w, req)
	}
}
