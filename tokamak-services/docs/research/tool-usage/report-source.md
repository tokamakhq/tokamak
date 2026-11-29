# Tool usage evidence and implementation decision

Research completed 2026-09-08 for Tokamak launcher adoption, metering and governance.
The [research plan](../../plans/tool-usage-governance.md) records discovery,
repository findings and primary evidence. The maintained
[implementation report](../../reference/client-telemetry.md) contains the resulting
metric definitions, evidence table, source citations, controls and validation limits.

The decision is to combine authoritative routed usage with a separately scoped,
nonbilling activity store. This answers how much each observed client contributes
to requests/tokens/cost, which credential owners use it, and which client executions
are reported. It deliberately leaves human seat adoption, productivity and task
success unanswered because no trustworthy eligibility/outcome evidence exists.

OpenTelemetry distinguishes inference from client tool execution and labels its
GenAI conventions Development. FinOps supports explicit units and allocation;
OWASP requires trusted authorization and bounded consumption; NIST supports
monitoring and documented limits. Their application here is an engineering
judgment, not a mandated billing factor or compliance assessment. No source
supports multiplying charges by a caller-declared tool label.

Repository tracing found the old OTLP importer could duplicate analytics alongside
routed records, without a second wallet settlement. Migration 000095 separates
future activity; the raw-source Tools query avoids historic OTLP rows. Historical
rollups require a separately reviewed reconciliation strategy before any rewrite.

Unresolved empirical questions: exporter/version coverage, installed desktop
profile behavior, real model/tool compatibility and production migration/replay
performance. These require an authorized deployment and were not tested locally.
Discovery stopped after primary evidence resolved the consequential design choices;
further source searches would not replace these missing deployment observations.
