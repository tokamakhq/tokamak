package passthrough

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/trafficlimit"
	middlewares "tokamak/core/internal/middleware"
)

func TestModelResolutionOutcome(t *testing.T) {
	notFound := platformerrors.NewError(context.Background(), platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound,
		"model not found", nil, "4f1d2c3b-5a6e-4f7a-8b9c-0d1e2f3a4b5c")
	for _, tc := range []struct {
		name     string
		err      error
		routable bool
		want     inferencemetrics.Outcome
	}{
		{"served", nil, true, inferencemetrics.OutcomeOK},
		{"nil but unroutable", nil, false, inferencemetrics.OutcomeRejected},
		{"unknown model", notFound, false, inferencemetrics.OutcomeRejected},
		{"resolver failure", errors.New("alias table unreachable"), false, inferencemetrics.OutcomeError},
	} {
		if got := ModelResolutionOutcome(tc.err, tc.routable); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

// forwardTimed runs Forward behind the admission clock, the way the /v1
// engine does, and returns the stage sample deltas it produced.
func forwardTimed(t *testing.T, fwd Forwarder) map[string]uint64 {
	t.Helper()
	type key struct {
		stage   inferencemetrics.AdmissionStage
		outcome inferencemetrics.Outcome
	}
	watched := map[string]key{
		"guardrail_input/ok":         {inferencemetrics.AdmissionGuardrailInput, inferencemetrics.OutcomeOK},
		"provider_capacity/ok":       {inferencemetrics.AdmissionProviderCapacity, inferencemetrics.OutcomeOK},
		"provider_capacity/rejected": {inferencemetrics.AdmissionProviderCapacity, inferencemetrics.OutcomeRejected},
		"total/ok":                   {inferencemetrics.AdmissionTotal, inferencemetrics.OutcomeOK},
		"billing_dispatch/ok":        {inferencemetrics.AdmissionBillingDispatch, inferencemetrics.OutcomeOK},
	}
	before := map[string]uint64{}
	for name, k := range watched {
		before[name] = inferencemetrics.AdmissionStageSamples(k.stage, k.outcome)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middlewares.InferenceAdmissionClock())
	r.POST("/v1/messages", func(c *gin.Context) {
		middlewares.CaptureRawBody(c)
		if _, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{}); err != nil {
			t.Errorf("forward: %v", err)
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(httptest.NewRecorder(), req)
	out := map[string]uint64{}
	for name, k := range watched {
		out[name] = inferencemetrics.AdmissionStageSamples(k.stage, k.outcome) - before[name]
	}
	return out
}

// A forward that reaches the upstream closes guardrail_input and total once;
// with no gate wired there is no billing_dispatch step to time. A capacity
// refusal is timed as rejected and never reaches total.
func TestForwardObservesAdmissionStages(t *testing.T) {
	got := forwardTimed(t, &fakeForwarder{status: http.StatusOK})
	if got["guardrail_input/ok"] != 1 || got["total/ok"] != 1 || got["billing_dispatch/ok"] != 0 {
		t.Fatalf("dispatched forward deltas: %v", got)
	}
	got = forwardTimed(t, &refusingForwarder{err: &trafficlimit.Refusal{Code: "upstream_cooldown", RetryAfter: 5}})
	if got["provider_capacity/rejected"] != 1 || got["provider_capacity/ok"] != 0 || got["total/ok"] != 0 {
		t.Fatalf("refused forward deltas: %v", got)
	}
}
