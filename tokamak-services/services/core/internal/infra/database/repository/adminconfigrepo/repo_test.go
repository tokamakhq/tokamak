package adminconfigrepo

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/infra/database/dbschema"
)

func TestRetirementIsNarrowIdempotentAndFiltersUnknownRows(t *testing.T) {
	dsn := os.Getenv("CONFIGURATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set CONFIGURATION_TEST_DATABASE_URL to an isolated test database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	schema := fmt.Sprintf("config_retire_%d", time.Now().UnixNano())
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	require.NoError(t, db.Exec("SET search_path TO "+schema).Error)
	t.Cleanup(func() { _ = db.Exec("DROP SCHEMA " + schema + " CASCADE").Error; _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&dbschema.AdminConfig{}))
	for _, key := range []string{"MODEL_PROVIDER_SECRET", "OAUTH_FRONTEND_URL", "FUTURE_UNREVIEWED_KEY"} {
		require.NoError(t, db.Create(&dbschema.AdminConfig{ConfigKey: key, ConfigValue: "fixture", EnvValue: "original", Source: "admin"}).Error)
	}
	repo := NewGormRepository(db)
	for i := 0; i < 2; i++ {
		require.NoError(t, repo.RetireKeys(context.Background(), adminconfig.RetiredKeys))
	}
	removed, err := repo.GetByKey(context.Background(), "MODEL_PROVIDER_SECRET")
	require.NoError(t, err)
	require.Nil(t, removed)
	unknown, err := repo.GetByKey(context.Background(), "FUTURE_UNREVIEWED_KEY")
	require.NoError(t, err)
	require.NotNil(t, unknown)
	// The listing now merges stored editable rows with the in-memory
	// read-only registry (catalog metadata). The stored-row contract is
	// unchanged: exactly one editable row survives, the retired key is gone,
	// and the unknown row is hidden-but-retained — never returned, not even
	// among the read-only entries.
	visible, err := adminconfig.NewService(repo).List(context.Background())
	require.NoError(t, err)
	var editable []adminconfig.AdminConfigEntry
	for _, e := range visible {
		require.NotEqual(t, "FUTURE_UNREVIEWED_KEY", e.ConfigKey, "unknown rows must never be returned")
		require.NotEqual(t, "MODEL_PROVIDER_SECRET", e.ConfigKey, "retired rows must never be returned")
		if e.Editable {
			editable = append(editable, e)
		}
	}
	require.Len(t, editable, 1)
	require.Equal(t, "OAUTH_FRONTEND_URL", editable[0].ConfigKey)

	// Fingerprint runs Postgres-specific SQL (md5 over string_agg); exercise
	// it against the real database and check it moves when content changes
	// even within one clock tick's worth of writes.
	fpBefore, err := repo.Fingerprint(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, fpBefore)
	_, err = repo.Upsert(context.Background(), &adminconfig.AdminConfigEntry{
		ConfigKey: "OAUTH_FRONTEND_URL", ConfigValue: "fingerprint-probe", Source: adminconfig.SourceAdmin,
	})
	require.NoError(t, err)
	fpAfter, err := repo.Fingerprint(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, fpBefore, fpAfter)

	require.NoError(t, repo.ResetAllToEnv(context.Background()))
	unknown, err = repo.GetByKey(context.Background(), "FUTURE_UNREVIEWED_KEY")
	require.NoError(t, err)
	require.Equal(t, "fixture", unknown.ConfigValue)
}
