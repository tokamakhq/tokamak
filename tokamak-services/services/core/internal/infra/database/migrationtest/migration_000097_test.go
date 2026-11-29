package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func Test000097SettlementEvidenceSurvivesFailureAndFinalizerReplaysOnce(t *testing.T) {
	s := newSettlementStack(t)
	s.h.MigrateTo(t, baselineVersion)
	ctx := context.Background()
	settler := billingsettle.NewSettler(billingsettle.Deps{
		Attempts: s.attempts, UOW: s.uow, Resolutions: s.settle, Observations: s.settle,
		Evidence: s.settle, Usage: usageWriter{svc: tokenusage.NewService(tokenusagerepo.NewTokenUsageGormRepository(s.gdb))}, Limits: &noopLimits{}, Outbox: s.outbox,
		Breaker: breakerTripper{b: s.breaker}, Clock: s.clock,
	}, zerolog.Nop())
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "1")
	req := billingsettle.SettleRequest{Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("0.197193750000"), ServingProvider: "openai",
		Now: s.clock.Now().Add(952 * time.Nanosecond),
	}
	// PostgreSQL refuses ALTER TYPE while an UPDATE OF trigger references the
	// column. Recreate every such trigger (the run link, the late-cost
	// promotion invalidation, and whatever a later migration adds) around this
	// fixture-only historical schema simulation.
	alterCostType := func(typ string) {
		var names, definitions []string
		func() {
			rows, err := s.h.DB.Query(`SELECT tgname, pg_get_triggerdef(oid) FROM pg_trigger
			WHERE tgrelid='token_usage'::regclass AND NOT tgisinternal AND pg_get_triggerdef(oid) LIKE '%estimated_cost_usd%' ORDER BY tgname`)
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var name, definition string
				require.NoError(t, rows.Scan(&name, &definition))
				names = append(names, name)
				definitions = append(definitions, definition)
			}
			require.NoError(t, rows.Err())
		}()
		require.NotEmpty(t, names, "the run-link trigger must exist at this schema version")
		for _, name := range names {
			s.h.Exec(t, `DROP TRIGGER `+name+` ON token_usage`)
		}
		s.h.Exec(t, `ALTER TABLE token_usage ALTER COLUMN estimated_cost_usd TYPE `+typ)
		for _, definition := range definitions {
			s.h.Exec(t, definition)
		}
	}
	// Reproduce staging's six-decimal usage column after evidence storage exists.
	alterCostType("numeric(24,6)")
	saved, err := settler.Remember(ctx, req)
	require.NoError(t, err)
	_, err = settler.Settle(ctx, saved)
	require.ErrorContains(t, err, "AT-30")
	require.EqualValues(t, 1, s.h.QueryInt(t, `SELECT count(*) FROM billing_settlement_evidence`))
	resolution, err := s.settle.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, resolution, "the whole accounting transaction must roll back")
	// A retry cannot overwrite the original observation with a different amount.
	req.Observed = e2eObserved("0.9")
	saved, err = settler.Remember(ctx, req)
	require.NoError(t, err)
	require.True(t, saved.Observed.RatedActual.Equal(decimal.RequireFromString("0.19719375")))
	require.Error(t, s.uow.Within(ctx, func(tx context.Context) error {
		_, err := settler.Remember(tx, req)
		return err
	}), "an ambient rollback must never erase recovery evidence")
	// Apply the forward fix, then let the ordinary fenced recovery worker finish.
	alterCostType("numeric(24,12)")
	s.clock.at = s.clock.at.Add(12 * time.Minute)
	finalizer := billingsettle.NewFinalizer(settler, s.attempts, s.attempts, nil, s.clock,
		billingsettle.FinalizerConfig{}, zerolog.Nop())
	out, err := finalizer.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, out.Settled)
	require.Zero(t, out.Failed)
	resolution, err = s.settle.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.True(t, resolution.Money.CustomerCharge.Equal(decimal.RequireFromString("0.19719375")))
	_, err = finalizer.Sweep(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, s.h.QueryInt(t, `SELECT count(*) FROM token_usage`))
	_, err = settler.Settle(ctx, saved)
	require.ErrorIs(t, err, billingsettle.ErrFencedOut, "a late worker cannot reuse its old fence")
	require.EqualValues(t, 1, s.h.QueryInt(t, `SELECT count(*) FROM billing_settlement_resolutions`))
	exposure, err := s.attempts.Outstanding(ctx, a.BillingSubjectID)
	require.NoError(t, err)
	require.Zero(t, exposure.Count, "the settled request stops consuming the admission cap")
	delivery, err := s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.Delivered)
	_, err = s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, s.peer.deliveries, "replay produces only one billing delivery")
}
