package adminconfig

import (
	"context"
	"strings"
	"testing"

	"tokamak/core/internal/config"
)

func TestPeerSnapshotCarriesOnlyOverrides(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	if err := svc.SyncFromConfig(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}

	snap, err := svc.PeerSnapshot(ctx, "gateway")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Settings) != 0 {
		t.Fatalf("a synced store has no overrides to deliver: %+v", snap.Settings)
	}
	empty := snap.Fingerprint

	if _, err := svc.UpdateEntry(ctx, "TOKAMAK_GATEWAY_RL_ORG_RPM", "5000", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	snap, err = svc.PeerSnapshot(ctx, "gateway")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Settings["TOKAMAK_GATEWAY_RL_ORG_RPM"] != "5000" {
		t.Fatalf("override not delivered: %+v", snap.Settings)
	}
	if len(snap.Settings) != 1 {
		t.Fatalf("untouched keys must stay absent so the peer keeps its own env: %+v", snap.Settings)
	}
	if snap.Fingerprint == empty {
		t.Fatal("fingerprint did not move with the delivered content")
	}

	// A core-only write must not move a peer fingerprint: the gateway would
	// re-apply its traffic plane for a change it never sees.
	moved := snap.Fingerprint
	if _, err := svc.UpdateEntry(ctx, "MODEL_SYNC_ENABLED", "false", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	snap, err = svc.PeerSnapshot(ctx, "gateway")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Fingerprint != moved {
		t.Fatal("core-only write moved the gateway fingerprint")
	}
}

func TestPeerSnapshotDropsResetKeysAndUnknownServices(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	if err := svc.SyncFromConfig(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := svc.UpdateEntry(ctx, "TOKAMAK_GATEWAY_RATELIMIT_MODE", "enforce", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := svc.ResetEntry(ctx, "TOKAMAK_GATEWAY_RATELIMIT_MODE"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	snap, err := svc.PeerSnapshot(ctx, "gateway")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, ok := snap.Settings["TOKAMAK_GATEWAY_RATELIMIT_MODE"]; ok {
		t.Fatal("a reset key must disappear from the payload so the peer reverts it")
	}

	if _, err := svc.PeerSnapshot(ctx, "core"); err == nil {
		t.Fatal("core is not a peer: expected a refusal")
	}
	if _, err := svc.PeerSnapshot(ctx, "nope"); err == nil {
		t.Fatal("expected a refusal for an unknown service")
	}
}

// A peer override must never touch core's own configuration, even when its
// runtime name is the one thing core stores about it.
func TestPeerOverrideDoesNotReachCoreConfig(t *testing.T) {
	svc, _ := settingsFixture(t)
	ctx := context.Background()
	if _, err := svc.UpdateEntry(ctx, "TOKAMAK_GATEWAY_MAX_INFLIGHT", "42", "op@test"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if rt := config.Runtime(); rt == nil {
		t.Fatal("a peer write must still publish a core snapshot")
	}
	cfg := &config.Config{}
	if _, ok := envField(cfg, "TOKAMAK_GATEWAY_MAX_INFLIGHT"); ok {
		t.Fatal("peer runtime name resolves to a core config field")
	}
}

func TestPeerValueValidation(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		valid      bool
	}{
		{"TOKAMAK_GATEWAY_RATELIMIT_MODE", "enforce", true},
		// The gateway's parser also accepts "shadow" as an alias for observe;
		// the console offers the three canonical names only.
		{"TOKAMAK_GATEWAY_RATELIMIT_MODE", "shadow", false},
		{"TOKAMAK_GATEWAY_RATELIMIT_FAIL_MODE", "closed", true},
		{"TOKAMAK_GATEWAY_RATELIMIT_FAIL_MODE", "shut", false},
		// Zero is legal: the gateway reads RPM 0 as "dimension disabled".
		{"TOKAMAK_GATEWAY_RL_ORG_RPM", "0", true},
		{"TOKAMAK_GATEWAY_RL_ORG_RPM", "-1", false},
		{"TOKAMAK_GATEWAY_RL_ORG_RPM", "many", false},
		{"TOKAMAK_GATEWAY_MAX_INFLIGHT", "2000", true},
		{"TOKAMAK_GATEWAY_MAX_INFLIGHT", "-5", false},
		// A ceiling is not an RPM: the gateway's normalize() rewrites a
		// non-positive inflight ceiling to its built-in default, so accepting
		// 0 would show the operator "unlimited" while 2000 stayed in force.
		{"TOKAMAK_GATEWAY_MAX_INFLIGHT", "0", false},
		{"TOKAMAK_GATEWAY_MAX_INFLIGHT_INFERENCE", "0", false},
		{"TOKAMAK_GATEWAY_MAX_INFLIGHT_INFERENCE", "1", true},
	} {
		err := validateValue(tc.key, tc.value)
		if tc.valid && err != nil {
			t.Errorf("%s=%s: unexpected rejection: %v", tc.key, tc.value, err)
		}
		if !tc.valid && err == nil {
			t.Errorf("%s=%s: expected a rejection", tc.key, tc.value)
		}
		if err != nil && strings.Contains(err.Error(), tc.value) {
			t.Errorf("%s: validator echoed the submitted value", tc.key)
		}
	}
}
