# Contributing to Tokamak

Thanks for taking the time to improve Tokamak! This guide explains how to propose changes, run the required checks, and keep the documentation aligned with the codebase.

## Ways to Contribute

- **Report issues**: use GitHub Issues with reproduction steps, logs, and the commit hash you tested.
- **Feature proposals**: outline the use case, affected services, and expected APIs before opening a pull request.
- **Code changes**: bug fixes, new functionality, refactors, and automation scripts.
- **Docs and examples**: clarify setup steps, add API samples, or improve troubleshooting guides.

## Development Workflow

1. **Sync local environment**
   ```bash
   git checkout main
   git pull origin main
   ```
2. **Create a feature branch**
   ```bash
   git checkout -b feature/<short-description>
   ```
3. **Bootstrap tooling** (from `tokamak-services/`)
   ```bash
   make setup                # copies config/env.dev.example -> .env, scaffolds backups/ and logs/
   ```
4. **Bring the stack up** (from the repo root)
   ```bash
   make tokamak-up           # or make tokamak-up-dev on a fresh database
   ```

## Coding Standards

- **Language**: Go 1.26 across the service modules (`go 1.26.0`, `toolchain go1.26.11`; the Dockerfile builders pin the same release). Run `make fmt` before committing.
- **Static analysis**: `make lint` runs `go vet`, the Go lints (route manifest, forbidden headers, depguard, billing class, merged swagger) and five shell lints under `scripts/ci/`.
- **Swagger/OpenAPI**: run `make swagger` after changing core HTTP handlers, or `make swagger-all` when auth is also touched.
- **Configuration**: add new env vars to the service's config reader (for core, `services/core/internal/config/config.go`), regenerate the catalog with `python3 scripts/configuration/catalog.py` from the repo root (see [configuration contract](reference/configuration-contract.md)), update `config/env.dev.example` / `config/env.prod.example`, and `docs/reference/env.md`.
- **Documentation**: update the relevant guide plus `docs/README.md` when adding or moving features.
- Read [../AGENTS.md](../AGENTS.md) first — R1–R12 are non-negotiable, and R7/R11/R12 in particular will fail CI if ignored.

## Required Test Matrix

Run the smallest set that covers your change. All `make` targets below are run from `tokamak-services/`.

| Change type | Minimum commands |
| --- | --- |
| Library or helper updates | `make test` |
| Changes inside one module | `go -C services/<module> test ./...` |
| New or changed HTTP route | `make test` + `make lint` (the route-manifest lint is what catches a missing `RoutePolicy`) |
| Auth, RBAC, or delegation | `make test` + `make test-e2e-auth` + `make test-e2e-delegation` |
| Cross-service or infra updates | `make test` + `make test-e2e-all`, then `make tokamak-up` + `make tokamak-health` from the repo root |
| Frontend | `cd tokamak-web && npx tsc -b` |
| Documentation-only | A markdown/spell checker of your choice, plus a link check |

Before pushing, make sure the tree is clean:

```bash
make fmt
make lint
make test
git status -sb         # no unexpected files
```

## Commit and PR Guidelines

- Keep commits focused; split large work into logical chunks.
- Write descriptive messages (for example `feat(response-api): add SSE streaming`).
- Reference the related issue in the pull request body (`Fixes #123`).
- Include screenshots or log excerpts when they clarify behaviour.
- For documentation-heavy PRs, mention which guides or runbooks were updated.

## Documentation Expectations

- [`../README.md`](../README.md) must stay aligned with the default Docker Compose workflow.
- [`quickstart.md`](./quickstart.md) is the canonical local-setup guide; keep it in sync with the Makefile targets.
- [`README.md`](./README.md) is the sitemap; add or move entries there whenever you add documentation elsewhere.
- If you add or change an HTTP route, update [`reference/api.md`](./reference/api.md).
- If you add an environment variable, update [`reference/env.md`](./reference/env.md).
- If you change how a request is authorized, update [`architecture/rbac.md`](./architecture/rbac.md) and [`architecture/url-pattern.md`](./architecture/url-pattern.md).
- Public-facing behaviour also lives in `tokamak-docs/content/docs/` — that site has a build (`pnpm build` in `tokamak-docs/`) which fails on a dangling nav entry, so update the folder's `meta.json` whenever you add or remove a page.

## Testing Secrets

Do **not** commit real keys or tokens. Place new variables in `config/env.dev.example` and document how to obtain them. For CI-only secrets, describe the expectation inside `config/secrets.env.example`.

## Opening the Pull Request

1. Push your branch: `git push origin feature/<short-description>`
2. Create a PR against `main`
3. Fill out the PR template, including:
   - Motivation / context
   - Testing evidence (commands + output summary)
   - Docs updated checklist
4. Respond to review feedback promptly; squash or rebase only when requested.

## Code of Conduct

Be respectful, stay constructive, and follow project maintainers' guidance. By participating you agree to uphold the community standards.
