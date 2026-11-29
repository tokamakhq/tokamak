package adminconfigrepo

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"tokamak/contract/configenv"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/migrations"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestEnvironmentReportsStoreRedactedSnapshotsAndHeartbeat(t *testing.T) {
	dsn := os.Getenv("CONFIGURATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated configuration database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	schema := fmt.Sprintf("environment_test_%d", time.Now().UnixNano())
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	require.NoError(t, db.Exec("SET search_path TO "+schema).Error)
	t.Cleanup(func() { _ = db.Exec("DROP SCHEMA " + schema + " CASCADE").Error; _ = connection.Close() })
	migration, err := migrations.FS.ReadFile("000001_baseline.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(strings.ReplaceAll(string(migration), "{{SCHEMA}}", schema)).Error)
	service := adminconfig.NewService(NewGormRepository(db))
	secret := "secret-value-must-not-persist"
	report := configenv.Report{Environment: "dev", Service: "core", Pod: "core-1",
		Rows: []configenv.ReportRow{{Name: "TOKAMAK_CORE_DB_DSN", State: "set", Source: "deployment", Value: &secret}}}
	require.NoError(t, service.SaveEnvironmentReport(context.Background(), report, "core", "dev"))
	var payload string
	require.NoError(t, db.Raw("SELECT payload::text FROM environment_reports").Scan(&payload).Error)
	require.NotContains(t, payload, secret)
	require.NoError(t, db.Exec("UPDATE environment_reports SET observed_at = NOW() - INTERVAL '2 hours'").Error)
	view, err := service.Environment(context.Background(), "dev")
	require.NoError(t, err)
	require.Len(t, view.Reports, 1)
	require.True(t, view.Reports[0].Stale)
	require.NoError(t, service.SaveEnvironmentReport(context.Background(), report, "core", "dev"))
	view, err = service.Environment(context.Background(), "dev")
	require.NoError(t, err)
	require.Len(t, view.Reports, 1)
	require.False(t, view.Reports[0].Stale)
	foreign, err := service.Environment(context.Background(), "prod")
	require.NoError(t, err)
	require.Empty(t, foreign.Reports)
	require.Error(t, service.SaveEnvironmentReport(context.Background(), report, "gateway", "dev"))
}
