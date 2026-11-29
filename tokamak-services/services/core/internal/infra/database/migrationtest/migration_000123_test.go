package migrationtest

import (
	"context"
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

type budgetFixture struct {
	h     *Harness
	svc   *usagelimits.Service
	org   uint
	users []uint
	team  uint
}

func newBudgetFixture(t *testing.T, name string, members int) budgetFixture {
	t.Helper()
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	owner := seedUser(t, h, name+"-owner")
	org := uint(seedOrg(t, h, "org_"+padID(name), name, &owner))
	seedMember(t, h, int64(org), owner, "owner")
	users := []uint{uint(owner)}
	for i := 1; i < members; i++ {
		u := seedUser(t, h, name+"-member-"+string(rune('a'+i)))
		seedMember(t, h, int64(org), u, "member")
		users = append(users, uint(u))
	}
	var team uint
	kind := h.QueryInt(t, `SELECT id FROM team_kinds WHERE organization_id IS NULL AND key = 'team'`)
	require.NoError(t, h.DB.QueryRow(`INSERT INTO teams (public_id,organization_id,name,slug,owner_id,kind_id) VALUES ($1,$2,'Robot Control','robot-control',$3,$4) RETURNING id`, "team_"+name, org, owner, kind).Scan(&team))
	for _, id := range []string{"anthropic/claude-opus-5-5", "anthropic/claude-opus-4-8", "anthropic/claude-sonnet-5", "openai/gpt-6-sol"} {
		h.Exec(t, `INSERT INTO model_catalogs (public_id, supported_parameters, architecture) VALUES ($1, '{}'::jsonb, '{}'::jsonb) ON CONFLICT DO NOTHING`, id)
	}
	h.Exec(t, `INSERT INTO model_aliases (model_public_id, alias) VALUES ('anthropic/claude-opus-5-5', 'opus') ON CONFLICT DO NOTHING`)
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return budgetFixture{h: h, svc: usagelimits.NewService(usagelimitsrepo.NewRepository(transaction.NewDatabase(gdb))), org: org, users: users, team: team}
}

// padID makes a 16-hex-looking public id suffix from a short name.
func padID(name string) string {
	const width = 16
	out := []byte("0000000000000000")
	for i := 0; i < len(name) && i < width; i++ {
		out[width-1-i] = "0123456789abcdef"[int(name[i])%16]
	}
	return string(out)
}

func usd(v string) *decimal.Decimal {
	d := decimal.RequireFromString(v)
	return &d
}

func TestBudgetRollingBucketsReserveAndRelease(t *testing.T) {
	f := newBudgetFixture(t, "rolling", 1)
	ctx := context.Background()
	seven := 7
	created, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowRolling, RollingDays: &seven,
		TimeZone: "Asia/Ho_Chi_Minh", LimitUSD: usd("10"), Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	require.NoError(t, err)
	loc, _ := time.LoadLocation("Asia/Ho_Chi_Minh")
	subject := usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}
	spend := func(at time.Time, cost string) (*usagelimits.CheckResult, error) {
		res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}, Now: at})
		if err == nil && res.ReservationGroupID != nil {
			require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}))
		}
		return res, err
	}
	day1 := time.Date(2026, 9, 1, 23, 30, 0, 0, loc)
	_, err = spend(day1, "6")
	require.NoError(t, err)
	// 30 minutes later is the next local day: a second bucket, same range.
	res, err := spend(day1.Add(40*time.Minute), "3")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 9, 2, 0, 0, 0, 0, loc), res.Decisions[0].Window.WindowStart)
	require.Equal(t, int64(2), f.h.QueryInt(t, `SELECT count(*) FROM usage_limit_windows WHERE policy_id=$1`, created.Policy.ID))

	// Day 5: 9 of 10 used across two buckets, so a $2 request is refused.
	_, err = spend(time.Date(2026, 9, 5, 12, 0, 0, 0, loc), "2")
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach)
	v := breach.Result.Violations[0]
	require.True(t, v.Used.CostUSD.Equal(decimal.NewFromInt(9)), v.Used.CostUSD.String())
	require.Equal(t, time.Date(2026, 8, 30, 0, 0, 0, 0, loc), v.PeriodStart)
	require.Equal(t, time.Date(2026, 9, 6, 0, 0, 0, 0, loc), v.PeriodEnd)
	require.Equal(t, time.Date(2026, 9, 6, 0, 0, 0, 0, loc), *breach.Result.ResetAt)

	// Day 8 local: the 1st has left the range, releasing $6.
	res, err = spend(time.Date(2026, 9, 8, 0, 5, 0, 0, loc), "2")
	require.NoError(t, err)
	require.True(t, res.Decisions[0].Used.CostUSD.Equal(decimal.NewFromInt(3)), res.Decisions[0].Used.CostUSD.String())
	require.True(t, res.Decisions[0].NextReleaseUSD.Equal(decimal.NewFromInt(3)), "the 2nd's $3 is released next")

	// The workspace reports the summed range, and resetting its window resets every bucket.
	ws, err := f.svc.BudgetWorkspace(ctx, f.org)
	require.NoError(t, err)
	require.Equal(t, "UTC", ws.BudgetTimeZone)
	periods := usagelimits.SummarizePeriods(*created.Policy, loadWindows(t, f, created.Policy.ID), time.Date(2026, 9, 8, 1, 0, 0, 0, loc))
	require.Len(t, periods, 1)
	require.True(t, periods[0].Used.CostUSD.Equal(decimal.NewFromInt(5)), periods[0].Used.CostUSD.String())
	_, err = f.svc.ResetWindow(ctx, periods[0].WindowID)
	require.NoError(t, err)
	require.Equal(t, int64(0), f.h.QueryInt(t, `SELECT count(*) FROM usage_limit_windows WHERE policy_id=$1 AND status='active'`, created.Policy.ID))
}

func loadWindows(t *testing.T, f budgetFixture, policyID int64) []usagelimits.Window {
	t.Helper()
	rows, err := f.h.DB.Query(`SELECT id, policy_id, subject_key, window_start, window_end, used_requests, used_cost_usd::text, reserved_cost_usd::text, status FROM usage_limit_windows WHERE policy_id=$1`, policyID)
	require.NoError(t, err)
	defer rows.Close()
	var out []usagelimits.Window
	for rows.Next() {
		var w usagelimits.Window
		var used, reserved string
		require.NoError(t, rows.Scan(&w.ID, &w.PolicyID, &w.SubjectKey, &w.WindowStart, &w.WindowEnd, &w.UsedRequests, &used, &reserved, &w.Status))
		w.UsedCostUSD, w.ReservedCostUSD = decimal.RequireFromString(used), decimal.RequireFromString(reserved)
		out = append(out, w)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestBudgetModelSetMatchesValidatesAndFallsThrough(t *testing.T) {
	f := newBudgetFixture(t, "modelset", 1)
	ctx := context.Background()
	requests := int64(1)
	_, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeTeam, ScopeID: &f.team, OrganizationID: &f.org, WindowKind: usagelimits.WindowCalendarWeek,
		ModelPatterns: []string{"Anthropic/Claude-Opus-*"}, ModelIDs: []string{"opus-99"}, LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	unknown, ok := usagelimits.IsUnknownModels(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, []string{"opus-99"}, unknown.Models)

	_, err = f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeTeam, ScopeID: &f.team, OrganizationID: &f.org, WindowKind: usagelimits.WindowCalendarWeek,
		ModelPatterns: []string{"google/*"}, LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	unknown, ok = usagelimits.IsUnknownModels(err)
	require.True(t, ok, "a pattern matching nothing is refused: %v", err)
	require.Equal(t, []string{"google/*"}, unknown.Models)

	created, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeTeam, ScopeID: &f.team, OrganizationID: &f.org, WindowKind: usagelimits.WindowCalendarWeek,
		ModelPatterns: []string{"Anthropic/Claude-Opus-*"}, ModelIDs: []string{"opus", "openai/gpt-6-sol"}, LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"anthropic/claude-opus-5-5", "openai/gpt-6-sol"}, []string(created.Policy.ModelIDs), "the alias is stored as the model it names")
	require.Equal(t, []string{"anthropic/claude-opus-*"}, []string(created.Policy.ModelPatterns))

	subject := usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org, TeamID: &f.team}
	check := func(model string) (*usagelimits.CheckResult, error) {
		return f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Match: usagelimits.Match{Model: model, Provider: "Jan Router"}, Amount: usagelimits.Amount{Requests: 1}})
	}
	res, err := check("anthropic/claude-opus-4-8")
	require.NoError(t, err)
	require.Len(t, res.Decisions, 1)
	_, err = check("anthropic/claude-opus-5-5")
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach, "the second Opus request is over the one-request budget")
	// Sonnet is outside the set: it falls through, neither checked nor charged here.
	res, err = check("anthropic/claude-sonnet-5")
	require.NoError(t, err)
	require.Empty(t, res.Decisions)

	// A patch that leaves the model set alone does not re-validate it, even
	// after a model it names leaves the catalog.
	f.h.Exec(t, `DELETE FROM model_catalogs WHERE public_id='openai/gpt-6-sol'`)
	two := int64(2)
	limit := &two
	_, err = f.svc.UpdatePolicy(ctx, created.Policy.ID, usagelimits.PolicyUpdate{LimitRequests: &limit})
	require.NoError(t, err)
	ids := []string{"openai/gpt-6-sol"}
	_, err = f.svc.UpdatePolicy(ctx, created.Policy.ID, usagelimits.PolicyUpdate{ModelIDs: &ids})
	_, ok = usagelimits.IsUnknownModels(err)
	require.True(t, ok, "%v", err)
}

func TestBudgetDateRangeIsInertOutsideItsRange(t *testing.T) {
	f := newBudgetFixture(t, "daterange", 1)
	ctx := context.Background()
	starts, ends := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	requests := int64(1)
	_, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowDateRange, StartsAt: &starts, EndsAt: &ends,
		LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	require.NoError(t, err)
	subject := usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}
	at := func(ts time.Time) (*usagelimits.CheckResult, error) {
		return f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Amount: usagelimits.Amount{Requests: 1}, Now: ts})
	}
	for _, before := range []time.Time{starts.Add(-time.Second), ends} {
		res, err := at(before)
		require.NoError(t, err)
		require.Empty(t, res.Decisions, "no match at %s", before)
	}
	res, err := at(starts.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, res.Decisions, 1)
	require.Equal(t, ends, res.Decisions[0].Window.WindowEnd.UTC())
	_, err = at(starts.Add(48 * time.Hour))
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach, "one window over the whole range")
}

func TestBudgetTeamPerMemberAllowance(t *testing.T) {
	f := newBudgetFixture(t, "permember", 2)
	ctx := context.Background()
	requests := int64(1)
	_, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeTeam, ScopeID: &f.team, OrganizationID: &f.org, Allocation: usagelimits.AllocationPerUser,
		WindowKind: usagelimits.WindowCalendarMonth, LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	require.NoError(t, err)
	for _, user := range f.users {
		res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: user, OrganizationID: &f.org, TeamID: &f.team}, Amount: usagelimits.Amount{Requests: 1}})
		require.NoError(t, err, "each member has their own allowance")
		require.Equal(t, usagelimits.SubjectKey(res.Decisions[0].Policy, usagelimits.Subject{UserID: user}), res.Decisions[0].SubjectKey)
	}
	_, err = f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org, TeamID: &f.team}, Amount: usagelimits.Amount{Requests: 1}})
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach)
}

func TestBudgetCalendarWeekInOrganizationZone(t *testing.T) {
	f := newBudgetFixture(t, "weekzone", 1)
	ctx := context.Background()
	zone, err := f.svc.SetBudgetTimeZone(ctx, f.org, "Asia/Ho_Chi_Minh")
	require.NoError(t, err)
	require.Equal(t, "Asia/Ho_Chi_Minh", zone)
	_, err = f.svc.SetBudgetTimeZone(ctx, f.org, "Nowhere/Land")
	require.Error(t, err)
	ws, err := f.svc.BudgetWorkspace(ctx, f.org)
	require.NoError(t, err)
	require.Equal(t, "Asia/Ho_Chi_Minh", ws.BudgetTimeZone)

	requests := int64(5)
	_, err = f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowCalendarWeek, TimeZone: ws.BudgetTimeZone,
		LimitRequests: &requests, Enabled: true, EnforcementMode: usagelimits.EnforcementObserve,
	})
	require.NoError(t, err)
	// Sunday 23:30 in Ho Chi Minh City is still last week there, though it is
	// already Sunday 16:30 UTC — and Monday 00:30 local opens the next week.
	loc, _ := time.LoadLocation("Asia/Ho_Chi_Minh")
	subject := usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}
	res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Amount: usagelimits.Amount{Requests: 1}, Now: time.Date(2026, 9, 27, 23, 30, 0, 0, loc)})
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 9, 21, 0, 0, 0, 0, loc), res.Decisions[0].Window.WindowStart.In(loc))
	res, err = f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Amount: usagelimits.Amount{Requests: 1}, Now: time.Date(2026, 9, 28, 0, 30, 0, 0, loc)})
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 9, 28, 0, 0, 0, 0, loc), res.Decisions[0].Window.WindowStart.In(loc))
}
