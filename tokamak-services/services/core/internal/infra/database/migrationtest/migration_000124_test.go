package migrationtest

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/budgetalertrepo"
	"tokamak/core/internal/infra/database/transaction"
)

type recordingMailer struct{ to []string }

func (m *recordingMailer) Send(_ context.Context, msg budgetalerts.Message) error {
	m.to = append(m.to, msg.To)
	return nil
}

// A team budget settles past 50% and 80%: each crossing is one event and one
// outbox row however many requests settle past it; the dispatcher emails the
// organization's managers and the team's members once, records each delivery,
// and the event log returns them. The breakdown attributes exactly what the
// budget counted to the member and model that spent it.
func TestBudgetThresholdEventsDeliveryAndBreakdown(t *testing.T) {
	f := newBudgetFixture(t, "alerts", 2)
	ctx := context.Background()
	f.h.Exec(t, `UPDATE users SET email = 'owner@corp.test' WHERE id = $1`, f.users[0])
	f.h.Exec(t, `UPDATE users SET email = 'dev@tokamak.local' WHERE id = $1`, f.users[1])
	f.h.Exec(t, `INSERT INTO team_members (public_id, team_id, user_id, role) VALUES ('tm_alerts_dev', $1, $2, 'member')`, f.team, f.users[1])

	name := "Opus research"
	created, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{
		Name: &name, ScopeKind: usagelimits.ScopeTeam, ScopeID: &f.team, OrganizationID: &f.org, WindowKind: usagelimits.WindowCalendarMonth,
		ModelPatterns: []string{"anthropic/claude-opus-*"}, LimitUSD: usd("10"), Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	})
	require.NoError(t, err)
	require.Equal(t, []int64{50, 80, 100}, []int64(created.Policy.AlertThresholds), "the database default reaches the struct")
	policyID := created.Policy.ID

	subject := usagelimits.Subject{UserID: f.users[1], OrganizationID: &f.org, TeamID: &f.team}
	spend := func(cost string, model string) {
		res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: subject, Match: usagelimits.Match{Model: model}, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}})
		require.NoError(t, err)
		require.NotNil(t, res.ReservationGroupID)
		f.h.Exec(t, `INSERT INTO token_usage (user_id, model, provider, estimated_cost_usd, organization_id, team_id, usage_limit_reservation_group_id) VALUES ($1, $2, 'Jan Router', $3, $4, $5, $6)`,
			strconv.FormatUint(uint64(f.users[1]), 10), model, cost, f.org, f.team, *res.ReservationGroupID)
		require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}))
	}
	spend("4", "anthropic/claude-opus-5-5")
	require.Equal(t, int64(0), f.h.QueryInt(t, `SELECT count(*) FROM budget_events`))
	spend("1.5", "anthropic/claude-opus-4-8") // 5.5 of 10: crosses 50%
	spend("3", "anthropic/claude-opus-5-5")   // 8.5 of 10: crosses 80%
	spend("0.5", "anthropic/claude-opus-5-5") // 9: nothing new
	require.Equal(t, "50,80", f.h.QueryStr(t, `SELECT string_agg(threshold::text, ',' ORDER BY threshold) FROM budget_events WHERE policy_id=$1`, policyID))
	require.Equal(t, int64(2), f.h.QueryInt(t, `SELECT count(*) FROM notification_outbox WHERE status='pending'`))
	require.Equal(t, "usd|8.500000000000|10.000000000000", f.h.QueryStr(t, `SELECT dimension||'|'||used::text||'|'||limit_value::text FROM budget_events WHERE threshold=80`))

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := budgetalertrepo.NewRepository(transaction.NewDatabase(gdb))
	mailer := &recordingMailer{}
	alerts := budgetalerts.NewService(repo, mailer, "http://localhost:13001", zerolog.Nop())
	n, err := alerts.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.ElementsMatch(t, []string{"owner@corp.test", "dev@tokamak.local", "owner@corp.test", "dev@tokamak.local"}, mailer.to)
	require.Equal(t, int64(2), f.h.QueryInt(t, `SELECT count(*) FROM notification_outbox WHERE status='delivered'`))
	n, err = alerts.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "delivered rows are not sent again")

	events, err := alerts.ListEvents(ctx, policyID)
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, 80, events[0].Threshold, "newest first")
	require.Len(t, events[0].Deliveries, 2)
	for _, d := range events[0].Deliveries {
		require.Equal(t, budgetalerts.StatusSent, d.Status)
	}

	breakdown, err := f.svc.Breakdown(ctx, *created.Policy, time.Now())
	require.NoError(t, err)
	require.Len(t, breakdown.ByMember, 1)
	require.Equal(t, int64(4), breakdown.ByMember[0].Requests)
	require.True(t, breakdown.ByMember[0].SpendUSD.Equal(decimal.NewFromInt(9)), breakdown.ByMember[0].SpendUSD.String())
	require.Len(t, breakdown.ByModel, 2)
	require.Equal(t, "anthropic/claude-opus-5-5", breakdown.ByModel[0].Model)
	require.True(t, breakdown.ByModel[0].SpendUSD.Equal(decimal.RequireFromString("7.5")))
	own, err := f.svc.OwnSpend(ctx, *created.Policy, f.users[0], time.Now())
	require.NoError(t, err)
	require.True(t, own.IsZero(), "the owner spent nothing in this budget")
}

// Without a mail transport the event is still recorded and every recipient's
// delivery is logged as skipped, so the budget page can say why nobody was told.
func TestBudgetAlertWithoutEmailIsLoggedSkipped(t *testing.T) {
	f := newBudgetFixture(t, "noemail", 1)
	ctx := context.Background()
	f.h.Exec(t, `UPDATE users SET email = 'owner@corp.test' WHERE id = $1`, f.users[0])
	thresholds := []int64{100}
	_, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowCalendarMonth,
		LimitUSD: usd("1"), AlertThresholds: thresholds, Enabled: true, EnforcementMode: usagelimits.EnforcementObserve})
	require.NoError(t, err)
	res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd("2")}})
	require.NoError(t, err, "track-only budgets never refuse")
	require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd("2")}))
	// Replaying the settlement is a no-op for the event as for the usage.
	require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd("2")}))
	require.Equal(t, int64(1), f.h.QueryInt(t, `SELECT count(*) FROM budget_events`))

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	alerts := budgetalerts.NewService(budgetalertrepo.NewRepository(transaction.NewDatabase(gdb)), nil, "", zerolog.Nop())
	_, err = alerts.DispatchOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, "owner@corp.test|skipped", f.h.QueryStr(t, `SELECT recipient||'|'||status FROM notification_deliveries`))
	require.Equal(t, "delivered", f.h.QueryStr(t, `SELECT status FROM notification_outbox`))
}

// An alert that cannot be recorded never costs the settlement: the savepoint
// rolls back the event alone, and the usage still lands in the window.
func TestBudgetAlertFailureNeverBlocksSettlement(t *testing.T) {
	f := newBudgetFixture(t, "alertfail", 1)
	ctx := context.Background()
	_, err := f.svc.CreatePolicy(ctx, &usagelimits.Policy{ScopeKind: usagelimits.ScopeOrganization, ScopeID: &f.org, WindowKind: usagelimits.WindowCalendarMonth,
		LimitUSD: usd("1"), Enabled: true, EnforcementMode: usagelimits.EnforcementObserve})
	require.NoError(t, err)
	f.h.Exec(t, `ALTER TABLE notification_outbox RENAME TO notification_outbox_gone`)
	t.Cleanup(func() { f.h.Exec(t, `ALTER TABLE IF EXISTS notification_outbox_gone RENAME TO notification_outbox`) })
	res, err := f.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{Subject: usagelimits.Subject{UserID: f.users[0], OrganizationID: &f.org}, Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd("0.9")}})
	require.NoError(t, err)
	require.NoError(t, f.svc.FinalizeReservationGroup(ctx, *res.ReservationGroupID, usagelimits.Amount{Requests: 1, CostUSD: *usd("0.9")}))
	require.Equal(t, "0.900000000000", f.h.QueryStr(t, `SELECT used_cost_usd::text FROM usage_limit_windows`))
	require.Equal(t, int64(0), f.h.QueryInt(t, `SELECT count(*) FROM budget_events`), "the event rolled back with its outbox row")
	require.Equal(t, "finalized", f.h.QueryStr(t, `SELECT status FROM usage_limit_reservations`))
}

// The dispatcher's lease is a compare-and-set on next_attempt_at: Renew moves
// it only while it is still the value this dispatcher set, so a dispatcher
// whose lease lapsed and was claimed by another one stops instead of sending
// the alert a second time.
func TestBudgetAlertLeaseRenewIsCompareAndSet(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	ctx := context.Background()
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := budgetalertrepo.NewRepository(transaction.NewDatabase(gdb))

	held := time.Now().Add(5 * time.Minute).Truncate(time.Microsecond)
	var id int64
	require.NoError(t, gdb.Raw(`INSERT INTO notification_outbox (kind, next_attempt_at) VALUES ('budget.threshold', ?) RETURNING id`, held).Scan(&id).Error)

	renewed := held.Add(time.Minute)
	ok, err := repo.Renew(ctx, id, held, renewed)
	require.NoError(t, err)
	require.True(t, ok, "the holder renews its own lease")

	ok, err = repo.Renew(ctx, id, held, renewed.Add(time.Minute))
	require.NoError(t, err)
	require.False(t, ok, "a stale lease does not renew")

	// Another dispatcher claims the row after the lease lapsed.
	require.NoError(t, gdb.Exec(`UPDATE notification_outbox SET next_attempt_at = ? WHERE id = ?`, renewed.Add(2*time.Minute), id).Error)
	ok, err = repo.Renew(ctx, id, renewed, renewed.Add(time.Minute))
	require.NoError(t, err)
	require.False(t, ok, "the first dispatcher finds the row taken over")

	require.NoError(t, repo.Complete(ctx, id, "delivered", time.Now()))
	ok, err = repo.Renew(ctx, id, renewed.Add(2*time.Minute), renewed.Add(3*time.Minute))
	require.NoError(t, err)
	require.False(t, ok, "a closed row cannot be renewed")
}
