# `token_usage` monthly partitions

The usage fact table `token_usage` is a monthly `RANGE (created_at)` partitioned table, so retention is a
metadata `DROP` of a partition instead of a multi-GB `DELETE`, and recent-data scans stay off cold
history. A fresh install creates it partitioned from the core baseline migration, with partitions for
the current and the next UTC month and a default partition.

## Maintenance

`UsagePartitionJob` (the `usage-partition-maintainer` job in core's runtime) pre-creates upcoming
months through `ensure_usage_partition(timestamptz)` and, when `USAGE_RETENTION_DAYS` is greater than
zero (default `0`, no retention), retires partitions older than the retention window. It probes
whether the table is partitioned and stays idle (debug logs, not warnings) when it is not, so a
deployment carrying a plain `token_usage` table keeps working.

Converting an existing unpartitioned `token_usage` table is not a supported in-repo procedure: the
table carries integrity triggers and a maintenance-boundary function whose signature depends on the
table's row type, so a naive `DROP TABLE` swap is both refused by PostgreSQL and, if forced, would
silently remove those triggers. Treat a conversion as a deliberate migration of its own that recreates
the boundary function and every trigger the table carries.

## Shape consequences

A partitioned table must carry the partition key in every unique index, so:

| Plain table | Partitioned table |
| --- | --- |
| `PRIMARY KEY (id)` | `PRIMARY KEY (id, created_at)` |
| `UNIQUE (request_id) WHERE request_id IS NOT NULL` | `UNIQUE (request_id, created_at)`, same partial |

The single-column `request_id` guarantee is therefore **weaker**: replay safety for client
telemetry-derived rows depends on a replay carrying the same `created_at`. Normally it does:
`CreatedAt` is parsed from the exporter payload, so a replayed export lands on the identical
`(request_id, created_at)` pair in the same partition and the batch writer's `ON CONFLICT DO NOTHING`
still fires. Proxy request ids are minted per request and never replayed.

**One exception:** `usagetracking/entity.go` stamps `time.Now()` when `CreatedAt` is zero, so a record
with no parseable timestamp gets a fresh `created_at` on every attempt. Two such replays differ in the
partition key, so the widened index no longer collides them and the row double-counts. That path needs
a parseable exporter timestamp to stay dedup-safe.

`created_at` is `NOT NULL`, because a partition key must route every row.
