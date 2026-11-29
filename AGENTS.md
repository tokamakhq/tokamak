# Repository agent guide

This file governs the whole `tokamakhq/tokamak` repository and is the only agent entry point at the root. The additional rules in [tokamak-services/AGENTS.md](tokamak-services/AGENTS.md) govern backend work; read applicable nested instructions before editing their subtree. Do not add tool-specific duplicates of this guide (`CLAUDE.md`, `.cursorrules` and similar) at the root.

## Start here

1. [README.md](README.md): product overview, local setup and repository layout.
2. [ARCHITECT.md](ARCHITECT.md): business actors, current page map, workflows, ownership and implementation limits.
3. [INDEX.md](INDEX.md): the UI, backend and persistence paths for the business area being changed.
4. [docs/README.md](docs/README.md): repository-wide deployment guide and cross-project plans.
5. For backend work, [the service contract](tokamak-services/AGENTS.md) and [backend documentation](tokamak-services/docs/README.md).

## Product scope

Tokamak is an AI model API router with account/organization management, API keys, provider/model/pricing administration, usage limits/analytics and prepaid billing. Customer/org administration belongs in `tokamak-web`; cross-tenant operations belong in `tokamak-admin`. `tokamak-cli` is Rust: it handles authentication, agent launch, usage, configuration, updates and local orchestration.

Keep these distinctions explicit:

- RBAC (`platform` / `org` / `team`), usage limits (`platform` / `organization` / `team` / `user` / `agent`) and money/credit admission are different systems.
- Platform standing does not grant tenant-internal authority. An organization's active context and an API key's bound organization are not interchangeable.
- Personal and shared organizations use the same billing machinery. `is_personal` changes account presentation/provisioning, not the ledger model.
- Claude Pool is a server-side credential source on the normal inference path; clients must not receive pooled secrets.
- Bring your own key (an organization's own provider keys) is metered at the organization's internal price and never charged; its secrets are write-only and are sent only to the template's official endpoint.
- Data capture records are never billing evidence and never grant scope; cost stays on `token_usage`. Request tags (`X-Tokamak-Tag`) are caller-declared labels, never authorization, routing or pricing inputs. Their one admission role is an agent's own tag budgets: only a request on that agent's key, only narrowing what the agent may already spend, never raising it.
- Guardrail events are never billing evidence and never authorization. A policy is chosen by the API key and its bound organization only; no header or tag selects, skips or weakens it. Mask/cloak is the one organization-configured body edit beyond the model id and stream usage.
- Billing deposits, saved cards, receipts, auto top-up, disputes and operator refunds are implemented but configuration-dependent. Do not describe them all as roadmap items or assume they are enabled in every deployment.
- `/admin/organization/access-control` and `/account/sessions` are placeholders. Model/provider access-policy evaluation is not wired into direct inference; only the `tokamak/auto` router filters its candidates through it. Legacy redirects are not separate working features.
- FOCUS export is deferred from the verified product scope; do not describe it as a verified shipped capability. Analytics shows usage costs and settlement status, which must not be equated with wallet debits.

## Working rules

- Trace a change from route/navigation to service client, backend policy, handler/domain and persistence. Update the relevant documentation when user-visible behavior or a boundary changes.
- Preserve caller scope, owner-floor checks, typed permissions, the platform/org wall, key-class restrictions and financial idempotency. UI gates supplement backend authorization.
- Use permission-based UI gates against the active organization, including delegated billing/limit access and member-readable directories. Preserve the fixed role model and custom-role denial. Keep both apps' RBAC stores aligned with auth.
- On organization or identity changes, invalidate scoped state. Billing responses must match the server-asserted acting organization; never display a late response under a different account.
- Keep exact money as decimal strings and backend money types. Use typed billing operations, never ad-hoc writes to financial tables. Distinguish a customer credit refusal from a service outage.
- Preserve frozen API compatibility and raw-body forwarding, including its explicit model-substitution and stream-usage exceptions. Do not add server-side tool execution: model requests are never intercepted to run tools. The standalone `POST /v1/web_search` and `/v1/web_fetch` APIs, which a client calls itself, are the documented exception to raw-body forwarding ([reference](tokamak-services/docs/reference/web-search.md)).
- Use root `packages/ui` for shared primitives/tokens and `packages/analytics` for shared analytics UI. Do not recreate nested `packages/ui` copies.
- Use immutable Zustand updates and specific TypeScript types. Follow the existing route/service/store separation.
- Treat route manifests, migrations and executable configuration as stronger implementation evidence than historical plans or generated prose. Each Go service has a single `000001_baseline` migration; check the current tree before adding a migration, and never take a number from an old document.
- Never include `.env`, `.secrets`, tokens, customer records or real payment data in documentation or examples.
- A documentation walkthrough is read-only against deployed data unless the maintainer authorizes test mutations. Record blocked or unobserved pages and the reviewed revision; do not report a live test based only on source code.
- Preserve unrelated working-tree changes. Do not create commits or push merely because documentation was updated.
- Save local screenshots under `todos/screenshots/`. Never commit them or force-add anything under `todos/`, which stays ignored by Git.

## Documentation layout

The repository root holds four documents plus the standard open-source files (`LICENSE`, `NOTICE`, `CONTRIBUTING.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md`): `README.md`, `AGENTS.md`, `ARCHITECT.md` and `INDEX.md`. Everything else has a home:

| Kind of document | Where it goes |
|---|---|
| Repository-wide operational guide (deployment, self-hosting) | [docs/](docs/README.md) |
| Images and video that illustrate a document | `docs/assets/<topic>/`, committed and kept small (compressed PNG, short MP4), never secrets; `todos/screenshots/` stays an ignored scratch area |
| Cross-project plan or design record | `docs/plans/`, with a status banner naming the delivering PRs |
| Dated review or observation record | `docs/reviews/` (repository-wide) or `qa/reviews/` (QA flows) |
| Backend contract, reference, ADR, plan or runbook | `tokamak-services/docs/` |
| Per-project setup and reference | that project's `README.md` and `docs/` |
| Customer-facing guide | `tokamak-docs/content/docs/` |

`ARCHITECT.md` describes the current state. Update the section that changed instead of appending a dated addendum; dated evidence belongs in a review record. A delivered plan is not deleted: give it a status banner and leave it in `docs/plans/` or `tokamak-services/docs/plans/`.

## Validation

Run commands from the repository root unless a command explicitly changes the directory. Choose checks for the area changed; documentation-only changes require link/path, example and diff checks, not a full application rebuild.

| Area | Checks |
|---|---|
| Customer web | `pnpm --filter @tokamak/web exec tsc -b`; `pnpm --filter @tokamak/web test`; lint/build as relevant |
| Platform console | `pnpm --filter @tokamak/admin exec tsc -b`; `pnpm --filter @tokamak/admin test` |
| Go backend | `make -C tokamak-services fmt lint test`; targeted module tests and required migration/DB checks from nested AGENTS |
| Rust CLI | `cargo fmt --manifest-path tokamak-cli/Cargo.toml --check`; `cargo test --manifest-path tokamak-cli/Cargo.toml` |
| Browser QA | Follow [qa/README.md](qa/README.md); tests can create/revoke keys or alter fixtures, so use the intended test environment |
| Onboarding script | `python3 -m unittest discover -s scripts/onboard/tests -p 'test_*.py'`; `bash -n` and `shellcheck -S warning scripts/onboard/e2e.sh`; the real check is `bash scripts/onboard/e2e.sh` on a fresh isolated stack |
| Markdown | Verify relative links/anchors and commands against source; run `git diff --check`; distinguish code-verified from deployment-verified claims |

For every handoff, report what changed, how it was checked and any remaining verification limitation.

## Client integration maintenance

For adding or upgrading launched tools, use the repository
[tool integration skill](.agents/skills/tokamak-tool-integration/SKILL.md).
For attribution, adoption metrics or client activity, use the
[telemetry skill](.agents/skills/tokamak-tool-telemetry/SKILL.md).
These supplement this guide; client labels never establish authorization,
financial usage or proof of local tool execution.
