package guardrail_test

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/guardrail/guardrailtest"
)

func TestRuntimeAllowsUnscreenedVoice(t *testing.T) {
	var none *guardrail.Runtime
	require.True(t, none.AllowsUnscreenedVoice(), "no policy applies: nothing to bypass")
	require.True(t, (&guardrail.Runtime{FlagOnly: true}).AllowsUnscreenedVoice(), "flag_only observes and never refuses")

	ctx := context.Background()
	svc := guardrail.NewService(guardrailtest.New(), guardrailtest.Features{9: true}, nil, zerolog.Nop())
	rules := []guardrail.Rule{{ID: "s", Type: guardrail.RuleSecrets, Stage: guardrail.StageBoth, Action: guardrail.ActionMask, Enabled: true}}
	p, err := svc.Create(ctx, 9, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules}, "admin")
	require.NoError(t, err)
	rt, err := svc.Resolve(ctx, 9, "")
	require.NoError(t, err)
	require.False(t, rt.AllowsUnscreenedVoice(), "a policy refuses unscreened voice by default")

	_, err = svc.Update(ctx, 9, p.PublicID, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules,
		AllowUnscreenedVoice: true}, 1, "admin", "allow voice")
	require.NoError(t, err)
	rt, err = svc.Resolve(ctx, 9, "")
	require.NoError(t, err)
	require.True(t, rt.AllowsUnscreenedVoice(), "the change applies to the next resolve")

	// A revert restores the version's own setting.
	reverted, err := svc.Revert(ctx, 9, p.PublicID, 1, "admin")
	require.NoError(t, err)
	require.False(t, reverted.AllowUnscreenedVoice)
	_, err = svc.Revert(ctx, 9, p.PublicID, 2, "admin")
	require.NoError(t, err)
	got, err := svc.Get(ctx, 9, p.PublicID)
	require.NoError(t, err)
	require.True(t, got.AllowUnscreenedVoice)
}
