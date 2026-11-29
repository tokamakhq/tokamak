package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// TestBatchInsertStoresRoutingDecisionAsAnObject: record_usage_batch's
// jsonb_to_recordset stores whatever JSON value the payload carries, and the
// batch payload used to carry routing_decision as a JSON string — so every row
// held a jsonb STRING of escaped JSON and `routing_decision -> 'model_route'`
// matched nothing. The document must arrive, and stay, an object.
func TestBatchInsertStoresRoutingDecisionAsAnObject(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)

	doc := `{"policy_version":"request-quote-v1","model_route":{"requested":"tokamak/auto","model":"acme/small","tier":"fast","reason":"classified"}}`
	org := int64(0)
	inserted, err := repo.CreateBatchWithRollups(context.Background(), []*tokenusage.TokenUsage{{
		UserID: "77", Model: "acme/small", Provider: "acme", OrganizationID: &org,
		PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, EstimatedCostUSD: decimal.NewFromFloat(0.01),
		Source: "proxy", RoutingDecision: &doc, CreatedAt: time.Now().UTC(),
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted)
	require.Equal(t, "object", h.QueryStr(t, `SELECT jsonb_typeof(routing_decision) FROM token_usage WHERE model = 'acme/small'`))
	require.Equal(t, "fast", h.QueryStr(t, `SELECT routing_decision -> 'model_route' ->> 'tier' FROM token_usage WHERE model = 'acme/small'`))
}
