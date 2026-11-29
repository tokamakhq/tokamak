package passthrough

import (
	"context"
	"net/http"
	"testing"

	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

// refusingForwarder is a capacity limiter that refuses every reservation.
type refusingForwarder struct {
	fakeForwarder
	err error
}

func (r *refusingForwarder) ReservePassthrough(context.Context, *domainmodel.Provider, *credentialsource.Credential, int64, string) (*credentialsource.Credential, *trafficlimit.Lease, error) {
	return nil, nil, r.err
}

// A refusal from the provider capacity step is counted at stage=cooldown with
// the refusal's own code, which is what says whether the upstream's cooldown
// or the provider's concurrency limit refused. It is rendered with the
// same body as traffic-guard's, so it must not be counted there as well.
func TestForward_CapacityRefusalIsCountedAtTheCooldownStage(t *testing.T) {
	for _, code := range []string{"upstream_cooldown", "concurrency_limit"} {
		fwd := &refusingForwarder{err: &trafficlimit.Refusal{Code: code, RetryAfter: 60}}
		c, rec := newCtx(`{"model":"m","messages":[]}`, true)
		atCooldown := inferencemetrics.RejectCount(inferencemetrics.StageCooldown, code)
		atGuard := inferencemetrics.RejectCount(inferencemetrics.StageGuard, code)
		handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil, Admission{})
		if !handled || err != nil || rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: handled=%v err=%v status=%d", code, handled, err, rec.Code)
		}
		if got := inferencemetrics.RejectCount(inferencemetrics.StageCooldown, code); got != atCooldown+1 {
			t.Fatalf("cooldown/%s delta = %v, want 1", code, got-atCooldown)
		}
		if inferencemetrics.RejectCount(inferencemetrics.StageGuard, code) != atGuard {
			t.Fatalf("a capacity refusal was also counted at the guard stage")
		}
	}
}

// A refusal handed back to an organization-key caller is served another way,
// so it is not a request that died.
func TestForward_AbandonedCapacityRefusalIsNotCounted(t *testing.T) {
	fwd := &refusingForwarder{err: &trafficlimit.Refusal{Code: "upstream_cooldown", RetryAfter: 60}}
	c, _ := newCtx(`{"model":"m","messages":[]}`, true)
	before := inferencemetrics.RejectCount(inferencemetrics.StageCooldown, "upstream_cooldown")
	_, err := Forward(context.Background(), c, fwd, passthroughProvider(true), "/messages", nil,
		Admission{AbandonOnRejection: func(int) bool { return true }})
	if err == nil {
		t.Fatal("want the refusal handed back")
	}
	if inferencemetrics.RejectCount(inferencemetrics.StageCooldown, "upstream_cooldown") != before {
		t.Fatal("a refusal handed back for fallback was counted")
	}
}
