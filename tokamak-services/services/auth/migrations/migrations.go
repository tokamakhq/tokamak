package migrations

import "embed"

// FS contains tokamak-auth owned SQL migrations.
//
// The Auth service may point at the same physical Postgres instance as Core
// during the cutover, but these migrations only write to TOKAMAK_AUTH_DB_SCHEMA.
// That keeps schema ownership clear and lets operators move the DSN to a
// physically separate database without changing application code.
//
//go:embed *.sql
var FS embed.FS
