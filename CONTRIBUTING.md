# Contributing to Tokamak

Thanks for helping improve Tokamak. This page is the short version; the detailed backend
process is in [tokamak-services/docs/contributing.md](tokamak-services/docs/contributing.md).

By participating you agree to the [Code of Conduct](CODE_OF_CONDUCT.md). Report security
problems privately as described in [SECURITY.md](SECURITY.md), never in a public issue.

## Ways to contribute

- **Bug reports and feature requests:** open an issue using the templates. Include the
  commit you tested, reproduction steps and logs with secrets removed.
- **Code, tests and docs:** open a pull request. For anything larger than a small fix,
  open an issue first so we can agree on the approach.
- **Questions:** use [GitHub Discussions](https://github.com/tokamakhq/tokamak/discussions); see [SUPPORT.md](SUPPORT.md).

## Development setup

Prerequisites: Docker Engine 24+ with the Compose plugin, `make`, Go (see
`tokamak-services/services/core/go.mod`), Node 22+ with pnpm 10+, and a recent Rust
toolchain for the CLI.

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
pnpm install
make tokamak-setup && make tokamak-up-dev && make tokamak-health
```

[README.md](README.md) has the full quickstart and [AGENTS.md](AGENTS.md) maps the repository.

## Before you open a pull request

Run the checks for the area you changed:

| Area | Command |
|---|---|
| Go services | `make -C tokamak-services fmt lint test` |
| Customer web | `pnpm --filter @tokamak/web exec tsc -b && pnpm --filter @tokamak/web test` |
| Admin console | `pnpm --filter @tokamak/admin exec tsc -b && pnpm --filter @tokamak/admin test` |
| Rust CLI | `cargo fmt --manifest-path tokamak-cli/Cargo.toml --check` and `cargo clippy --manifest-path tokamak-cli/Cargo.toml --locked --all-targets -- -D warnings` and `cargo test --manifest-path tokamak-cli/Cargo.toml` |

Format only the files you touched. Keep pull requests focused: one concern per PR, with tests
for behaviour changes, and update the documentation when user-visible behaviour or a
boundary changes.

## Rules that are easy to break

These are enforced by CI and reviewers; the reasons are in [AGENTS.md](AGENTS.md) and
[tokamak-services/AGENTS.md](tokamak-services/AGENTS.md).

- The three inference route families are wire-frozen. Do not change their paths, auth shapes,
  bodies or SSE event names.
- Authorization lives in the auth service. UI gates supplement, never replace, backend checks.
- Money is a decimal string and moves only through typed billing operations, with idempotency.
- Database migrations are monotone: pick the next number, merge in ascending order, and never
  edit a migration that has shipped in a release.
- Never commit secrets, `.env` files, customer data or real payment data.

## Commits and pull requests

- Use [Conventional Commits](https://www.conventionalcommits.org/) (`fix(core): ...`,
  `feat(web): ...`, `docs: ...`, `chore(deps): ...`).
- Fill in the pull request template. A maintainer reviews every PR; CI must be green.
- By contributing you agree your work is licensed under the
  [GNU Affero General Public License v3.0](LICENSE) (`AGPL-3.0-only`). We use the
  Developer Certificate of Origin: sign off your commits (`git commit -s`).
