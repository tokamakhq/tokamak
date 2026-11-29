package server

import (
	"sync"
	"testing"
)

// deployedTraffic is a Config whose traffic half is fully populated, so a test
// can tell "the override did not apply" apart from "the field was zero anyway".
func deployedTraffic() Config {
	return Config{
		RateLimitMode:        rateLimitEnforce,
		RateLimitFailOpen:    true,
		RLAnonIPRPM:          60,
		RLAuthFailIPRPM:      20,
		RLKeyInferenceRPM:    600,
		RLKeyInferenceBurst:  60,
		RLKeyManagementRPM:   120,
		RLSessionRPM:         600,
		RLOrgRPM:             3000,
		RLBillingMutateRPM:   20,
		RLIngestKeyRPM:       1200,
		MaxInflight:          2000,
		MaxInflightInference: 500,
	}
}

func testPlane(t *testing.T) *trafficPlane {
	t.Helper()
	cfg := deployedTraffic()
	limiter := newRateLimiter(1000, cfg.RateLimitFailOpen)
	t.Cleanup(limiter.close)
	return newTrafficPlane(cfg, limiter, newConcurrencyLimiter(cfg))
}

// Before anything is delivered the plane must serve exactly what the
// deployment asked for. A plane that started empty would mean every gateway
// ran unlimited for one poll interval after every restart.
func TestTrafficPlanePublishesDeployedSettingsAtBoot(t *testing.T) {
	p := testPlane(t)
	got := p.traffic()
	want := deployedTraffic().traffic()
	want.sanitize()
	if *got != *want {
		t.Fatalf("boot snapshot is not the deployed configuration:\n got %+v\nwant %+v", *got, *want)
	}
}

func TestTrafficPlaneAppliesOverrides(t *testing.T) {
	p := testPlane(t)
	p.apply(map[string]string{
		rtRateLimitMode:        "observe",
		rtRateLimitFailMode:    "closed",
		rtOrgRPM:               "5000",
		rtKeyInferenceRPM:      "0",
		rtMaxInflight:          "50",
		rtMaxInflightInference: "10",
	})

	got := p.traffic()
	if got.Mode != rateLimitObserve {
		t.Errorf("mode: got %q", got.Mode)
	}
	if got.FailOpen {
		t.Error("fail mode: closed was delivered but the snapshot still fails open")
	}
	if got.OrgRPM != 5000 {
		t.Errorf("org rpm: got %d", got.OrgRPM)
	}
	// Zero is a legal RPM — it means "this dimension is off" — and must not be
	// mistaken for "no value delivered".
	if got.KeyInferenceRPM != 0 {
		t.Errorf("key inference rpm: got %d, a delivered 0 must disable the dimension", got.KeyInferenceRPM)
	}
	// Untouched keys keep the deployed value rather than zeroing.
	if got.SessionRPM != 600 {
		t.Errorf("session rpm: an undelivered key must keep its deployed value, got %d", got.SessionRPM)
	}

	// The two limiters hold state outside the snapshot, so applying has to
	// poke them as well; a snapshot that changed alone would be cosmetic.
	if p.limiter.failOpen.Load() {
		t.Error("limiter did not take the new fail mode")
	}
	if p.concurrency.global.Load() != 50 || p.concurrency.inference.Load() != 10 {
		t.Errorf("concurrency ceilings not retuned: %d/%d",
			p.concurrency.global.Load(), p.concurrency.inference.Load())
	}
}

// Clearing an override in the console removes the key from the delivered set.
// That has to put the gateway back on its own environment — if apply merged
// into the last snapshot instead, a reset would be invisible until a redeploy,
// which is the thing this path exists to avoid.
func TestTrafficPlaneResetReturnsToDeployedValue(t *testing.T) {
	p := testPlane(t)
	p.apply(map[string]string{rtOrgRPM: "9999", rtRateLimitMode: "off"})
	if p.traffic().OrgRPM != 9999 {
		t.Fatal("override did not apply")
	}

	p.apply(map[string]string{})
	got := p.traffic()
	if got.OrgRPM != 3000 {
		t.Errorf("reset must revert to the deployed value, got %d", got.OrgRPM)
	}
	if got.Mode != rateLimitEnforce {
		t.Errorf("reset must revert the mode to the deployed one, got %q", got.Mode)
	}
	if p.concurrency.global.Load() != 2000 {
		t.Errorf("reset must revert the ceiling, got %d", p.concurrency.global.Load())
	}
}

// One unparseable row must cost the operator that row and nothing else — and
// must leave the deployed value in force rather than zeroing the field.
func TestTrafficPlaneRejectsBadValuesIndividually(t *testing.T) {
	p := testPlane(t)
	p.apply(map[string]string{
		rtOrgRPM:                        "lots",
		rtSessionRPM:                    "-1",
		rtRateLimitMode:                 "sideways",
		rtRateLimitFailMode:             "ajar",
		rtAnonIPRPM:                     "120",
		"TOKAMAK_GATEWAY_NOT_A_SETTING": "1",
	})

	got := p.traffic()
	if got.OrgRPM != 3000 {
		t.Errorf("a non-numeric value must keep the deployed one, got %d", got.OrgRPM)
	}
	if got.SessionRPM != 600 {
		t.Errorf("a negative value must keep the deployed one, got %d", got.SessionRPM)
	}
	// An unrecognized mode must NOT fall through to "off": silently switching
	// enforcement off is the opposite of any edit an operator could intend.
	if got.Mode != rateLimitEnforce {
		t.Errorf("an unrecognized mode must keep the deployed one, got %q", got.Mode)
	}
	if !got.FailOpen {
		t.Error("an unrecognized fail mode must keep the deployed one")
	}
	if got.AnonIPRPM != 120 {
		t.Errorf("a valid row alongside bad ones must still apply, got %d", got.AnonIPRPM)
	}
}

// acquire() reads a zero ceiling as unbounded, so a delivered zero must be
// floored the same way normalize() floors an environment zero. Otherwise one
// console edit removes the gateway's admission control entirely.
func TestTrafficSettingsSanitizeFloorsCeilings(t *testing.T) {
	p := testPlane(t)
	p.apply(map[string]string{rtMaxInflight: "0", rtMaxInflightInference: "0"})
	got := p.traffic()
	if got.MaxInflight != 2000 || got.MaxInflightInference != 500 {
		t.Fatalf("delivered zero ceilings not floored: %d/%d", got.MaxInflight, got.MaxInflightInference)
	}
	if p.concurrency.global.Load() != 2000 || p.concurrency.inference.Load() != 500 {
		t.Fatalf("limiter left unbounded: %d/%d",
			p.concurrency.global.Load(), p.concurrency.inference.Load())
	}
}

// A request admitted under one ceiling must release exactly one slot, whatever
// the ceiling did in between. The release decision is captured at acquire time
// for this reason: a release that re-read the limit would decline to decrement
// a counter its own acquire had incremented, and the pool would drift shut
// with no traffic to explain it.
func TestConcurrencyReleaseSurvivesLimitChange(t *testing.T) {
	l := newConcurrencyLimiter(Config{MaxInflight: 10, MaxInflightInference: 5})

	release, ok := l.acquire(classInference)
	if !ok {
		t.Fatal("first acquire refused")
	}
	l.setLimits(1000, 1000)
	release()

	if got := l.inFlightGlobal.Load(); got != 0 {
		t.Errorf("global in-flight leaked: %d", got)
	}
	if got := l.inFlightInference.Load(); got != 0 {
		t.Errorf("inference in-flight leaked: %d", got)
	}
}

// The plane is read by every request goroutine and written by the poller, so
// the race detector has to see them overlap at least once.
func TestTrafficPlaneConcurrentReadWrite(t *testing.T) {
	p := testPlane(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if t := p.traffic(); t == nil || t.Mode == "" {
					panic("published snapshot is not usable")
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			p.apply(map[string]string{rtOrgRPM: "4000"})
			p.apply(map[string]string{})
		}
	}()
	wg.Wait()
}
