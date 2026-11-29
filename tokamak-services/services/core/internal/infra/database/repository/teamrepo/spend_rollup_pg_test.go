package teamrepo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func TestDepartmentSpendRollupPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	ctx := context.Background()
	orgID, userID := seedOrgAndUser(t, db)
	kind := systemTeamKind(t, repo)
	create := func(name string, parent *team.Team) *team.Team {
		t.Helper()
		entity := &team.Team{PublicID: "team_rollup_" + name, OrganizationID: orgID, Name: name, Slug: name, KindID: kind}
		if parent != nil {
			entity.ParentID = &parent.ID
			entity.AncestorIDs = []uint{parent.ID}
		}
		if err := repo.CreateTeam(ctx, entity); err != nil {
			t.Fatal(err)
		}
		return entity
	}
	department := create("department", nil)
	first := create("first", department)
	second := create("second", department)
	outside := create("outside", nil)
	when := time.Date(2026, 10, 1, 12, 0, 1, 0, time.UTC)
	usage := tokenusagerepo.NewTokenUsageGormRepository(db)
	organizationID := int64(orgID)
	for _, fact := range []struct {
		teamID uint
		cost   string
	}{{department.ID, "0.1"}, {first.ID, "1.230000000001"}, {second.ID, "4.56"}, {outside.ID, "100"}} {
		teamID := int64(fact.teamID)
		inserted, err := usage.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{{
			UserID: fmt.Sprint(userID), OrganizationID: &organizationID, TeamID: &teamID,
			Model: "synthetic", Provider: "synthetic", CreatedAt: when,
			EstimatedCostUSD: decimal.RequireFromString(fact.cost), PromptTokens: 1,
			CompletionTokens: 1, TotalTokens: 2, Source: "proxy",
		}})
		require.NoError(t, err)
		require.EqualValues(t, 1, inserted)
	}
	service := team.NewService(repo, nil)
	check := func(descendants bool, want string, requests int64) {
		t.Helper()
		scope := tokenusage.AnalyticsScope{OrganizationID: &orgID, TeamID: &department.ID}
		if descendants {
			ids, err := service.SubtreeIDs(ctx, orgID, department.ID)
			if err != nil {
				t.Fatal(err)
			}
			scope.TeamIDs = ids
		}
		for _, window := range []struct {
			name       string
			start, end time.Time
		}{
			{"raw", when.Add(-time.Second), when.Add(time.Second)},
			{"five-minute", when.Truncate(5 * time.Minute), when.Truncate(5 * time.Minute).Add(5 * time.Minute)},
			{"daily", when.Truncate(24 * time.Hour), when.Truncate(24 * time.Hour).Add(24 * time.Hour)},
		} {
			totals, err := usage.GetAnalyticsTotals(ctx, tokenusage.AnalyticsQuery{Scope: scope, StartDate: window.start, EndDate: window.end})
			require.NoError(t, err)
			if !totals.EstimatedCostUSD.Equal(decimal.RequireFromString(want)) || totals.RequestCount != requests {
				t.Fatalf("window=%s descendants=%v totals=%+v, want cost=%s requests=%d", window.name, descendants, totals, want, requests)
			}
		}
	}
	check(false, "0.1", 1)
	check(true, "5.890000000001", 3)
	var foreignOrgID uint
	require.NoError(t, db.Raw(`INSERT INTO organizations (public_id,name,slug,is_default) VALUES ('org_foreign','Foreign fixture','foreign-fixture',false) RETURNING id`).Scan(&foreignOrgID).Error)
	_, err := service.SubtreeIDs(ctx, foreignOrgID, department.ID)
	var refusal *platformerrors.PlatformError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, platformerrors.ErrorTypeNotFound, refusal.Type)
	moved, err := service.MoveTeam(ctx, orgID, second.ID, &outside.ID)
	require.NoError(t, err)
	require.Equal(t, []uint{outside.ID}, moved.AncestorIDs)
	check(true, "1.330000000001", 2)
	var unchanged int64
	if err := db.Raw(`SELECT COUNT(*) FROM token_usage WHERE team_id = ? AND estimated_cost_usd = 4.56`, second.ID).Scan(&unchanged).Error; err != nil || unchanged != 1 {
		t.Fatalf("move rewrote recorded attribution: count=%d err=%v", unchanged, err)
	}
}
