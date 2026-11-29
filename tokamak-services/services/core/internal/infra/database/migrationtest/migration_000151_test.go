package migrationtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/usagelimits"
)

// A member who ran out of a per-member budget is let through again by an
// administrator's extension, for that window only, and the log records it.
func TestBudgetWindowExtendAndReset(t *testing.T) {
	f := newBudgetFixture(t, "extend", 2)
	ctx := context.Background()
	created, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, Allocation: usagelimits.AllocationPerUser,
		WindowKind: usagelimits.WindowFixed, WindowSeconds: 5 * 3600, LimitUSD: usd("10"),
		Enabled: true, EnforcementMode: usagelimits.EnforcementBlock, AlertThresholds: []int64{},
	})
	require.NoError(t, err)
	policy := created.Policy
	admin, member, other := f.users[0], f.users[1], f.users[0]
	spend := func(user uint, cost string) (*usagelimits.CheckResult, error) {
		subject := usagelimits.Subject{UserID: user, OrganizationID: &f.org}
		res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}, Now: time.Now()})
		if err == nil && res.ReservationGroupID != nil {
			require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}))
		}
		return res, err
	}

	_, err = spend(member, "9")
	require.NoError(t, err)
	_, err = spend(member, "2")
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach, "the member is over their $10")

	windowID := f.h.QueryInt(t, `SELECT id FROM usage_limit_windows WHERE policy_id=$1 AND subject_key=$2`, policy.ID, fmt.Sprintf("user:%d", member))
	note := "  release crunch  "
	extended, err := f.svc.ExtendWindow(ctx, windowID, decimal.RequireFromString("5"), &note, &admin)
	require.NoError(t, err)
	require.True(t, extended.ExtraCostUSD.Equal(decimal.NewFromInt(5)), extended.ExtraCostUSD.String())

	res, err := spend(member, "2")
	require.NoError(t, err, "the extension lets the member through")
	require.True(t, res.Decisions[0].Limit.CostUSD.Equal(decimal.NewFromInt(15)), res.Decisions[0].Limit.CostUSD.String())
	require.True(t, res.Decisions[0].Remaining.CostUSD.Equal(decimal.NewFromInt(6)), res.Decisions[0].Remaining.CostUSD.String())

	// Another member's allowance is untouched.
	_, err = spend(other, "11")
	require.ErrorAs(t, err, &breach, "the extension belongs to one window only")

	// The workspace reports the extension on the member's period.
	ws, err := f.svc.BudgetWorkspace(ctx, f.org)
	require.NoError(t, err)
	found := false
	for _, p := range ws.Periods {
		if p.PolicyID == policy.ID && p.SubjectKey == fmt.Sprintf("user:%d", member) {
			found = true
			require.True(t, p.ExtraUSD.Equal(decimal.NewFromInt(5)), p.ExtraUSD.String())
		}
	}
	require.True(t, found)

	// Validation: nothing, negative, too many decimals, too large.
	for _, bad := range []string{"0", "-1", "0.0000001", "999999"} {
		_, err = f.svc.ExtendWindow(ctx, windowID, decimal.RequireFromString(bad), nil, &admin)
		require.Error(t, err, bad)
	}

	// Reset ends the window; the next request opens a fresh one without the extension.
	_, err = f.svc.ResetWindowBy(ctx, windowID, nil, &admin)
	require.NoError(t, err)
	_, err = f.svc.ExtendWindow(ctx, windowID, decimal.RequireFromString("1"), nil, &admin)
	require.ErrorIs(t, err, usagelimits.ErrWindowNotOpen)
	res, err = spend(member, "1")
	require.NoError(t, err)
	require.NotEqual(t, windowID, res.Decisions[0].Window.ID)
	require.True(t, res.Decisions[0].Limit.CostUSD.Equal(decimal.NewFromInt(10)), res.Decisions[0].Limit.CostUSD.String())

	log, err := f.svc.ListWindowAdjustments(ctx, policy.ID)
	require.NoError(t, err)
	require.Len(t, log, 2)
	require.Equal(t, usagelimits.AdjustmentReset, log[0].Kind)
	require.Equal(t, usagelimits.AdjustmentExtend, log[1].Kind)
	require.Equal(t, "release crunch", *log[1].Note)
	require.Equal(t, admin, *log[1].ActorUserID)
	require.NotEmpty(t, log[1].ActorName)
	require.True(t, log[1].AmountUSD.Equal(decimal.NewFromInt(5)))
}

// A rolling budget sums day buckets, so "this window" is not a unit an
// administrator can extend; reset remains the tool there.
func TestBudgetRollingWindowRefusesExtension(t *testing.T) {
	f := newBudgetFixture(t, "rollext", 1)
	ctx := context.Background()
	seven := 7
	created, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowRolling, RollingDays: &seven,
		LimitUSD: usd("10"), Enabled: true, EnforcementMode: usagelimits.EnforcementBlock, AlertThresholds: []int64{},
	})
	require.NoError(t, err)
	res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd("1")}, Now: time.Now()})
	require.NoError(t, err)
	_, err = f.svc.ExtendWindow(ctx, res.Decisions[0].Window.ID, decimal.NewFromInt(5), nil, nil)
	require.ErrorIs(t, err, usagelimits.ErrWindowNotExtendable)
	_ = created
}
