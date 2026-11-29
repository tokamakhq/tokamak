package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCanTransition(t *testing.T) {
	all := []Lifecycle{LifecycleDraft, LifecycleLive, LifecycleRetired}
	allowed := map[[2]Lifecycle]bool{
		{LifecycleDraft, LifecycleLive}:   true,
		{LifecycleLive, LifecycleRetired}: true,
		{LifecycleRetired, LifecycleLive}: true,
	}
	for _, from := range all {
		for _, to := range all {
			require.Equal(t, allowed[[2]Lifecycle{from, to}], CanTransition(from, to), "%s -> %s", from, to)
		}
	}
	require.False(t, CanTransition("", LifecycleLive))
	require.False(t, Lifecycle("bogus").Valid())
}

func TestEligible(t *testing.T) {
	now := time.Now()
	require.True(t, (&ProviderModel{Active: true}).Eligible())
	require.False(t, (&ProviderModel{Active: false}).Eligible())
	require.False(t, (&ProviderModel{Active: true, PausedAt: &now, PausedReason: PausedReasonAdmin}).Eligible())
	require.False(t, (*ProviderModel)(nil).Eligible())
}

func TestCapDiscoveredRaw(t *testing.T) {
	small := json.RawMessage(`{"id":"m"}`)
	require.Equal(t, small, CapDiscoveredRaw(1, "m", small, len(small)))
	require.JSONEq(t, `{}`, string(CapDiscoveredRaw(1, "m", nil, 0)))
	require.JSONEq(t, `{"invalid_json":true,"bytes":4}`, string(CapDiscoveredRaw(1, "m", json.RawMessage(`{"a"`), 4)))

	big := json.RawMessage(`"` + strings.Repeat("a", MaxDiscoveredRawBytes) + `"`)
	require.JSONEq(t, `{"truncated":true,"bytes":65538}`, string(CapDiscoveredRaw(1, "m", big, len(big))))

	// Short text that PostgreSQL stores larger than the cap is capped too.
	require.JSONEq(t, `{"truncated":true,"bytes":10}`, string(CapDiscoveredRaw(1, "m", small, MaxDiscoveredRawBytes+1)))
}
