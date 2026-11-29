# Reference

Feature surfaces and config catalogs for the Tokamak router. No tutorials — just
facts. Each file is the authoritative source for that subsystem.

Tokamak is an AI API router: LLM routing and proxying across API dialects, a
provider/model catalog, API-key auth, token capture, pricing and cost, usage
analytics and limits, orgs/users/RBAC, media and request archives.

## Files

| File | What it covers |
|---|---|
| [api.md](./api.md) | The live HTTP surface, by service and family. Frozen endpoints, auth shapes, gateway policy table, and the routes that are registered but dead. |
| [env.md](./env.md) | Every environment variable with its type, real default, and which of the four binaries reads it. |
| [infra.md](./infra.md) | Docker Compose layout, service ports, profiles, database schemas, observability assets. |
| [models.md](./models.md) | Providers, provider models, model catalogs, sync, and byte-for-byte forwarding — every dialect, every provider, unconditionally. |
| [usage-metering.md](./usage-metering.md) | Token capture, OTLP ingest, usage limits, pricing and cost, analytics endpoints. |
| [billing-activation-runbook.md](./billing-activation-runbook.md) | Turning billing on: the flags-off deploy, per-org SHADOW, the ENFORCED canary, the two-phase cutover, `PAUSED_CLOSED` rollback, the restore/replay drill, and the deployment-repo handoff. |
| [billing-parity-surfaces.md](./billing-parity-surfaces.md) | The customer-visible billing surfaces — `usage.cost`, `execution_id`, `client_request_id`, `GET /v1/generation` — and the known gaps between them and the parity target. |
| [billing.md](./billing.md) | **The operator's entry point for billing.** Every `TOKAMAK_BILLING_*` knob grouped by the decision it makes, every alert signal and what it means, and the refusal truth table support reads. |
| [billing-deposit-sweep-observability.md](./billing-deposit-sweep-observability.md) | The deposit sweep's background loops and the alerts on them: per-job liveness timestamps (the signal that survives a gauge holding a stale value), recovered cycle panics, lock contention, and the parked-deposit queue. |
| [billing-settlement-observability.md](./billing-settlement-observability.md) | **Core's half of the money path.** The charge-outbox backlog gauges and why `-1` means unknown rather than empty, the settlement-outcome counters that make a downgraded CAPTURE visible (and which outcomes make a downgrade lawful), and the settlement loops' panic counter. Every metric with its alert expression. |
| [usage-partitioning.md](./usage-partitioning.md) | Monthly `token_usage` RANGE partitions, the partition-maintenance and retention job, and the shape consequences of partitioning. |
| [migration-pointer-recovery.md](./migration-pointer-recovery.md) | Diagnosing and repairing a `schema_migrations` pointer that names a version with no migration file: the fingerprint queries, and the by-hand repair. |
| [media.md](./media.md) | Media ingest and serving, S3/local storage, image generation. |
| [remote-llm-provider.md](./remote-llm-provider.md) | Self-hosted inference as a provider: the provider → provider model → catalog chain, byte-for-byte forwarding, and running the stack locally against a remote provider. |

## Conventions

Route counts, table counts and schema counts are deliberately absent. They go
stale within a release and nobody notices. Where a number matters it is stated
next to the thing it describes and can be re-derived from the cited file.

Each file carries a **Vestigial** or **Dead surfaces** section listing code that
is still registered or still parsed but can no longer work. Those entries are
verified, not suspected — treat them as a removal backlog, not as documentation
of behaviour.

## When you need more than "what exists"

Reference docs are flat and factual, aimed at "what exists" and "how do I
configure X". For "why is it built this way" or "how does X interact with Y",
see [../architecture/](../architecture/).

## Related

- Rules contract: [../../AGENTS.md](../../AGENTS.md)
- Architecture trunk: [../architecture/overview.md](../architecture/overview.md)

## Client telemetry and tool analytics

See [the canonical client telemetry contract](client-telemetry.md) for setup, scope,
retention, metric definitions and deployment validation requirements, and
[the Insights data model and calculations](insights-data-model.md) for the
adapter registry, the launch id, the usage↔session join and every Insights formula.
