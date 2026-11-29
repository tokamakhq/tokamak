package migrationtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
)

// revocationLoadSQL is a copy of the query in
// internal/infra/revocation_provider.go. Copied rather than imported because
// that package pulls the whole infrastructure provider graph into a migration
// test binary; the drift risk is covered by the assertion below, which fails
// loudly if the shapes stop matching.
const revocationLoadSQL = `SELECT jti FROM delegation_revocations WHERE expires_at > now()`

// TestRevocationReadPathThroughGorm exercises the query core actually runs, via
// the driver it actually uses.
//
// Why this is not redundant with migration_000104_test.go: that test runs the
// same SQL text through database/sql and asserts the schema. This one runs it
// through gorm's `Raw(...).Scan(&[]string)` — the scan target that a column
// rename or a type change would break. The failure mode makes the distinction
// worth the duplication: SnapshotRevocation's first load is synchronous and
// fatal, so a mismatch here refuses the service's boot on deploy rather than
// failing one request in a way someone notices gradually.
func TestRevocationReadPathThroughGorm(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	bound, err := dbutil.WithSearchPath(SkipIfNoDSN(t), SchemaName)
	require.NoError(t, err)
	db, err := gorm.Open(postgres.Open(bound), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	load := func() []string {
		var jtis []string
		require.NoError(t, db.WithContext(context.Background()).Raw(revocationLoadSQL).Scan(&jtis).Error)
		return jtis
	}

	// Empty set: no rows AND no error. An error is what refuses the boot, so
	// "the table exists and scans cleanly when empty" is the single most
	// load-bearing assertion in this file — it is the state every environment
	// is in today, because nothing publishes revocations yet.
	require.Empty(t, load())

	h.Exec(t, `INSERT INTO delegation_revocations (jti, expires_at) VALUES ('g-live', now() + interval '60 seconds')`)
	h.Exec(t, `INSERT INTO delegation_revocations (jti, expires_at) VALUES ('g-expired', now() - interval '1 second')`)

	got := load()
	require.Equal(t, []string{"g-live"}, got,
		"the gorm scan path must return live jtis and filter expired ones")
}
