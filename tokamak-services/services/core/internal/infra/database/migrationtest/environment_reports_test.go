package migrationtest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnvironmentReportsUpgradePreservesExistingData(t *testing.T) {
	harness := New(t)
	harness.MigrateTo(t, baselineVersion)
	_, err := harness.DB.Exec("CREATE TABLE " + SchemaName + ".environment_recovery_probe (value TEXT NOT NULL)")
	require.NoError(t, err)
	_, err = harness.DB.Exec("INSERT INTO " + SchemaName + ".environment_recovery_probe VALUES ('preserved')")
	require.NoError(t, err)
	harness.MigrateTo(t, baselineVersion)
	harness.MigrateTo(t, baselineVersion)
	var preserved string
	require.NoError(t, harness.DB.QueryRow("SELECT value FROM "+SchemaName+".environment_recovery_probe").Scan(&preserved))
	require.Equal(t, "preserved", preserved)
	_, err = harness.DB.Exec("INSERT INTO " + SchemaName + ".environment_reports (environment,service,pod,payload) VALUES ('dev','core','core-test','{}')")
	require.NoError(t, err)
}
