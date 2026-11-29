package clientsessionsrepo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

// The production wrapper must not leak its planner setting to a pooled
// connection, whether the read commits or fails.
func TestInsightsEventsCustomPlanDoesNotLeakPostgres(test *testing.T) {
	db := sessionsTestDB(test)
	pool, err := db.DB()
	require.NoError(test, err)
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(test, db.WithContext(ctx).Exec("SET plan_cache_mode = force_generic_plan").Error)
	repository := &Repository{db: db}
	where, args := scopeSQL(tokenusage.AnalyticsScope{}, "s")
	args = append([]interface{}{time.Now().Add(-time.Hour), time.Now()}, args...)
	var out clientsessions.Insights
	require.NoError(test, repository.insightsEventsCustomPlan(ctx, where, args, &out))
	var mode string
	require.NoError(test, db.WithContext(ctx).Raw("SHOW plan_cache_mode").Scan(&mode).Error)
	require.Equal(test, "force_generic_plan", mode, "committed read leaked its planner setting")
	cancelled, stop := context.WithCancel(ctx)
	stop()
	require.Error(test, repository.insightsEventsCustomPlan(cancelled, where, args, &out))
	require.NoError(test, db.WithContext(ctx).Raw("SHOW plan_cache_mode").Scan(&mode).Error)
	require.Equal(test, "force_generic_plan", mode, "failed read leaked its planner setting")
}
