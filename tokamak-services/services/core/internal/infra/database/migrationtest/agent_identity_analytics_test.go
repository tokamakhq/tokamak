package migrationtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/clientsessionsrepo"
	"tokamak/core/internal/infra/database/repository/insightsummaryrepo"
	"tokamak/core/internal/infra/database/repository/orgcredentialrepo"
	"tokamak/core/internal/infra/database/repository/persondirectoryrepo"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/repository/usagereportrepo"
	"tokamak/core/internal/infra/database/repository/userrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// TestAgentIdentityAcrossAnalytics drives an organization's agent (a
// service-account backing principal) through every per-member
// surface against a real schema: usage analytics, the scoped member list,
// the BYOK split, the monthly report, a budget breakdown and the directory
// stats name it and mark it as an agent (never as a nameless person), and
// Insights leave it out.
func TestAgentIdentityAcrossAnalytics(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	for _, stmt := range []string{
		`INSERT INTO organizations (id, public_id, name, slug) VALUES (5, 'org_acme', 'Acme', 'acme')`,
		`INSERT INTO users (id, issuer, subject, email, name) VALUES (9, 't', 'u9', 'ada@acme.test', 'Ada')`,
		// Mirrored before the name claim existed: named by its sa_… id.
		`INSERT INTO users (id, issuer, subject, auth_provider, name) VALUES (50, 'tokamak-gateway', '50', 'service_account', 'sa_0123456789abcdef0123')`,
		`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES ('om_ada', 5, 9, 'owner')`,
	} {
		_, err := h.DB.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	ctx := context.Background()

	// The agent's next request renames its row; a person's row is never
	// touched by the same call.
	users := userrepo.NewUserGormRepository(gdb)
	require.NoError(t, users.RenameServicePrincipal(ctx, 50, "invoice-reader"))
	require.NoError(t, users.RenameServicePrincipal(ctx, 9, "invoice-reader"))
	require.Equal(t, "invoice-reader", h.QueryStr(t, `SELECT name FROM users WHERE id = 50`))
	require.Equal(t, "Ada", h.QueryStr(t, `SELECT name FROM users WHERE id = 9`))

	day := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	base := day.Add(9 * time.Hour)
	org5 := int64(5)
	orgKey := "org_key"
	groupPerson, groupAgent := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	inserted, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		{UserID: "9", OrganizationID: &org5, Model: "vendor/alpha", Provider: "prov-a", PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
			EstimatedCostUSD: decimal.NewFromFloat(1), RequestID: strPtr("ai_1"), Source: "proxy", CreatedAt: base, UsageLimitReservationGroupID: &groupPerson},
		{UserID: "50", OrganizationID: &org5, Model: "vendor/alpha", Provider: "prov-a", PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30,
			EstimatedCostUSD: decimal.NewFromFloat(2), RequestID: strPtr("ai_2"), Source: "proxy", CreatedAt: base.Add(time.Hour),
			CredentialSource: &orgKey, UsageLimitReservationGroupID: &groupAgent},
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), inserted)

	window := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: uintPtr(5)}, StartDate: day, EndDate: day.Add(24 * time.Hour)}

	t.Run("usage analytics member rows name and mark the agent", func(t *testing.T) {
		rows, total, err := repo.GetAnalyticsBreakdown(ctx, window, tokenusage.BreakdownUser, tokenusage.BreakdownSortCost, 25, 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		byKey := map[string]tokenusage.BreakdownRow{}
		for _, r := range rows {
			byKey[r.Key] = r
		}
		require.Equal(t, "invoice-reader", byKey["50"].Label)
		require.Equal(t, tokenusage.PrincipalKindAgent, byKey["50"].PrincipalKind)
		require.Equal(t, "ada@acme.test", byKey["9"].Label)
		require.Empty(t, byKey["9"].PrincipalKind)

		totals, err := repo.GetAnalyticsTotals(ctx, window)
		require.NoError(t, err)
		require.Equal(t, int64(1), totals.ActiveUsers, "active members are people")
		require.Equal(t, int64(1), totals.ActiveAgents)
		require.Equal(t, int64(2), totals.RequestCount, "an agent's usage stays in the totals")

		models, _, err := repo.GetAnalyticsBreakdown(ctx, window, tokenusage.BreakdownModel, tokenusage.BreakdownSortCost, 25, 0)
		require.NoError(t, err)
		require.Empty(t, models[0].PrincipalKind, "only member rows have a principal")
	})

	t.Run("scoped member list names the agent", func(t *testing.T) {
		orgID := uint(5)
		members, total, err := repo.GetScopedMemberUsage(ctx, tokenusage.ScopeFilter{OrganizationID: &orgID}, day, day.Add(24*time.Hour), 25, 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		byID := map[string]tokenusage.UserUsageDetail{}
		for _, m := range members {
			byID[m.UserID] = m
		}
		require.Equal(t, "invoice-reader", byID["50"].Name)
		require.Equal(t, "agent", byID["50"].PrincipalKind)
		require.Empty(t, byID["50"].Email)
		require.Equal(t, "ada@acme.test", byID["9"].Email)
		require.Empty(t, byID["9"].PrincipalKind)
	})

	t.Run("BYOK member split marks the agent", func(t *testing.T) {
		rows, err := orgcredentialrepo.NewPostgresRepository(gdb).MemberUsage(ctx, 5, day, day.Add(24*time.Hour), 20)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.Equal(t, "50", rows[0].UserID, "still ordered by usage cost")
		require.True(t, rows[0].Agent)
		require.Equal(t, "invoice-reader", rows[0].AgentName)
		require.Equal(t, int64(1), rows[0].ViaKeyRequests)
		require.False(t, rows[1].Agent)
		require.Empty(t, rows[1].AgentName)
	})

	t.Run("monthly report counts people and agents apart", func(t *testing.T) {
		rr := usagereportrepo.NewRepository(transaction.NewDatabase(gdb))
		start, end := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		totals, err := rr.Totals(ctx, 5, start, end)
		require.NoError(t, err)
		require.Equal(t, int64(1), totals.ActiveMembers, "the roster has no agents, so neither does the active count")
		require.Equal(t, int64(1), totals.ActiveAgents)
		require.Equal(t, int64(2), totals.Requests)
		members, err := rr.Members(ctx, 5, start, end)
		require.NoError(t, err)
		require.Len(t, members, 2)
		for _, m := range members {
			require.Equal(t, m.UserID == "50", m.Agent, m.UserID)
			if m.Agent {
				require.Equal(t, "invoice-reader", m.Name)
			}
		}
	})

	t.Run("budget breakdown marks the agent", func(t *testing.T) {
		h.Exec(t, `INSERT INTO usage_limit_policies (id, scope_kind, scope_id, window_seconds, limit_requests) VALUES (70, 'organization', 5, 86400, 100)`)
		h.Exec(t, `INSERT INTO usage_limit_windows (id, policy_id, subject_key, window_start, window_end) VALUES (71, 70, 'org:5', $1, $2)`, day, day.Add(24*time.Hour))
		h.Exec(t, `INSERT INTO usage_limit_reservations (group_id, policy_id, window_id, status, actual_cost_usd) VALUES ($1, 70, 71, 'finalized', 1), ($2, 70, 71, 'finalized', 2)`, groupPerson, groupAgent)
		lr := usagelimitsrepo.NewRepository(transaction.NewDatabase(gdb))
		var policy usagelimits.Policy
		policy.ID, policy.WindowSeconds = 70, 86400
		rows, err := lr.SpendRows(ctx, policy, day, day.Add(12*time.Hour), nil)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		for _, r := range rows {
			if r.UserID == "50" {
				require.Equal(t, "invoice-reader", r.Name)
				require.Equal(t, "agent", r.PrincipalKind)
			} else {
				require.Equal(t, "Ada", r.Name)
				require.Empty(t, r.PrincipalKind)
			}
		}
	})

	t.Run("insights leave the agent out", func(t *testing.T) {
		h.Exec(t, `INSERT INTO client_sessions (id, organization_id, user_id, client_name, session_id, started_at, last_seen_at, prompts)
		           VALUES (repeat('p', 64), 5, 9, 'claude-code', 's1', $1, $2, 3), (repeat('a', 64), 5, 50, 'api', 's2', $1, $2, 7)`, base, base.Add(30*time.Minute))
		cs := clientsessionsrepo.NewRepository(gdb)
		sessions, total, err := cs.List(ctx, window, clientsessions.ListOptions{Limit: 50}, base.Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, int64(1), total)
		require.Len(t, sessions, 1)
		require.Equal(t, uint(9), sessions[0].UserID)

		members, err := cs.Members(ctx, window, 0, base.Add(time.Hour))
		require.NoError(t, err)
		require.Len(t, members, 1)
		require.Equal(t, uint(9), members[0].UserID)

		totals, _, err := cs.Totals(ctx, window)
		require.NoError(t, err)
		require.Equal(t, int64(1), totals.Sessions)
		require.Equal(t, int64(3), totals.Prompts)
		require.Equal(t, int64(1), totals.MembersWithTelemetry)

		got, err := cs.Get(ctx, tokenusage.AnalyticsScope{OrganizationID: uintPtr(5)}, strings.Repeat("a", 64), base)
		require.NoError(t, err)
		require.Nil(t, got, "an agent's session is not an Insights session")

		digest, err := insightsummaryrepo.NewRepository(gdb).SessionsForDigest(ctx, insightsummary.DigestRequest{
			OrganizationID: 5, ScopeKind: insightsummary.ScopeOrg, Start: day, End: day.Add(24 * time.Hour)})
		require.NoError(t, err)
		require.Len(t, digest, 1, "the digest never names an agent as a person")
		require.Equal(t, "Ada", digest[0].UserName)
	})

	t.Run("directory stats count the people it lists", func(t *testing.T) {
		stats, err := persondirectoryrepo.New(gdb).Stats(ctx, base.Add(time.Hour))
		require.NoError(t, err)
		people := h.QueryInt(t, `SELECT count(*) FROM users WHERE deleted_at IS NULL AND auth_provider IS DISTINCT FROM 'service_account'`)
		require.Equal(t, people, stats.Total)
	})
}
