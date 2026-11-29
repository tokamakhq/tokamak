package userrepo

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func TestRenameServicePrincipalOnlyUpdatesAgentLabel(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "names_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		raw, closeErr := db.DB()
		if closeErr == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	repo := NewUserGormRepository(db)
	ctx := context.Background()
	oldName := "Agent sa_00000000000000000001"
	for _, principal := range []struct {
		id       uint
		provider string
	}{{4001, "service_account"}, {4002, "jwt"}} {
		_, err := repo.ProvisionByID(ctx, &user.User{ID: principal.id, AuthProvider: principal.provider, Issuer: "names-test", Subject: fmt.Sprint(principal.id), Name: &oldName})
		require.NoError(t, err)
	}
	usageRepo := tokenusagerepo.NewTokenUsageGormRepository(db)
	start := time.Now().UTC().Truncate(24 * time.Hour)
	end := start.Add(24 * time.Hour)
	cost := decimal.RequireFromString("0.000012345678")
	for _, orgID := range []int64{901, 902} {
		require.NoError(t, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (?, ?, ?, ?)`, orgID, fmt.Sprintf("org_names_%d", orgID), "Names", fmt.Sprintf("names-%d", orgID)).Error)
		_, err := usageRepo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{{
			UserID: "4001", OrganizationID: &orgID, Model: "sample-model", Provider: "sample-provider",
			PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30, EstimatedCostUSD: cost, Source: "proxy", CreatedAt: start.Add(time.Hour),
		}})
		require.NoError(t, err)
	}
	for _, id := range []uint{4001, 4002, 4999} {
		require.NoError(t, repo.RenameServicePrincipal(ctx, id, "review-bot"))
	}
	agent, err := repo.FindByID(ctx, 4001)
	require.NoError(t, err)
	require.Equal(t, "review-bot", *agent.Name)
	person, err := repo.FindByID(ctx, 4002)
	require.NoError(t, err)
	require.Equal(t, oldName, *person.Name)
	var before, after time.Time
	require.NoError(t, db.Raw("SELECT updated_at FROM users WHERE id = 4001").Scan(&before).Error)
	require.NoError(t, repo.RenameServicePrincipal(ctx, 4001, "review-bot"))
	require.NoError(t, db.Raw("SELECT updated_at FROM users WHERE id = 4001").Scan(&after).Error)
	require.Equal(t, before, after)
	missing, err := repo.FindByID(ctx, 4999)
	require.NoError(t, err)
	require.Nil(t, missing)
	orgID := uint(901)
	for _, scope := range []tokenusage.AnalyticsScope{{OrganizationID: &orgID}, {OrganizationID: &orgID, AgentID: tokenusage.UnattributedBreakdownKey}} {
		rows, total, err := usageRepo.GetAnalyticsBreakdown(ctx, tokenusage.AnalyticsQuery{Scope: scope, StartDate: start, EndDate: end}, tokenusage.BreakdownUser, tokenusage.BreakdownSortCost, 25, 0)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)
		require.Equal(t, "review-bot", rows[0].Label)
		require.Equal(t, "agent", rows[0].PrincipalKind)
		require.EqualValues(t, 1, rows[0].RequestCount)
		require.True(t, cost.Equal(rows[0].EstimatedCostUSD))
	}
	members, total, err := usageRepo.GetScopedMemberUsage(ctx, tokenusage.ScopeFilter{OrganizationID: &orgID}, start, end, 25, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, members, 1)
	require.Equal(t, "review-bot", members[0].Name)
	require.Equal(t, "agent", members[0].PrincipalKind)
	require.EqualValues(t, 1, members[0].RequestCount)
	require.True(t, cost.Equal(members[0].EstimatedCostUSD))
}
