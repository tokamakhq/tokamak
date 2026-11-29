// Package providerrekey performs the offline, bounded legacy provider-key job.
// It never touches auth-owned keys, Claude Pool records or financial tables.
package providerrekey

import (
	"context"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
	"tokamak/contract/utils/crypto"
)

// Run validates every selected record before committing any changes. Dry runs
// use a read-only transaction. An operator must rerun while writes are paused;
// a concurrent credential update causes the compare-and-swap to abort the batch.
func Run(ctx context.Context, conn *pgx.Conn, schema, current, previous string, apply bool) (int, error) {
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(schema) {
		return 0, errors.New("invalid schema")
	}
	if current == "" || previous == "" {
		return 0, errors.New("explicit current and previous keys required")
	}
	mode := pgx.ReadOnly
	if apply {
		mode = pgx.ReadWrite
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: mode, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return 0, errors.New("could not start rekey transaction")
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // a no-op once committed
	for _, statement := range []string{"SET LOCAL lock_timeout = '5s'", "SET LOCAL statement_timeout = '30s'"} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return 0, errors.New("could not bound rekey transaction")
		}
	}
	table := pgx.Identifier{schema, "providers"}.Sanitize()
	rows, err := tx.Query(ctx, "SELECT id, encrypted_api_key FROM "+table+" WHERE encrypted_api_key IS NOT NULL AND encrypted_api_key <> '' AND encrypted_api_key <> '___auth_service_stored___' ORDER BY id LIMIT 10001")
	if err != nil {
		return 0, errors.New("could not read provider ciphertexts")
	}
	type record struct {
		id        int64
		old, next string
	}
	var records []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.id, &r.old); err != nil {
			rows.Close()
			return 0, errors.New("could not read provider record")
		}
		r.next, err = crypto.Reencrypt(current, previous, r.old)
		if err != nil {
			rows.Close()
			return 0, errors.New("provider decrypt/re-encrypt verification failed; no changes committed")
		}
		records = append(records, r)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, errors.New("provider read failed")
	}
	if len(records) > 10000 {
		return 0, errors.New("rekey exceeds bounded batch; use a reviewed larger-dataset procedure")
	}
	if apply {
		for _, r := range records {
			result, err := tx.Exec(ctx, "UPDATE "+table+" SET encrypted_api_key=$1 WHERE id=$2 AND encrypted_api_key=$3", r.next, r.id, r.old)
			if err != nil || result.RowsAffected() != 1 {
				return 0, errors.New("concurrent provider update or write failure; no changes committed")
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, errors.New("rekey commit failed; verify database state before retry")
		}
	}
	return len(records), nil
}
