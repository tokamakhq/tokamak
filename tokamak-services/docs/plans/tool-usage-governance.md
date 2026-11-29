# Tool usage, telemetry and governance plan

Prepared 2026-09-08 before implementation for maintainers and organization admins.
Scope: launched coding-client adoption, inference usage and supplemental client
activity. Local checks only; no Docker or running deployments. The planning tool
is unavailable; this file records the research plan and progress instead.

1. Discovery (complete): trace metering, analytics scope, OTLP and quota/credit
   finalization; inspect primary OpenTelemetry, OWASP, FinOps and NIST sources.
2. Follow-up (complete): resolve tool-execution meaning, identity trust, cumulative
   metrics, unsupported signals and the existing analytics double-counting defect.
3. Implementation (complete in the PR stack): nonbilling telemetry storage, JSON/protobuf
   logs/metrics/traces, authoritative tool insights, client attribution and UI.
4. Verification: local Rust, backend and shared/web/admin checks passed; docs and
   maintenance skills are implemented. PR review follow-up continues. PostgreSQL
   migration execution and live client tests remain unrun under the local-only
   constraint. The broader Git Bash installer/orchestration suites failed.
   No deployment claims without deployment evidence.

## Evidence and decisions

[OpenTelemetry GenAI metrics](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-metrics.md)
remain Development (reviewed 2026-09-08). Tool-execution metrics count client
executions, including failures, and exclude provider-hosted tools. Requested
functions in model output are not proof of execution. Client reports are
supplemental activity, not financial evidence.

[GenAI spans](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-spans.md)
distinguish inference and execute_tool operations. Sensitive content is opt-in.
Store bounded sanitized metadata; omit prompts, arguments/results, raw bodies,
credentials and arbitrary user attributes from default analytics.

[OWASP authorization guidance](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)
requires server-side checks. Declared client labels must never select an org,
change pricing, bypass quotas or attest an executable. Existing authenticated
organization/team/user/key controls remain authoritative.

[Unbounded Consumption](https://genai.owasp.org/llmrisk/llm102025-unbounded-consumption/)
(OWASP, 2025) supports quotas, rate controls and monitoring.
[Excessive Agency](https://genai.owasp.org/llmrisk/llm062025-excessive-agency/)
concerns downstream authority: the inference router cannot enforce every local
shell, filesystem or MCP permission.

[FinOps unit economics](https://www.finops.org/framework/capabilities/unit-economics/)
and [allocation](https://framework.finops.org/framework/capabilities/allocation/)
support consistent scopes and denominators. Report request share including unknown
tools, active credential owners, requests per elapsed minute, known status/error
coverage, tokens and exact usage costs. Consumption is not productivity; usage
cost is not wallet debit. Seat adoption needs eligibility history we do not have.

[NIST AI RMF Core](https://airc.nist.gov/airmf-resources/airmf/5-sec-core/)
(1.0, 2023) supports documented limitations and monitoring. Apply this through
coverage indicators and links to existing governance, without invented thresholds,
compliance claims or tool-based surcharges.

## Repository findings and remaining gaps

Routed sources are proxy, passthrough and image. OTLP logs historically entered
token_usage without execution IDs or reservation groups: analytics could count
them alongside routed usage, but no second wallet debit or quota finalization
occurred. Existing rollups have no source dimension and may retain historical
imports. New tool insights must query authoritative raw sources and disclose
retained-window limits.

Before this change, metrics/traces returned 501 and logs accepted a narrow JSON vocabulary.
The new table retains sanitized samples with authenticated scope and replay
identity. Keep cumulative/delta semantics; do not sum cumulative reexports.
Launches, installs, actual human operators and task outcomes cannot be inferred
from API counts. All consequential distinctions have primary support; discovery
stopped when further searches were unlikely to change the implementation decision.
Live ingestion, client-version compatibility and production coverage remain open.

## Backend implementation and validation

Migration 000095 adds a separate activity store. OTLP JSON/protobuf and gzip use
standard wire types, 10 MiB compressed/decompressed and 2,000-record limits,
authenticated tenant/owner/key scope, transactional replay deduplication, and
partial-success acknowledgments. Activity expires after 93 days in the daily
maintenance job, independently of financial usage retention. Prompts, arguments,
results, log bodies and arbitrary attributes are not stored. Metrics retain
sample/temporality semantics; the API counts samples, never sums cumulative values.

`GET <usage analytics surface>/tools` reuses every existing surface policy and
filter wall, with a 92-day maximum. Provider filtering disables client activity
because telemetry does not establish a routed provider. The report includes
usage/status coverage inputs and explicit interpretation warnings. Client names
are normalized into a bounded vocabulary; unrecognized values become `unknown`.

Local validation: `make lint test` passed across services; Wire and core Swagger
regenerated. Tests cover sanitization, protobuf/JSON equivalence, gzip bounds,
partial acknowledgement, replay scope, trace identity, exact costs and scoped
analytics. A real-Postgres migration/replay/atomicity test is present and skips
without `TOKAMAK_CORE_TEST_DB_DSN`; no database or Docker was started. Repository
`make fmt` encounters duplicate-directory concurrent formatting on Windows;
changed Go files were formatted directly. UI and integration attribution follow
in dependent PRs. Historical imported rollups are not rewritten by this migration.

Review follow-up: migration 000095 grants SELECT/INSERT/DELETE on the new activity
table to existing explicit token_usage INSERT grantees with SELECT. This preserves
separate maintenance/runtime deployments without granting PUBLIC or maintenance
rights. The PostgreSQL regression creates a transaction-scoped test role and
checks runtime access; it requires a configured test DB with CREATEROLE.

Server-first metering verification: Claude Pool is a credential source on the
normal `/v1/messages` admission/forward/usage path (`Source: proxy`). OTLP remains
available as authenticated client activity for Pool sessions, but cannot enter
usage intake: Record/Submit reject legacy OTLP sources before pricing, persistence
or reservation finalization. Removed the obsolete OTLP-authority selector. A local
regression records one pooled server event and rejects repeated OTLP submissions
without increasing usage rows or quota finalizations. This does not rewrite old
rollups or claim production ledger reconciliation.

The same rejection now applies inside the batch writer and durable journal replay,
including events that request quota finalization without a usage row. Legacy OTLP
journal entries are retained with `usage_journal_nonbilling_telemetry_retained`
errors for operator reconciliation; valid server entries in the page still
progress. They are neither acknowledged nor converted into financial usage.
Mixed Pool/OTLP replay and batch regressions verify exactly one server usage row
and finalization, with the legacy client reports excluded.

Focused merge review: tool groups and their overall denominators now use one PostgreSQL grouping-sets statement, so concurrent inference cannot produce inconsistent shares between separate reads. Overall distinct owners/keys and latency percentiles remain independently aggregated. An opt-in PostgreSQL regression covers mixed sources, tenant scope, overlapping credential owners, exact costs, unknown labels and empty windows; it remains unexecuted locally without a test database.
