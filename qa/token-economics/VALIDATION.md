# Token economics local validation

Reviewed 2026-09-10.

## September 10 results

| Area | Checks and result |
| --- | --- |
| Backend | `make -C tokamak-services test`, `lint` and `build` passed. Gateway non-short tests passed. |
| Core database | Full migration and repository regression runs against isolated PostgreSQL 18. Fixture failures from the new schema and local-time rollup dates were corrected; every affected test passed on rerun. Migration 97 full suite passed; final stacked settlement/dimensions/consistency/98/99 rerun passed in 69.578 seconds. |
| Auth database | Full DB-enabled run; updated permission-catalog fixture counts; affected package rerun passed. Migration 27 permissions checked. |
| Billing database | Full DB-enabled suite passed, including ledger, deposits and settlement paths. |
| New economic boundaries | Exact-decimal quote ranking and approval gate; raw forwarding; reporter ownership; exclusive attribution; replay/amendment; late usage; migration up/down/up; signed webhook tampering/replay; head-specific CI; neutral check reconciliation; queue leasing; installation isolation; comparison gates; promotion expiry/revocation passed. |
| Customer web | Type check and production build passed; 456 tests passed. |
| Platform console | Type check and production build passed; 19 tests passed. |
| Shared analytics | 63 tests passed. |
| Rust CLI | Format check and 289 tests passed on Windows. Linux binary built from the same source with pinned Rust 1.96.1. All 10 local black-box suites passed: 253 assertions, zero failures, 10 environment-dependent skips. The orchestration suite explicitly verifies a persisted economic run ID and completed server run. |
| Reporting Action | `node --test .github/actions/report-outcome/report.test.cjs`: 3 tests passed. Actionlint passed; GitHub workflow security audit passed after disabling checkout credential persistence. |
| Pilot harness | `python -X utf8 -m unittest discover -s qa/token-economics`: 3 tests passed. Dry run produced the 40-development/10-holdout protocol without network inference. |
| Generated files and docs | Swagger and Wire generation completed; frontend route manifests generated; changed documentation paths and `git diff --check` passed. |

## Reproduction notes

Run application checks from the repository root as documented in the root agent guide. Database package commands run from their Go module directories. Use isolated UTF-8 databases and the existing harness variables: `TOKAMAK_TEST_DATABASE_URL` for core migration tests, `TOKAMAK_CORE_TEST_DB_DSN` for core repositories, `TOKAMAK_AUTH_TEST_DB_DSN` and `TOKAMAK_BILLING_TEST_DB_DSN` for their modules. Do not point these at shared or deployed data.

Core DB packages must run serially (`go test -p 1 ./...`) when sharing a database. Parallel execution produced fixture interference, which was eliminated by isolated databases and serial execution.

Run the Linux black-box suite with `TOKAMAK_E2E_BINARY` pointing to the locally built Linux binary, `TOKAMAK_E2E_SKIP_LIVE=1`, and a fresh sandbox path in `TOKAMAK_E2E_CONFIG_DIR`, then execute `bash tokamak-services/tests/e2e/cli/run-tests.sh`. Its 10 skips concern absent prior/global installation, the PowerShell installer on Linux, and unavailable real Claude CLI passthrough. Mock API and orchestration tests execute locally.

## September 10 limits

Docker did not start on this host; DB tests used native PostgreSQL, and application builds ran directly. A deployed multi-service browser journey and container startup were not verified locally. The grandfather fence's shell wrapper skipped Git-base discovery on Windows; the grandfather subtree was independently checked unchanged against `origin/main`.

No real GitHub App installation, paid provider call, deployment, production workload or 14-day pilot was performed. The optional integration stays disabled until configured. HTTP and database fixtures establish local behavior, not production credentials or realized token/cost savings. The pilot remains an A/A control until a candidate intervention is declared. FOCUS and supplier-invoice/expansion work remain explicitly deferred by the plan.

GitHub CI status is available on the PRs and is separate from these local results. No PR was merged or deployed during validation.

## September 12 revalidation

Rebased the stack onto main's configuration and settlement-recovery changes.
Core migration 97 remains the existing settlement-recovery migration; economics
now uses 98 (cost provenance), 99 (workload runs), and 100 (GitHub evidence).
Auth adds migration 27. Migration 98 adds its constraint NOT VALID; the run
triggers in 99 and 100 skip requests without a run ID.

- Full short backend suite and backend lint passed. Full DB-enabled core run
  passed all packages except one recovery fixture that attempted to change a
  column type while an UPDATE OF trigger existed. The fixture now preserves and
  restores that trigger around its legacy-schema simulation. All affected
  migrations 97–100 passed on rerun, including the later trigger filters.
- Full DB-enabled auth and billing suites passed against separate local UTF-8
  databases. No test harness used a deployed database.
- Customer web: 456 tests, type check and production build passed. Platform
  console: 19 tests, type check and production build passed. Shared analytics:
  63 tests passed. The Windows Rust CLI suite passed. The Linux CLI rebuilt
  with Rust 1.96.1 and all 10 black-box suites passed (253 assertions, zero
  failures, 10 environment-dependent skips). Wire and all Swagger generation
  passed; the combined schema was refreshed with the new economics routes.
- Final focused routing, price snapshot, supplier completeness, gateway policy,
  outcome reconciliation and GitHub service/repository tests passed. Reporting
  Action and pilot harness each passed all three tests.
- Docker became available. An isolated Compose project built and started all
  four services with local PostgreSQL, Redis, preview identity and usage stub.
  A real gateway request attached 20 tokens to a run; ending the run, reporting
  and accepting its outcome succeeded. An experiment with insufficient evidence
  was correctly refused promotion. GitHub configuration reported disabled.
  Billing bypass costs remained not_billed_bypass and incomplete supplier prices
  did not count as priced executions.

This supersedes the September 10 Docker limitation. It does not establish a live
GitHub App installation, paid-provider savings, or completion of the 14-day pilot.
Dev/staging deployment verification is recorded separately after merge.

Final September 12 checks: the full DB-enabled core suite passed cleanly,
including all migration tests in 525.992 seconds. Later batch ordering changes
passed the affected 98–100 stack again. Auth and billing full database suites
also passed. A real browser preview session displayed the completed run,
accepted outcome, 20-token attribution and separate bypass costs. The local
Compose gateway was configured to allow the loopback frontend origin for
credentialed preview login. This configuration change is confined to the
isolated local test stack.
