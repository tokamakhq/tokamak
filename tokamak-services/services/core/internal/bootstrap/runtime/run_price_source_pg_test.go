package runtime

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/config"
	infrastructure "tokamak/core/internal/infra"
	"tokamak/core/internal/infra/database"
)

// TestRefusedPriceSourceCreatesNoSchemaPostgres:
// PRICE_SOURCE=offerings with legacy catalog sync is refused from the
// configuration alone, before the data initializer is built, so the
// database is not opened and AUTO_MIGRATE creates no schema. The accepted
// combination runs the same constructor, which does create it (the control
// that the constructor under test is the one that migrates).
func TestRefusedPriceSourceCreatesNoSchemaPostgres(t *testing.T) {
	base := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if base == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	probe, err := database.Connect(database.Config{DatabaseURL: base, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, err := probe.DB(); err == nil {
			_ = raw.Close()
		}
	})
	schemaExists := func(schema string) bool {
		var n int
		require.NoError(t, probe.Raw(`SELECT count(*) FROM information_schema.schemata WHERE schema_name = ?`, schema).Scan(&n).Error)
		return n > 0
	}

	for name, tc := range map[string]struct {
		syncMode string
		refused  bool
	}{
		"offerings with legacy sync is refused before construction": {"legacy", true},
		"offerings with inbox sync is built and migrated":           {"inbox", false},
	} {
		t.Run(name, func(t *testing.T) {
			schema := "boot_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			t.Cleanup(func() { probe.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)) })
			cfg := &config.Config{
				PriceSource: "offerings", CatalogSyncMode: tc.syncMode,
				DBPostgresqlWriteDSN: base, DBSchema: schema, AutoMigrate: true,
			}
			built := 0
			create := func() (*DataInitializer, error) {
				built++
				db, err := infrastructure.ProvideDatabase(cfg, zerolog.Nop())
				if err != nil {
					return nil, err
				}
				if raw, err := db.DB(); err == nil {
					t.Cleanup(func() { _ = raw.Close() })
				}
				return &DataInitializer{}, nil
			}

			d, err := newDataInitializer(context.Background(), cfg, create)
			if tc.refused {
				require.Error(t, err)
				require.Contains(t, err.Error(), "CATALOG_SYNC_MODE=inbox")
				require.Nil(t, d)
				require.Zero(t, built, "the initializer was not built")
				require.False(t, schemaExists(schema), "no schema was created")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, built)
			require.True(t, schemaExists(schema), "the constructor migrates a fresh schema")
		})
	}
}
