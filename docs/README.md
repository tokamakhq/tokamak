# Maintainer documentation

Repository-wide documents that are not part of the product map. This directory holds repository-wide documents for people and agents maintaining `tokamakhq/tokamak`, not for customers. The public site is [tokamak-docs](../tokamak-docs/README.md); backend contracts, references and runbooks are under [tokamak-services/docs](../tokamak-services/docs/README.md).

Root entry points: [README.md](../README.md) (overview and setup), [ARCHITECT.md](../ARCHITECT.md) (business and architecture map), [INDEX.md](../INDEX.md) (business task to code), [AGENTS.md](../AGENTS.md) (working rules).

> **Migration numbers.** Older plans, reviews and reference pages cite migration numbers such as `000148` or auth `000046`. Those refer to the history before the open-source release, when each service's chain was squashed into one `000001_baseline`; the objects they describe are in the baseline.

## Operate

| Document | What it covers |
|---|---|
| [deployment.md](deployment.md) | What you deploy, Docker Compose and Kubernetes notes, billing's fail-closed settings, database migrations |
| [onboarding.md](onboarding.md) | The short path: `make tokamak-start`, `make tokamak-onboard`, `make tokamak-doctor`; presets, flags, idempotency, pointing the CLI at your gateway, troubleshooting; images under `assets/onboarding/` |
| [launch-claude-local.md](launch-claude-local.md) | Verified `tokamak launch claude` against the local stack: the environment pair, model mapping, metering in `tokamak usage` and Analytics, what leaves your machine, an isolated-home trial, troubleshooting; images under `assets/launch-claude/` |
| [setup-walkthrough.md](setup-walkthrough.md) | Illustrated local setup: Docker Compose bring-up, sign-in, connecting an upstream provider, first metered inference, e2e results; images and video under `assets/setup-walkthrough/` |

The backend's own deployment reference (ports, environment, Compose fragments, Kubernetes notes) is [tokamak-services/docs/deployment.md](../tokamak-services/docs/deployment.md); operational runbooks are under tokamak-services/docs/rollouts.

## Plans

Design records for cross-project work. A plan describes the world at the time it was written; each carries a status banner and names the PRs that delivered it. Verify current behavior against routes, migrations and `ARCHITECT.md`, not against a plan.

| Plan | Topic |
|---|---|
| [insights-usage-mcp.md](plans/insights-usage-mcp.md) | Email-bound OAuth Insights/usage MCP, consent UI and CLI bridge; default off per organization |
| [mcp-service-tokens.md](plans/mcp-service-tokens.md), [mcp-organization-tokens.md](plans/mcp-organization-tokens.md) | Server-side MCP tokens, owned by the organization |
| [faithful-router.md](plans/faithful-router.md) | The router forwards request bodies byte-for-byte; no prompt orchestration or Responses emulation |
| [billing-ux-simplification.md](plans/billing-ux-simplification.md) | One balance card, focused Add credit and auto top-up flows, payment history |
| [data-capture-member-self-export.md](plans/data-capture-member-self-export.md) | Members export only their own captured requests, opt-in per organization |
| [agents-service-accounts.md](plans/agents-service-accounts.md) | Organization agents on service accounts |
| [guardrails-and-pii.md](plans/guardrails-and-pii.md) | Organization guardrail policies: secrets and PII screening |
| [personal-and-shared-organization-onboarding.md](plans/personal-and-shared-organization-onboarding.md) | Personal and shared organization onboarding |
| [voice-tts-stt-realtime.md](plans/voice-tts-stt-realtime.md), [tts-speech-endpoint.md](plans/tts-speech-endpoint.md) | Realtime, transcription and text-to-speech APIs |
| [web-search-fetch.md](plans/web-search-fetch.md) | `POST /v1/web_search` and `/v1/web_fetch` |
| [tokamak-lite.md](plans/tokamak-lite.md) | Tokamak Lite: one app container plus PostgreSQL, billing off, local email-and-password login |

Backend-scoped plans (tenancy and access control, multi-provider billing, tokenomics) stay under [tokamak-services/docs/plans](../tokamak-services/docs/plans/).

## Reviews

Dated review and observation records go in `docs/reviews/` (repository-wide) or `qa/reviews/` (QA flows). They document evidence at a baseline commit and are never updated to describe the present.

## Where a new document goes

- Repository-wide operational guide: here, top level.
- A plan or design record spanning more than one project: `docs/plans/`. Backend-only: `tokamak-services/docs/plans/`. Decisions with alternatives: an ADR under `tokamak-services/docs/adr/`.
- A dated review or observation record: `docs/reviews/`, or `qa/reviews/` when it belongs to a QA flow.
- Product behavior, page maps and verification limits: `ARCHITECT.md`, kept current rather than appended to.
- Customer-facing guidance: `tokamak-docs/content/docs/`.

Do not add new documents to the repository root. Besides the four entry points above it holds only the standard open-source files (`LICENSE`, `NOTICE`, `CONTRIBUTING.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md`).
