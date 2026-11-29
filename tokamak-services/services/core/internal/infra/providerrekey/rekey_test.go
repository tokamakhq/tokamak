package providerrekey

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"tokamak/contract/utils/crypto"
)

func TestDatabaseDryRunApplyRollbackAndAtomicFailure(t *testing.T) {
	dsn := os.Getenv("CONFIGURATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set CONFIGURATION_TEST_DATABASE_URL to an isolated test database")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("config_rekey_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = conn.Exec(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); _ = conn.Close(ctx) })
	table := quoted + ".providers"
	_, err = conn.Exec(ctx, "CREATE TABLE "+table+" (id bigint primary key, encrypted_api_key text)")
	require.NoError(t, err)
	old, next := strings.Repeat("a", 32), strings.Repeat("b", 32)
	ciphertext, err := crypto.EncryptString(old, "fixture-secret")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "INSERT INTO "+table+" VALUES (1,$1),(2,'___auth_service_stored___')", ciphertext)
	require.NoError(t, err)
	count, err := Run(ctx, conn, schema, next, old, false)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var got string
	require.NoError(t, conn.QueryRow(ctx, "SELECT encrypted_api_key FROM "+table+" WHERE id=1").Scan(&got))
	require.Equal(t, ciphertext, got)
	_, err = Run(ctx, conn, schema, next, old, true)
	require.NoError(t, err)
	require.NoError(t, conn.QueryRow(ctx, "SELECT encrypted_api_key FROM "+table+" WHERE id=1").Scan(&got))
	plain, err := crypto.DecryptWithPrevious(next, "", got)
	require.NoError(t, err)
	require.Equal(t, "fixture-secret", plain)
	_, err = Run(ctx, conn, schema, old, next, true)
	require.NoError(t, err)
	require.NoError(t, conn.QueryRow(ctx, "SELECT encrypted_api_key FROM "+table+" WHERE id=1").Scan(&got))
	before := got
	_, err = conn.Exec(ctx, "INSERT INTO "+table+" VALUES (3,'broken')")
	require.NoError(t, err)
	_, err = Run(ctx, conn, schema, next, old, true)
	require.Error(t, err)
	require.NoError(t, conn.QueryRow(ctx, "SELECT encrypted_api_key FROM "+table+" WHERE id=1").Scan(&got))
	require.Equal(t, before, got)
}
