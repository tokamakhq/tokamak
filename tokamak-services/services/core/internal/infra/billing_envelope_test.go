package infrastructure

import (
	"testing"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/config"
)

func TestProvideBillingCeilingConfigCarriesEnvelope(t *testing.T) {
	got := ProvideBillingCeilingConfig(&config.Config{
		BillingCeilingInputSafetyBasisPoints:    2500,
		BillingCeilingOpaqueInputEnvelopeTokens: 4096,
	})
	require.Equal(t, int64(4096), got.OpaqueInputEnvelopeTokens)
	require.Equal(t, int64(2500), got.InputSafetyBasisPoints)
}
