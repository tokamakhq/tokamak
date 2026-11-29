package migrationtest

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/infra/database/repository/billingsettlerepo"
	"tokamak/core/internal/infra/database/transaction"

	"github.com/stretchr/testify/require"
)

func TestUsageHistorySharedCursorLockRetryAndWrap(t *testing.T) {
	s := newSettlementStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	other := billingsettlerepo.NewPostgresRepository(transaction.NewDatabase(s.gdb))
	require.NoError(t, s.settle.HistoricalPage(ctx, 2, func(rows []billingsettle.SettledRow) error {
		require.Empty(t, rows)
		return nil
	}))
	var expected []string
	var attempts []*billingattempt.Attempt
	for i := 0; i < 5; i++ {
		attempts = append(attempts, s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000"))
	}
	// now() is transaction-stable: these state transitions really share a
	// timestamp, exercising the SQL UUID tie breaker across page boundaries.
	require.NoError(t, s.uow.Within(ctx, func(ctx context.Context) error {
		for _, a := range attempts {
			_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
				Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
				Observed: e2eObserved("1.250000000000"), ServingProvider: "openai", Now: s.clock.Now(),
			})
			if err != nil {
				return err
			}
			expected = append(expected, a.ExecutionID.String())
		}
		return nil
	}))
	sort.Strings(expected) // All five settlements share the same timestamp.
	forward := s.clock.Now().Add(time.Hour)
	require.NoError(t, s.settle.AdvanceWatermark(ctx, forward, nil, 0, 0, forward))
	failed := errors.New("check failed")
	err := s.settle.HistoricalPage(ctx, 2, func(rows []billingsettle.SettledRow) error {
		require.Len(t, rows, 2)
		called := false
		require.NoError(t, other.HistoricalPage(ctx, 2, func([]billingsettle.SettledRow) error { called = true; return nil }))
		require.False(t, called, "another replica must skip a claimed page")
		return failed
	})
	require.ErrorIs(t, err, failed)
	var seen []string
	collect := func(rows []billingsettle.SettledRow) error {
		for _, row := range rows {
			seen = append(seen, row.ExecutionID.String())
		}
		return nil
	}
	require.NoError(t, other.HistoricalPage(ctx, 2, collect))
	require.NoError(t, s.settle.HistoricalPage(ctx, 2, collect))
	require.NoError(t, other.HistoricalPage(ctx, 2, collect))
	require.Equal(t, expected, seen, "rollback and timestamp ties must not skip or duplicate evidence")
	require.NoError(t, s.settle.HistoricalPage(ctx, 2, func(rows []billingsettle.SettledRow) error { require.Empty(t, rows); return nil }))
	seen = nil
	require.NoError(t, other.HistoricalPage(ctx, 2, collect))
	require.Equal(t, expected[:2], seen, "empty page must wrap the next sweep")
	at, _, err := other.Watermark(ctx)
	require.NoError(t, err)
	require.True(t, forward.Equal(at), "historical scan must not alter forward progress")
}
