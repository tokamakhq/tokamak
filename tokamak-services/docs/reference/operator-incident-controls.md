# Operator incident controls

Scope: operator incident controls, source baseline `4fe1d0a4`. This is a source-verified runbook, not
evidence of a production incident exercise. On-call uses the platform console,
not an organization's settings page. Platform standing grants no tenant authority.

## First response

1. Record the band, deployed revision, affected route/model, onset and incident
   owner. Capture status/error codes and execution IDs without prompts or secrets.
2. Distinguish credit refusal, usage-budget exhaustion, traffic refusal, upstream
   failure and an unknown/unreachable dependency. A customer credit refusal is
   not a service outage. Do not turn off financial checks to treat traffic loss.
3. Open `/platform-settings` for the incident-controls summary and `/traffic-limits`
   for the typed enforcement editor. The former shows one core replica's applied
   state alongside stored-change actor/time, not every replica's convergence.
4. Record current values and the narrowly scoped intended change. Obtain the
   incident owner's approval, change one control at a time, and set a revert time.

## Control map

| Symptom | Surface / control | Effect and risk |
|---|---|---|
| Concurrency refusal | Traffic limits; `enforce.disable_concurrency` | `false` enforces, `true` bypasses this refusal. Prefer correcting a scope's ceiling over a global bypass; bypass can exhaust capacity. |
| Request/token-rate refusal | Traffic limits; `enforce.disable_rate` | Disables rate refusals, not credit/budget admission. Zero numerical limits mean unlimited. |
| Upstream 429 cooldown | Traffic limits; `enforce.disable_cooldown` | Ignores cooldown refusals while disabled; **does not clear existing cooldown records**. Re-enable only after checking upstream recovery. |
| Excessive future cooldown | Traffic limits; `INFERENCE_COOLDOWN_MAX` | Changes the maximum for newly applied cooldowns (validated 1 second–15 minutes). It is not an active-cooldown release operation. |
| Silent provider stream | Platform settings; `STREAM_IDLE_TIMEOUT` | Ends upstream silence. Zero disables this protection; client keep-alives are not provider activity. |
| Edge idle disconnect | `STREAM_KEEPALIVE_INTERVAL`, `STREAM_EARLY_COMMIT_AFTER` | A supported SSE dialect can emit keep-alives/early headers. Disabling keep-alives also disables early commit; neither raises the edge's absolute timeout. |
| Runaway generation | `STREAM_TIMEOUT` | Whole-exchange backstop; restart-class. Must align with billing reservation lifetime and the actual edge policy before rollout. |
| AZ-29 pricing overage breaker | Billing escalation, not a traffic switch | Investigate `(producer, provider, pricing_version)` and excess evidence. The domain has `Breaker.Clear`, but no supported admin reset route exists on this baseline. Do not issue ad-hoc financial-table writes. |

## Authorization, audit and verification

`GET /v1/admin/config`, `PATCH /v1/admin/config/:settingKey` and the typed
`GET/PUT /v1/admin/traffic-policy`
surface require platform `admin.settings.manage`; gateway and core enforce it.
Use the per-key config route for a setting update. Traffic/config writes use
`AdminAuditLogger`; audit records identify action/key/actor/status and deliberately
omit arbitrary setting values. Stored actor/time is not a complete audit history.

After a change, refresh the applied value, distinguish pending restart from
online application, and inspect each replica's refusal/error rates. For gateway
settings, allow for the polling interval; a successful save is not confirmation
that every gateway applied it. Use only intended synthetic fixtures for active
verification. Restore the recorded prior values when the incident ends; do not
use “reset all to environment” as a narrow rollback.

Record before/after state, approver, audit evidence, affected scope, verification,
and rollback time in the incident record. Notification delivery is not automatic
on this baseline: notify on-call through the established channel and record it.

## Explicitly unfinished

- Audited AZ-29 reset route/action with required human reason and financial review.
- Scoped active-cooldown release with concurrency/race coverage.
- Durable notification-outbox integration.
- Complete cross-service switch inventory and production reset acceptance.

The summary page and this runbook do not claim those operations exist. Billing
activation and financial rollback follow the
[billing activation runbook](billing-activation-runbook.md), not traffic toggles.
