package config

import (
	"testing"
	"time"
)

// One upstream 429 parks a scope for at most INFERENCE_COOLDOWN_MAX, and the
// shipped value is 60 s, not the 15 minutes it used to be: a single
// transient upstream rate limit must not become minutes of instant refusals
// for every caller of that model.
func TestTheShippedCooldownCeilingIsSixtySeconds(t *testing.T) {
	cfg, err := loadWithBilling(t, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.InferenceCooldownMax != 60*time.Second {
		t.Fatalf("INFERENCE_COOLDOWN_MAX default = %v, want 60s", cfg.InferenceCooldownMax)
	}
	// Still an operator setting.
	cfg, err = loadWithBilling(t, map[string]string{"INFERENCE_COOLDOWN_MAX": "5m"})
	if err != nil || cfg.InferenceCooldownMax != 5*time.Minute {
		t.Fatalf("an explicit INFERENCE_COOLDOWN_MAX was not honoured: %v %v", cfg.InferenceCooldownMax, err)
	}
}
