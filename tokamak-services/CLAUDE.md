# CLAUDE.md

> Pointer file. Claude Code reads this automatically; the actual contract lives in [AGENTS.md](./AGENTS.md).

Also read the repository-wide [AGENTS.md](../AGENTS.md) and business map [ARCHITECT.md](../ARCHITECT.md).
The latter covers customer/platform workflows, current billing and CLI capabilities, and placeholders.
Local CLI orchestration lives in `tokamak-cli`, not in this backend.

## Read first

0. **What this is:** Tokamak is an AI API router — one authenticated, metered, multi-dialect API in front of many upstream model providers. It is *not* a project-management or agent platform; a depguard fence keeps such packages out of core. Four service binaries: gateway (`:8080`, the only public listener), core (`:8090`), auth (`:8092`), billing (`:8093` — owns the money core: wallets, grants, the append-only ledger, credit authorizations; see AGENTS.md R12 for the rules that apply inside it).
1. [AGENTS.md](./AGENTS.md) — the contract: 12 non-negotiable rules (R1–R12), common task patterns, key file paths, test commands, pre-commit checklist. Applies to every AI coding agent (Claude Code, Cursor, Copilot, Codex, …), not just Claude.
2. [docs/README.md](./docs/README.md) — task-oriented documentation index. "How do I do X?" starts here.
3. [docs/architecture/overview.md](./docs/architecture/overview.md) — full architecture deep-dive. Load when answering structural questions.

## Repository placement

This directory is the `tokamak-services` backend of the `tokamakhq/tokamak` repo. When docs refer to `services/core/...` they mean `tokamak-services/services/core/...`. Docker Compose wiring is at `infra/docker/tokamak` (repo root); the repository ships no Kubernetes chart.

Sibling projects at the repo root: `tokamak-web` (customer app), `tokamak-admin` (platform/tenant admin console), `tokamak-docs` (public docs site), `tokamak-cli` (Rust CLI), `packages/ui` (`@tokamak/ui`, the canonical design system).

Use `make tokamak-*` targets from the repo root (e.g. `make tokamak-up`, `make tokamak-health`) or `make` from `tokamak-services` for the workspace-local equivalents.

## Why this file is short

AGENTS.md is the single source of rules and docs/README.md the single task index; this file only points, so the two cannot drift. Add Claude-Code-specific notes (tool-use conventions, slash commands) below this line only if they do not belong in AGENTS.md — keep them concise.
