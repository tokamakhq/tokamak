package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestBillingEnvelopeConfig(t *testing.T) {
	const key = "TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS"
	for _, tc := range []struct {
		value string
		want  int64
	}{{"", 1024}, {"0", 0}, {"4096", 4096}} {
		t.Run(tc.value, func(t *testing.T) {
			cfg, err := loadWithBilling(t, map[string]string{key: tc.value})
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.BillingCeilingOpaqueInputEnvelopeTokens)
		})
	}
	for _, value := range []string{"-1", "bad", "9223372036854775808"} {
		t.Run(value, func(t *testing.T) {
			_, err := loadWithBilling(t, map[string]string{key: value})
			require.Error(t, err)
		})
	}
}
