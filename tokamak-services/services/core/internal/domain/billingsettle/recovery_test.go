package billingsettle

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingattempt"
)

// TestTheSettledRowKeepsTheJoinLabelsLiveAndReplayed: the settler overwrites
// the money fields of the usage row and nothing else, so the Insights join
// labels reach the insert on a live CREDIT_AUTHORIZED settlement, on a
// SHADOW observation, and on a finalizer replay of durable evidence, which
// stores the whole SettleRequest as JSON (billingsettlerepo.Remember) and
// decodes it back.
func TestTheSettledRowKeepsTheJoinLabelsLiveAndReplayed(t *testing.T) {
	launch, session, upstream := "0123456789abcdef0123456789abcdef", "5b3c7d52-7e0a-4f0e-9a51-3f7c1b2a9d10", "req_011CUpstream"
	request := func(a *billingattempt.Attempt) SettleRequest {
		return SettleRequest{
			Attempt: a, Outcome: OutcomeProviderSuccess, Observed: observedCost("1.25"),
			ServingProvider: "openai", Now: testNow,
			Usage: UsageRow{Model: "gpt-5", Provider: "openai",
				LaunchID: &launch, ClientSessionID: &session, UpstreamRequestID: &upstream},
		}
	}
	for name, attempt := range map[string]func(*memStores) *billingattempt.Attempt{
		"credit authorized": func(s *memStores) *billingattempt.Attempt { return billableAttempt(s, "2") },
		"shadow":            shadowAttempt,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores()
			a := attempt(s)
			_, err := testSettler(s).Settle(context.Background(), request(a))
			require.NoError(t, err)
			row := s.usage[a.ExecutionID]
			require.Equal(t, &launch, row.LaunchID)
			require.Equal(t, &session, row.ClientSessionID)
			require.Equal(t, &upstream, row.UpstreamRequestID)
		})
	}

	t.Run("replayed evidence", func(t *testing.T) {
		s := newStores()
		a := billableAttempt(s, "2")
		live := request(a)
		live.Attempt = nil // Remember archives the request without its attempt
		payload, err := json.Marshal(live)
		require.NoError(t, err)
		var replayed SettleRequest
		require.NoError(t, json.Unmarshal(payload, &replayed))
		replayed.Attempt, replayed.Now = a, testNow // as the finalizer does
		_, err = testSettler(s).Settle(context.Background(), replayed)
		require.NoError(t, err)
		row := s.usage[a.ExecutionID]
		require.Equal(t, &launch, row.LaunchID)
		require.Equal(t, &session, row.ClientSessionID)
		require.Equal(t, &upstream, row.UpstreamRequestID)
	})
}

func TestSettlementTimestampsMatchPostgresPrecision(t *testing.T) {
	s := newStores()
	a := billableAttempt(s, "2")
	res, err := testSettler(s).Settle(context.Background(), SettleRequest{
		Attempt: a, Outcome: OutcomeProviderSuccess, Observed: observedCost("1.25"),
		ServingProvider: "openai", Now: testNow.Add(952 * time.Nanosecond),
	})
	require.NoError(t, err)
	require.Equal(t, 0, res.Resolution.OperationEpoch.Nanosecond()%1000)
	require.True(t, res.Resolution.OperationEpoch.Equal(res.Resolution.CreatedAt))
	require.True(t, res.Resolution.OperationEpoch.Equal(res.Resolution.OccurredAt))
}

func TestReconciliationDistinguishesFormattingFromLostMoney(t *testing.T) {
	row := consistentRow()
	row.UsageCost = "1.250000"
	require.Empty(t, checkRow(row))
	row.UsageCost = "1.250001"
	require.NotEmpty(t, checkRow(row), "a real rounding difference must remain visible")
	row.UsageCost = "not money"
	require.NotEmpty(t, checkRow(row))
}

func TestReconciliationAcceptsOnlyDatabaseTimestampTruncation(t *testing.T) {
	row := consistentRow()
	stored := testNow.Truncate(time.Microsecond)
	wire := stored.Add(952 * time.Nanosecond)
	row.ResolutionEpoch, row.EnvelopeEpoch = &stored, &wire
	require.Empty(t, checkRow(row), "legacy envelopes retained Go's nanoseconds")
	wire = stored.Add(time.Microsecond)
	require.NotEmpty(t, checkRow(row), "different stored instants must not be hidden")
}
