# Recovering billing admission after settlement failures

`503 billing_unavailable` can mean the organization's unsettled authorization
count reached `TOKAMAK_BILLING_MAX_IN_FLIGHT_PER_SUBJECT` (default 64), even when
billing is healthy and the organization has available credit. Core now logs
`billing_admission_refused` with the request ID and internal reason. The public
response remains generic; it must not expose internal billing details.

## Precision and evidence fix

Core migration **000097_settlement_recovery** widens
`token_usage.estimated_cost_usd` and its attached partitions to `numeric(24,12)`.
Older size-gated migrations could leave that column at scale six. A charge such
as `0.197193750000` then became `0.197194` on the usage row, and AT-30 correctly
rejected the settlement transaction.

The migration takes a table lock and may rewrite existing partitions. Schedule
a maintenance window for a large installation. It has a five-second lock timeout
and a ten-minute statement timeout. A failure rolls back the migration: inspect
the migration error and follow the normal failed-migration procedure, rather than
marking it applied without checking the schema. There is no size-based skip.
Rollback deliberately retains both the widened precision and saved evidence.

The live settlement tail now commits its typed observation to
`billing_settlement_evidence` before attempting the accounting transaction. The
record contains the rated amount, outcome and usage dimensions, not prompts,
provider credentials or a reusable settlement fence. It is immutable through the
repository: repeated writes return the first observation. An ambient transaction
is refused so a later rollback cannot erase this evidence. If evidence storage
is unavailable, the handler logs that failure and still makes one bounded attempt
to commit the ordinary settlement. Invalid observations do not take this fallback.
Evidence storage receives half the remaining persistence budget; the accounting
attempt uses the original deadline, so a storage timeout cannot double the tail.

The existing finalizer replays saved observations with its newly claimed fence.
The ordinary atomic settlement still owns the resolution, usage, limit finalize,
and billing outbox. Replay neither calls the model again nor creates a second
charge. Evidence is retained with its parent attempt for audit and recovery.
There is no independent pruning job in this change: operators must budget for
one evidence row per attempt until an audited attempt-retention policy is added.
The replay intentionally precedes partial child evidence and window expiry: the
saved producer observation is complete. It carries no reusable fence, and the
ordinary settlement revalidates the current attempt under the finalizer's fence.

## Deployment and recovery checks

1. Deploy core containing migration 97 during the planned window. Confirm the
   migration completed and the parent and attached partitions all have scale 12.
2. Watch `billing_admission_refused`, settlement failures, the uncertain backlog,
   and resolution-outbox delivery. Confirm the reported count falls below the
   admission cap and reservations are released by billing after delivery.
3. For requests created after this change, allow the normal stale-request/finalizer
   cycle to replay saved observations. Confirm one resolution and one usage row
   per execution, with the exact same customer charge.
4. **Older requests do not acquire missing evidence retroactively.** Existing
   provider-child evidence remains usable by the finalizer. Where neither saved
   nor obtainable provider evidence exists, the existing evidence window (default
   24 hours from dispatch) must expire before the finalizer issues its audited
   discretionary release. Check `evidence_window_until` for each pending attempt.
   Confirm `billing_settlement_discretionary_release` and successful outbox
   delivery; those releases charge the customer zero and record platform exposure.
5. Do not fabricate usage, delete reservations, change attempt states directly,
   shorten existing evidence deadlines, or disable billing to clear the backlog.
   Raising the count cap only adds temporary headroom and can accumulate more
   exposure; it is not the repair.

Historical reconciliation now compares exact decimal values rather than decimal
formatting, and recognizes only sub-microsecond timestamp precision discarded by
PostgreSQL. Real amount differences and differences of a stored microsecond still
raise findings. Newly created envelopes use microsecond timestamps consistently.

## Validation

`Test000097SettlementEvidenceSurvivesFailureAndFinalizerReplaysOnce` reproduces
the scale-six rejection on an isolated PostgreSQL database, retains evidence,
widens the column, replays through the finalizer and checks fencing and uniqueness.
`Test000097WidensLegacyUsageAndKeepsPrecisionOnRollback` checks partition precision
and forward/rollback/forward behavior. These tests do not repair a deployed database.

See also [billing operations](billing-activation-runbook.md) and
[billing reference](billing.md).
