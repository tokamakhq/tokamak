package migrations

import "embed"

// FS contains tokamak-billing owned SQL migrations.
//
// The Billing service points at the same physical Postgres instance as
// Core and Auth today, but these migrations only write to
// TOKAMAK_BILLING_DB_SCHEMA. That keeps schema ownership clear and lets
// operators move the DSN to a physically separate database — which the
// money tables will eventually want — without changing application code.
//
//go:embed *.sql
var FS embed.FS
