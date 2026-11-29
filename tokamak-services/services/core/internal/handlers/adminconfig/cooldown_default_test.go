package adminconfig

import (
	"testing"

	"tokamak/core/internal/domain/adminconfig"
)

// The admin default: "Restore defaults" on the traffic-limits page puts
// the cooldown ceiling back to 60 s, and the operator's upper bound stays at
// the 15-minute clamp the store enforces, so the page still offers the whole
// range the router honours.
func TestTheAdminCooldownDefaultIsSixtySeconds(t *testing.T) {
	if defaultCooldownMaxSeconds != 60 {
		t.Fatalf("admin default cooldown = %ds, want 60s", defaultCooldownMaxSeconds)
	}
	if maxCooldownSeconds != 900 {
		t.Fatalf("operator ceiling = %ds, want 900s (trafficlimit.MaxCooldown)", maxCooldownSeconds)
	}
	if got := adminconfig.RegistryMap[cooldownMaxKey].DefaultValue; got != "60s" {
		t.Fatalf("catalog default for %s = %q, want 60s", cooldownMaxKey, got)
	}
	// An unset stored value reads as the shipped default.
	if got, err := parseCooldownSeconds(""); err != nil || got != 60 {
		t.Fatalf("unset cooldown reads as %d (%v), want 60", got, err)
	}
	if err := validateCooldownSeconds(60); err != nil {
		t.Fatalf("the default must be a value the page accepts: %v", err)
	}
}
