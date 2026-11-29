package passthrough

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/handlers/trafficguard"
)

// A request the model gate let skip traffic-guard must never reach an
// upstream. If the gate and a handler ever disagree about the model, the
// forward fails closed with the guard's 503 instead of serving it.
func TestForward_RefusesARequestExemptedAsAnUnknownModel(t *testing.T) {
	c, rec := newCtx(`{"model":"ghost","messages":[]}`, true)
	trafficguard.ExemptUnknownModel(c)
	fwd := &fakeForwarder{status: http.StatusOK}
	before := inferencemetrics.RejectCount(inferencemetrics.StageGuard, inferencemetrics.CodeTrafficCapacityUnavailable)

	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})

	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if fwd.called {
		t.Fatal("an exempted request reached the upstream")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
	var body map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] != "traffic_capacity_unavailable" {
		t.Fatalf("body %s", rec.Body.String())
	}
	if inferencemetrics.RejectCount(inferencemetrics.StageGuard, inferencemetrics.CodeTrafficCapacityUnavailable) != before+1 {
		t.Fatal("refusal not counted at the guard stage")
	}
}
