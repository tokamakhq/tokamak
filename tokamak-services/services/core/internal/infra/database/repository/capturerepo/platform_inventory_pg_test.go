package capturerepo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/capture"
)

func TestPlatformInventory(t *testing.T) {
	db := captureTestDB(t)
	repo := New(db)
	ctx := context.Background()
	record := func(id, provider, bucket string) {
		require.NoError(t, db.Exec(`INSERT INTO capture_records (execution_id, organization_id, route, dialect, capture_mode,
			storage_provider, bucket, object_key, created_at, expires_at) VALUES (?, 1, 'r', 'd', 'full', ?, ?, 'k', ?, ?)`,
			id, provider, bucket, time.Now(), time.Now().Add(time.Hour)).Error)
	}

	rows, err := repo.PlatformRowsExist(ctx)
	require.NoError(t, err)
	require.False(t, rows)
	outside, err := repo.PlatformRecordsOutside(ctx, "local")
	require.NoError(t, err)
	require.False(t, outside)

	// An organization-bucket record depends on no platform store.
	record("e_org", capture.DestinationOrg, "their-bucket")
	rows, err = repo.PlatformRowsExist(ctx)
	require.NoError(t, err)
	require.False(t, rows)

	record("e_local", capture.DestinationPlatform, "local")
	rows, err = repo.PlatformRowsExist(ctx)
	require.NoError(t, err)
	require.True(t, rows)
	outside, err = repo.PlatformRecordsOutside(ctx, "local")
	require.NoError(t, err)
	require.False(t, outside)
	outside, err = repo.PlatformRecordsOutside(ctx, "s3-bucket")
	require.NoError(t, err)
	require.True(t, outside)

	// A platform export alone (records gone) still counts.
	require.NoError(t, db.Exec(`DELETE FROM capture_records`).Error)
	queueExport(t, repo, "cex_inv", 1, time.Now())
	rows, err = repo.PlatformRowsExist(ctx)
	require.NoError(t, err)
	require.True(t, rows)
}
