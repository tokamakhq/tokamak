package realtime

import (
	"context"
	"encoding/json"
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

// A guardrail policy refuses Realtime unless its admin allowed unscreened
// voice; an organization without a policy is never refused.
func TestGuardrailRefusal_HonoursAllowUnscreenedVoice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	svc := guardrail.NewService(guardrailtest.New(), guardrailtest.Features{9: true}, nil, zerolog.Nop())
	h := &Handler{guardrail: svc}
	refused := func(org uint) (bool, string) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 5, OrgID: int64(org)}})
		got := h.guardrailRefusal(c, org)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return got, body.Error.Code
	}

	ok, _ := refused(9)
	require.False(t, ok, "no policy: Realtime is served")

	rules := []guardrail.Rule{{ID: "s", Type: guardrail.RuleSecrets, Stage: guardrail.StageBoth, Action: guardrail.ActionMask, Enabled: true}}
	p, err := svc.Create(ctx, 9, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules}, "admin")
	require.NoError(t, err)
	ok, code := refused(9)
	require.True(t, ok)
	require.Equal(t, "guardrail_policy_unsupported", code)

	_, err = svc.Update(ctx, 9, p.PublicID, guardrail.Policy{Name: "strict", Enabled: true, IsDefault: true, Rules: rules,
		AllowUnscreenedVoice: true}, 1, "admin", "")
	require.NoError(t, err)
	ok, _ = refused(9)
	require.False(t, ok, "the policy allows unscreened voice")
}
