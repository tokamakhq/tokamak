package migrationtest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/transaction"
)

func TestBudgetTeamCalendarReservationAndOrganizationIsolation(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	owner := seedUser(t, h, "budget-owner")
	orgA := uint(seedOrg(t, h, "org_00000000000000a1", "budget-a", &owner))
	orgB := uint(seedOrg(t, h, "org_00000000000000b1", "budget-b", &owner))
	user := uint(owner)
	seedMember(t, h, int64(orgA), owner, "owner")
	seedMember(t, h, int64(orgB), owner, "owner")
	var team uint
	require.NoError(t, h.DB.QueryRow(`INSERT INTO teams (public_id,organization_id,name,slug,owner_id,kind_id) VALUES ('team_budget',$1,'Budget team','budget-team',$2,(SELECT id FROM team_kinds WHERE key = 'team' AND organization_id IS NULL)) RETURNING id`, orgA, owner).Scan(&team))
	// Seeded at 92, driven at the version the repository writes.
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := usagelimitsrepo.NewRepository(transaction.NewDatabase(gdb))
	svc := usagelimits.NewService(repo)
	ctx := context.Background()
	count := int64(2)
	policy, err := svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeTeam, ScopeID: &team, OrganizationID: &orgA, WindowKind: usagelimits.WindowCalendarMonth, LimitRequests: &count, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock})
	require.NoError(t, err)
	now := time.Date(2024, 2, 29, 23, 59, 0, 0, time.UTC)
	req := usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: user, OrganizationID: &orgA, TeamID: &team}, Amount: usagelimits.Amount{Requests: 1}, Now: now}
	status, err := svc.CurrentStatus(ctx, req)
	require.NoError(t, err)
	require.Len(t, status.Decisions, 1)
	require.Equal(t, "not_started", status.Decisions[0].Window.Status)
	require.Equal(t, time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC), status.Decisions[0].Window.WindowStart)
	// Same member in another organization, an unbound key and a forged org/team
	// pair do not consume this team's pool.
	for _, subject := range []usagelimits.Subject{{UserID: user, OrganizationID: &orgA}, {UserID: user, OrganizationID: &orgB, TeamID: &team}} {
		isolated := req
		isolated.Subject = subject
		result, err := svc.CheckAndReserve(ctx, isolated)
		require.NoError(t, err)
		require.Empty(t, result.Decisions)
	}
	var wg sync.WaitGroup
	results := make(chan *usagelimits.CheckResult, 12)
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := svc.CheckAndReserve(ctx, req)
			if err != nil {
				errs <- err
			} else {
				results <- res
			}
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	var admitted []*usagelimits.CheckResult
	for res := range results {
		admitted = append(admitted, res)
	}
	require.Len(t, admitted, 2)
	for err := range errs {
		var breach *usagelimits.LimitExceededError
		require.ErrorAs(t, err, &breach)
	}
	oldWindow := admitted[0].Decisions[0].Window.ID
	require.Equal(t, time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC), admitted[0].Decisions[0].Window.WindowEnd)
	// New month gets a fresh pool; late settlement stays in the original one.
	next := req
	next.Now = time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	result, err := svc.CheckAndReserve(ctx, next)
	require.NoError(t, err)
	require.NotEqual(t, oldWindow, result.Decisions[0].Window.ID)
	actual := usagelimits.Amount{Requests: 1, CostUSD: decimal.RequireFromString("0.000000000123")}
	group := *admitted[0].ReservationGroupID
	require.NoError(t, svc.FinalizeReservationGroup(ctx, group, actual))
	require.NoError(t, svc.FinalizeReservationGroup(ctx, group, actual))
	require.NoError(t, svc.CancelReservationGroup(ctx, group))
	old, err := svc.GetWindow(ctx, oldWindow)
	require.NoError(t, err)
	require.Equal(t, int64(1), old.UsedRequests)
	require.True(t, old.UsedCostUSD.Equal(actual.CostUSD))
	current, err := svc.GetWindow(ctx, result.Decisions[0].Window.ID)
	require.NoError(t, err)
	require.Zero(t, current.UsedRequests)
	require.NoError(t, svc.CancelReservationGroup(ctx, *admitted[1].ReservationGroupID))
	require.NoError(t, svc.CancelReservationGroup(ctx, *admitted[1].ReservationGroupID))
	old, err = svc.GetWindow(ctx, oldWindow)
	require.NoError(t, err)
	require.Zero(t, old.ReservedRequests)
	// Named-member budgets are now confined to the creating organization.
	memberLimit := int64(0)
	member, err := svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeUser, ScopeID: &user, OrganizationID: &orgA, LimitRequests: &memberLimit, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock})
	require.NoError(t, err)
	orgAPolicies, err := svc.ListPoliciesForOrg(ctx, orgA)
	require.NoError(t, err)
	require.Len(t, orgAPolicies, 2)
	orgBPolicies, err := svc.ListPoliciesForOrg(ctx, orgB)
	require.NoError(t, err)
	require.Empty(t, orgBPolicies)
	isolated := req
	isolated.Subject.OrganizationID = &orgB
	result, err = svc.CheckAndReserve(ctx, isolated)
	require.NoError(t, err)
	require.Empty(t, result.Decisions)
	_, err = svc.CheckAndReserve(ctx, req)
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach)
	require.Equal(t, member.Policy.ID, breach.Result.Violations[0].Policy.ID)
	// Cross-tenant targets are refused even through the platform repository path.
	_, err = svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeTeam, ScopeID: &team, OrganizationID: &orgB, LimitRequests: &count, Enabled: true})
	var invalid *usagelimits.ValidationError
	require.ErrorAs(t, err, &invalid)
	require.NotZero(t, policy.Policy.ID)
	workspace, err := repo.BudgetWorkspace(ctx, orgA, now)
	require.NoError(t, err)
	require.Equal(t, orgA, workspace.OrganizationID)
	require.Len(t, workspace.Policies, 2)
	for _, target := range workspace.Targets {
		if target.ScopeKind == usagelimits.ScopeOrganization {
			require.Equal(t, orgA, target.ID)
		}
	}
	other, err := repo.BudgetWorkspace(ctx, orgB, now)
	require.NoError(t, err)
	require.Empty(t, other.Policies)
	require.Empty(t, other.Windows)
	// Reset uses the policy/subject lock and opens a fresh calendar allowance.
	resetAt := now.Add(10 * time.Second)
	_, err = repo.ResetWindow(ctx, oldWindow, resetAt, nil)
	require.NoError(t, err)
	require.NoError(t, svc.DeletePolicy(ctx, member.Policy.ID))
	req.Now = resetAt
	resetResult, err := svc.CheckAndReserve(ctx, req)
	require.NoError(t, err)
	require.NotEqual(t, oldWindow, resetResult.Decisions[0].Window.ID)
	require.Equal(t, time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC), resetResult.Decisions[0].Window.WindowEnd)

	// Tightening the parent warns about existing descendants, and a new team
	// policy cannot exceed its own organization's comparable parent.
	one := int64(1)
	parent, err := svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeOrganization, ScopeID: &orgA, WindowKind: usagelimits.WindowCalendarMonth, LimitRequests: &one, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock})
	require.NoError(t, err)
	require.NotNil(t, parent.Warnings)
	require.Len(t, parent.Warnings.ChildrenExceeding, 1)
	preview, err := svc.PreviewEffectiveLimits(ctx, usagelimits.ScopeTeam, &team, orgA, parent.Policy.ID)
	require.NoError(t, err)
	require.Len(t, preview.Groups, 1)
	require.Equal(t, policy.Policy.ID, preview.Groups[0].Dimensions[0].SourcePolicyID)
	effective, err := svc.EffectiveLimitsForScope(ctx, usagelimits.ScopeTeam, &team, orgA)
	require.NoError(t, err)
	require.Equal(t, parent.Policy.ID, effective.Groups[0].Dimensions[0].SourcePolicyID)
	_, err = svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeTeam, ScopeID: &team, OrganizationID: &orgA, WindowKind: usagelimits.WindowCalendarMonth, LimitRequests: &count, Enabled: true})
	var clamp *usagelimits.ClampError
	require.ErrorAs(t, err, &clamp)
	require.Equal(t, parent.Policy.ID, clamp.Violations[0].ParentPolicyID)
	// The parent is also enforced at runtime, even though the existing child
	// was deliberately left intact by the tightening operation.
	_, err = svc.CheckAndReserve(ctx, req)
	require.NoError(t, err)
	_, err = svc.CheckAndReserve(ctx, req)
	require.ErrorAs(t, err, &breach)
	foundParent := false
	for _, v := range breach.Result.Violations {
		if v.Policy.ID == parent.Policy.ID {
			foundParent = true
		}
	}
	require.True(t, foundParent)

}
