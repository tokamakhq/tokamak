# Recovering a wedged migration pointer

Core runs migrations at boot (`AUTO_MIGRATE=true`). If the pointer in
`schema_migrations` names a version that has no migration file in the running
image, the service cannot start. It refuses with an error that names the recorded
version, the range the tree carries and the nearest present versions either side,
then exits; the container restarts and fails identically. Nothing self-heals: every
restart reads the same pointer.

`Up()` must locate the recorded version inside the migration source to know what
to apply next. A pointer with no file is therefore not a cosmetic inconsistency —
it is unresolvable, and only a write to `schema_migrations` clears it.

## How a pointer ends up orphaned

- **The database was built by a different migration set.** For example a database
  created from a branch or release whose migration files were renumbered or
  replaced, or one that predates the single `000001_baseline` each service now ships.
  The database keeps the old number; no image carries it.
- **A dirty recovery forced a number with no file.** Recovery forces to the newest
  version that actually exists below the dirty one, so a failed migration cannot land
  on a gap; a database wedged by hand may still need the repair below.
- **A migration numbered below the database's applied version** never runs there
  (`Up()` applies only strictly greater versions), so the code that depends on it
  ships without its schema. See [AGENTS.md R6](../../AGENTS.md#r6--database-migrations-for-schema-changes).

## Diagnose: never trust the number

The pointer records one integer. It does not prove which migrations ran.
Fingerprint the schema against the objects the baseline and later migrations create.

```sql
-- what the database claims
SELECT version, dirty FROM <schema>.schema_migrations;

-- what it actually has: probe objects created by the migration set you expect
SELECT to_regclass('<schema>.billing_attempts')      AS billing_attempts,
       to_regclass('<schema>.access_policies')       AS access_policies,
       to_regclass('<schema>.billing_charge_outbox') AS billing_charge_outbox;
```

Read each probe against the migration file that creates the object. Where they
disagree with the pointer, the pointer is the thing that is wrong.

A migration may legitimately do nothing on a large table (for example a deliberately
deferred conversion), so its objects may be absent even though it ran; read the
migration's own header. See also [usage-partitioning.md](./usage-partitioning.md).

## Repair

Work on the write DSN. **Bind `search_path` to the target schema** — the app does
this via `dbutil.WithSearchPath`, raw `psql` does not:

```bash
psql "$DSN" -c 'SET search_path TO <schema>'      # or PGOPTIONS='-c search_path=<schema>'
```

1. **Snapshot** the pointer and the table list, so the starting state is
   recoverable and reviewable afterwards.
2. **Apply each missing migration by hand, in ascending version order**, one
   transaction each, substituting the schema for `{{SCHEMA}}`:

   ```bash
   sed 's/{{SCHEMA}}/<schema>/g' services/core/migrations/<file>.up.sql \
     | psql "$DSN" --single-transaction -v ON_ERROR_STOP=1 -f -
   ```

   Check any preconditions a migration documents in its header first.
3. **Set the pointer** to the highest version whose file exists *and* whose objects
   you have verified present. Match golang-migrate's representation — one row:

   ```sql
   BEGIN;
     DELETE FROM <schema>.schema_migrations;
     INSERT INTO <schema>.schema_migrations (version, dirty) VALUES (<n>, false);
   COMMIT;
   ```
4. **Restart the service.** Confirm with `Current migration state dirty=false
   version=<n>` followed by `No new migrations to apply` and no `FTL`.

## Prevention

- `TestNoUnclaimedVersionGaps` fails the build if a migration claims a retired
  number, or if a number is vacated without being declared retired. That is the
  guard against merging below a live watermark.
- `AutoMigrate`'s dirty recovery forces to the newest version that actually exists
  below the dirty one, so a failure cannot land on a gap.
- `AutoMigrate` refuses to start on an orphaned pointer with an error naming the
  recorded version, the range the tree carries and the nearest present versions.
