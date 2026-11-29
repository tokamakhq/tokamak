package billingsettle

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestHistoricalSweepFindsDamageBehindWatermark(t *testing.T) {
	row := consistentRow()
	row.StateChangedAt = testNow.Add(-24 * time.Hour)
	row.UsageRows = 0
	repo := &memReconcileRepo{at: testNow, rows: []SettledRow{row}}
	rec := NewReconciler(repo, &fixedClock{at: testNow}, 1, zerolog.Nop())
	current, err := rec.Check(context.Background())
	require.NoError(t, err)
	require.Zero(t, current.Checked)
	history, err := rec.CheckHistorical(context.Background())
	require.NoError(t, err)
	require.Positive(t, history.Inconsistent)
	require.True(t, repo.at.Equal(testNow), "historical inspection must not move the forward watermark")
	_, err = rec.CheckHistorical(context.Background())
	require.NoError(t, err)
	history, err = rec.CheckHistorical(context.Background())
	require.NoError(t, err)
	require.Positive(t, history.Inconsistent, "repeat complete sweeps")
}

func TestHistoricalSweepPagesMixedEvidenceAndRetries(t *testing.T) {
	ctx := context.Background()
	repo := &memReconcileRepo{at: testNow.Add(time.Hour)}
	first := NewReconciler(repo, &fixedClock{at: testNow}, 2, zerolog.Nop())
	empty, err := first.CheckHistorical(ctx)
	require.NoError(t, err)
	require.Zero(t, empty.Checked)
	for i := 1; i <= 5; i++ {
		row := consistentRow()
		row.ExecutionID = uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
		if i == 2 || i == 3 {
			row.UsageRows = 0
		}
		repo.rows = append(repo.rows, row)
	}
	page, err := first.CheckHistorical(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.Checked)
	require.Positive(t, page.Inconsistent)
	require.Equal(t, repo.rows[1].ExecutionID, *repo.historyID)
	repo.historyErr = errors.New("database unavailable")
	_, err = first.CheckHistorical(ctx)
	require.Error(t, err)
	require.Equal(t, repo.rows[1].ExecutionID, *repo.historyID)
	repo.historyErr = nil
	// A different replica (or restart) resumes the shared repository cursor.
	second := NewReconciler(repo, &fixedClock{at: testNow}, 2, zerolog.Nop())
	page, err = second.CheckHistorical(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.Checked)
	require.Positive(t, page.Inconsistent)
	require.Equal(t, repo.rows[3].ExecutionID, *repo.historyID)
	page, err = first.CheckHistorical(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Checked)
	require.Zero(t, page.Inconsistent)
	page, err = second.CheckHistorical(ctx)
	require.NoError(t, err)
	require.Zero(t, page.Checked)
	require.Nil(t, repo.historyID)
	page, err = first.CheckHistorical(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.Checked)
	require.Positive(t, page.Inconsistent)
	require.Equal(t, testNow.Add(time.Hour), repo.at)
	require.Zero(t, repo.advances)
}
