package guardrailhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/guardrail/guardrailtest"
)

// A file transcription is refused for a key a guardrail policy applies to,
// unless the policy allows unscreened voice; with no policy, or no guardrail
// service wired, it is served.
func TestUnscreenedVoiceRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	svc := guardrail.NewService(guardrailtest.New(), guardrailtest.Features{9: true}, nil, zerolog.Nop())
	refused := func(withService bool) bool {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 5, OrgID: 9}})
		if withService {
			Middleware(svc)(c)
		}
		return UnscreenedVoiceRefused(c, 9)
	}
	require.False(t, refused(true), "no policy")

	rules := []guardrail.Rule{{ID: "s", Type: guardrail.RuleSecrets, Stage: guardrail.StageBoth, Action: guardrail.ActionMask, Enabled: true}}
	p, err := svc.Create(ctx, 9, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules}, "admin")
	require.NoError(t, err)
	require.True(t, refused(true), "a policy that does not allow unscreened voice")
	require.False(t, refused(false), "no guardrail service wired: nothing to enforce")

	_, err = svc.SavePlatform(ctx, guardrail.EnforcementFlagOnly, "platform")
	require.NoError(t, err)
	require.False(t, refused(true), "flag_only observes and never refuses")
	_, err = svc.SavePlatform(ctx, guardrail.EnforcementEnforce, "platform")
	require.NoError(t, err)
	require.True(t, refused(true))

	_, err = svc.Update(ctx, 9, p.PublicID, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules,
		AllowUnscreenedVoice: true}, 1, "admin", "")
	require.NoError(t, err)
	require.False(t, refused(true), "the policy allows unscreened voice")
}
