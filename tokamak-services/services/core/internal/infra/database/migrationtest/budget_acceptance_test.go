package migrationtest

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/budgetalertrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/notifymail"
)

func TestBudgetSevenDayOpusTeamAcceptance(t *testing.T) {
	fixture := newBudgetFixture(t, "acceptance", 2)
	ctx := context.Background()
	fixture.h.Exec(t, `UPDATE users SET email = 'owner@example.invalid' WHERE id = $1`, fixture.users[0])
	fixture.h.Exec(t, `UPDATE users SET email = 'member@example.invalid' WHERE id = $1`, fixture.users[1])
	fixture.h.Exec(t, `INSERT INTO team_members (public_id,team_id,user_id,role) VALUES ('tm_acceptance',$1,$2,'member')`, fixture.team, fixture.users[1])
	days := 7
	name := "Synthetic Opus seven-day team budget"
	policy := &usagelimits.Policy{
		Name: &name, ScopeKind: usagelimits.ScopeTeam, ScopeID: &fixture.team,
		OrganizationID: &fixture.org, WindowKind: usagelimits.WindowRolling,
		RollingDays: &days, TimeZone: "UTC", ModelPatterns: []string{"anthropic/claude-opus-*"},
		LimitUSD: usd("10"), Enabled: true, EnforcementMode: usagelimits.EnforcementBlock,
	}
	created, err := fixture.svc.CreatePolicy(ctx, policy)
	require.NoError(t, err)
	subject := usagelimits.Subject{UserID: fixture.users[1], OrganizationID: &fixture.org, TeamID: &fixture.team}
	for _, cost := range []string{"5", "3", "2"} {
		amount := usagelimits.Amount{Requests: 1, CostUSD: *usd(cost)}
		result, reserveErr := fixture.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{
			Subject: subject, Match: usagelimits.Match{Model: "anthropic/claude-opus-5-5"}, Amount: amount,
		})
		require.NoError(t, reserveErr)
		require.NotNil(t, result.ReservationGroupID)
		require.NoError(t, fixture.svc.FinalizeReservationGroup(ctx, *result.ReservationGroupID, amount))
	}
	_, err = fixture.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{
		Subject: subject, Match: usagelimits.Match{Model: "anthropic/claude-opus-5-5"},
		Amount: usagelimits.Amount{Requests: 1, CostUSD: *usd("0.01")},
	})
	var breach *usagelimits.LimitExceededError
	require.ErrorAs(t, err, &breach)
	require.Equal(t, "50,80,100", fixture.h.QueryStr(t, `SELECT string_agg(threshold::text, ',' ORDER BY threshold) FROM budget_events WHERE policy_id=$1`, created.Policy.ID))
	for _, other := range []usagelimits.CheckRequest{
		{Subject: subject, Match: usagelimits.Match{Model: "anthropic/claude-sonnet-5"}, Amount: usagelimits.Amount{Requests: 1}},
		{Subject: usagelimits.Subject{UserID: fixture.users[1], OrganizationID: &fixture.org}, Match: usagelimits.Match{Model: "anthropic/claude-opus-5-5"}, Amount: usagelimits.Amount{Requests: 1}},
	} {
		result, checkErr := fixture.svc.CheckAndReserve(ctx, other)
		require.NoError(t, checkErr)
		require.Empty(t, result.Decisions)
	}
	unknown := *policy
	unknown.ModelIDs = []string{"opus-does-not-exist"}
	_, err = fixture.svc.CreatePolicy(ctx, &unknown)
	_, rejected := usagelimits.IsUnknownModels(err)
	require.True(t, rejected, "unknown models must be refused: %v", err)

	database, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	connection, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	var mailer budgetalerts.Mailer = &recordingMailer{}
	if address := os.Getenv("TOKAMAK_BUDGET_TEST_SMTP_ADDR"); address != "" {
		host, portText, splitErr := net.SplitHostPort(address)
		require.NoError(t, splitErr)
		ip := net.ParseIP(host)
		require.True(t, ip != nil && ip.IsLoopback(), "acceptance mail requires a numeric loopback IP literal such as 127.0.0.1 or ::1, not localhost or other hostnames")
		port, parseErr := strconv.Atoi(portText)
		require.NoError(t, parseErr)
		mailer, err = notifymail.New(notifymail.Config{Host: host, Port: port, From: "Tokamak synthetic QA <budgets@example.invalid>"})
		require.NoError(t, err)
	}
	repository := budgetalertrepo.NewRepository(transaction.NewDatabase(database))
	alerts := budgetalerts.NewService(repository, mailer, "http://127.0.0.1:3127", zerolog.Nop())
	mailCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	count, err := alerts.DispatchOnce(mailCtx)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	events, err := alerts.ListEvents(ctx, created.Policy.ID)
	require.NoError(t, err)
	require.Len(t, events, 3)
	for _, event := range events {
		require.Len(t, event.Deliveries, 2)
		for _, delivery := range event.Deliveries {
			require.Equal(t, budgetalerts.StatusSent, delivery.Status)
		}
	}
	count, err = alerts.DispatchOnce(mailCtx)
	require.NoError(t, err)
	require.Zero(t, count)
}
