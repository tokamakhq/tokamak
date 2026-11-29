package tokenusage

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGenerationFromRow_ModelRoute(t *testing.T) {
	routed := `{"policy_version":"request-quote-v1","chosen_provider_model_id":9,"model_route":` +
		`{"requested":"tokamak/auto","model":"acme/small","tier":"fast","classified_tier":"fast",` +
		`"reason":"classified","confidence":0.97,"cached":true,"policy_scope":"platform","policy_version":3}}`
	g := GenerationFromRow(&TokenUsage{Model: "acme/small", RoutingDecision: &routed})
	require.NotNil(t, g.ModelRoute)
	require.Equal(t, "tokamak/auto", g.ModelRoute.Requested)
	require.Equal(t, "fast", g.ModelRoute.Tier)
	require.Equal(t, "classified", g.ModelRoute.Reason)
	require.InDelta(t, 0.97, *g.ModelRoute.Confidence, 1e-9)
	require.True(t, g.ModelRoute.Cached)

	// The batch path used to store the document as a jsonb string.
	wrapped, _ := json.Marshal(routed)
	w := string(wrapped)
	require.Equal(t, "fast", GenerationFromRow(&TokenUsage{RoutingDecision: &w}).ModelRoute.Tier)

	plain := `{"policy_version":"request-quote-v1","chosen_provider_model_id":9}`
	require.Nil(t, GenerationFromRow(&TokenUsage{RoutingDecision: &plain}).ModelRoute)
	require.Nil(t, GenerationFromRow(&TokenUsage{}).ModelRoute)
	broken := `{"model_route":`
	require.Nil(t, GenerationFromRow(&TokenUsage{RoutingDecision: &broken}).ModelRoute, "damaged evidence must not break the listing")
}
