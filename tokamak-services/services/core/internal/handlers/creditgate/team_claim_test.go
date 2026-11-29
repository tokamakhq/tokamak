package creditgate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// A team budget binds a member only through the team their credential is
// attributed to: the signed tokamak.principal.team_id
// claim. A team a producer copied into the request, or a caller header, must
// never reach the reservation — otherwise a member could spend another team's
// pool, or escape their own by naming a team with headroom.
func TestAdmitReservesAgainstTheSignedTeamClaimOnly(t *testing.T) {
	for _, ceiling := range []billing.ModeCeiling{billing.CeilingDisabled, billing.CeilingAuthority} {
		t.Run(string(ceiling), func(t *testing.T) {
			limits := &countingLimits{}
			peer := newPeer()
			r := buildRigWith(t, peer, ceiling, rigOpts{Limits: limits})
			forged := uint(99)
			admit := func(claimTeam int64) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader("{}"))
				c.Request.Header.Set("X-Tokamak-Team-ID", "77")
				contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
					ID: 7, OrgID: testOrgID, Type: contract.PrincipalAPIKey, BillingSubjectID: testSubject, TeamID: claimTeam,
				}})
				req := chatRequest(paidModel)(c)
				req.Limit.TeamID = &forged
				_, err := r.gate.Admit(context.Background(), c, req)
				require.NoError(t, err)
			}
			admit(42)
			admit(0)
			require.Len(t, limits.teams, 2)
			require.NotNil(t, limits.teams[0])
			require.Equal(t, uint(42), *limits.teams[0], "the claim's team, not the forged one or the header")
			require.Nil(t, limits.teams[1], "a credential with no team attributes to none")
		})
	}
}

// An admitted request reports the tightest blocking budget's remaining USD and
// its reset before the first byte, so streamed responses carry it too.
func TestAdmitPublishesBudgetHeadroom(t *testing.T) {
	reset := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	limits := &countingLimits{headroom: &billingadmission.BudgetHeadroom{RemainingUSD: decimal.RequireFromString("165.69"), ResetAt: reset}}
	r := buildRigWith(t, newPeer(), billing.CeilingDisabled, rigOpts{Limits: limits})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader("{}"))
	setPrincipal(c)
	_, err := r.gate.Admit(context.Background(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)
	require.Equal(t, "165.690000", c.Writer.Header().Get(creditgate.BudgetRemainingHeader))
	require.Equal(t, "2026-10-01T00:00:00Z", c.Writer.Header().Get(creditgate.BudgetResetHeader))

	limits.headroom = nil
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader("{}"))
	setPrincipal(c)
	_, err = r.gate.Admit(context.Background(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)
	require.Empty(t, c.Writer.Header().Get(creditgate.BudgetRemainingHeader), "no blocking budget, no header")
}
