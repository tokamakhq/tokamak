# Insights MCP local acceptance

These commands use **synthetic disposable databases only**. Do not point the
fixtures at a deployment, mirror or customer database. No provider or payment
request is needed. The review baseline is
`606feda060948e0e569d181643265f317fa88a5b`; the new implementation is the scoped
working-tree change recorded in the delivering PR.

## Automated checks

From the repository root:

```sh
make -C tokamak-services lint test
cargo fmt --manifest-path tokamak-cli/Cargo.toml --check
cargo clippy --manifest-path tokamak-cli/Cargo.toml --all-targets -- -D warnings
cargo test --manifest-path tokamak-cli/Cargo.toml
pnpm --filter @tokamak/web exec tsc -b
pnpm --filter @tokamak/web test
pnpm --filter @tokamak/qa exec playwright test --config playwright.insights.config.ts mcp-connections.spec.ts
python3 scripts/configuration/catalog.py --check
git diff --check
```

The Playwright suite starts isolated Vite on `127.0.0.1:3127`, intercepts APIs and
blocks other origins. Its screenshots show **implemented UI with synthetic API
responses**, not a deployment. Owner/admin/billing/member authority, sensitive
consent, callback refusal, revoke, foreign-organization refusal and mobile layout
are covered. Screenshots go to ignored `todos/screenshots/insights-mcp-ui-*.png`.

The repository's root `fmt` recipe can invoke gofmt on overlapping directories
and fail with “size changed during reading.” Format unique changed Go files
instead; do not fix unrelated files or the Makefile as part of this feature.

## Real local services

Use separate scratch containers (loopback-bound; no production volume):

```sh
docker run -d --name tokamak-mcp-test-20261008 -p 127.0.0.1:55439:5432 -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=tokamak_mcp_test postgres:18
docker run -d --name tokamak-mcp-core-test-20261008 -p 127.0.0.1:55440:5432 -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=tokamak_mcp_test postgres:18
(cd tokamak-services/services/auth && go build -o /tmp/tokamak-mcp-auth ./cmd/auth)
(cd tokamak-services/services/gateway && go build -o /tmp/tokamak-mcp-gateway ./cmd/gateway)
(cd tokamak-services/services/core && go build -o /tmp/tokamak-mcp-core ./cmd/core)
```

Run each binary in a clean environment (`env -i PATH="$PATH" HOME="$HOME"`) with
`TOKAMAK_ENVIRONMENT=dev` and the following **synthetic-only** settings. Redirect
logs to private temporary files, retain PIDs, and stop these processes afterwards.

| Binary | Settings |
|---|---|
| auth | `TOKAMAK_AUTH_HTTP_PORT=58092`, `TOKAMAK_AUTH_METRICS_PORT=59093`, `TOKAMAK_AUTH_DB_DSN=postgres://postgres@127.0.0.1:55439/tokamak_mcp_test?sslmode=disable`, `TOKAMAK_AUTH_DB_SCHEMA=mcp_e2e`, `TOKAMAK_AUTH_JWT_SIGNING_SECRET=synthetic-mcp-e2e-signing-not-a-real-secret`, `TOKAMAK_AUTH_ENCRYPTION_SECRET=synthetic-mcp-e2e-encryption-secret`, `TOKAMAK_AUTH_MCP_PUBLIC_URL=http://127.0.0.1:58080`, `TOKAMAK_AUTH_MCP_APP_URL=http://127.0.0.1:3127` |
| gateway | `TOKAMAK_GATEWAY_HTTP_PORT=58080`, `TOKAMAK_GATEWAY_METRICS_PORT=59092`, `TOKAMAK_GATEWAY_AUTH_URL=http://127.0.0.1:58092`, `TOKAMAK_GATEWAY_CORE_URL=http://127.0.0.1:58090`, `TOKAMAK_GATEWAY_MCP_PUBLIC_URL=http://127.0.0.1:58080` |
| core | `TOKAMAK_CORE_HTTP_PORT=58090`, `TOKAMAK_CORE_METRICS_PORT=59091`, `TOKAMAK_CORE_DB_DSN=postgres://postgres@127.0.0.1:55440/tokamak_mcp_test?sslmode=disable`, `TOKAMAK_CORE_DB_SCHEMA=mcp_e2e`, `TOKAMAK_CORE_DELEGATION_JWKS_URL=http://127.0.0.1:58080/.well-known/tokamak-authz-jwks.json`, `TOKAMAK_CORE_AUTH_URL=http://127.0.0.1:58092`, `TOKAMAK_CORE_INTERNAL_EMAIL=example.test`, `TOKAMAK_CORE_MODEL_PROVIDER_SECRET=synthetic-mcp-e2e-provider-not-real` |

The synthetic email-domain setting satisfies the existing invitation eligibility
gate, **not RBAC**. Do not copy it into a deployment. Background directory sync
can log unavailable service-token warnings in this minimal fixture; MCP uses
its dedicated auth identity path. Financial admission is disabled by default.

After health/discovery succeeds, create synthetic users through auth's repository
membership APIs (not ad-hoc RBAC writes). The output must not exist already:

```sh
(cd tokamak-services/services/auth && \
  TOKAMAK_AUTH_TEST_DB_DSN='postgres://postgres@127.0.0.1:55439/tokamak_mcp_test?sslmode=disable' \
  TOKAMAK_MCP_LOCAL_FIXTURE_FILE=/tmp/tokamak-mcp-e2e-fixtures.json \
  go test ./internal/http -run '^TestMCPLocalStackFixture$' -count=1)
node qa/mcp/local-stack.mjs
```

The fixture explicitly opts the synthetic organization into MCP through the auth settings repository. Production organizations are never automatically enabled.

The temporary fixture contains short-lived **synthetic browser credentials** in
a mode-0600 file; never commit, print, share or screenshot it. Remove it after
testing. The Node test pins the disposable container/database/schema and gateway,
seeds only synthetic core data, and runs real OAuth → auth → gateway delegation →
core → PostgreSQL reads. It verifies all four roles, missing/spoofed emails,
own/organization/member scopes, exact BYOK cost strings, session ownership,
wrong-org refusal, refresh rotation and replay-family revocation. Response samples
without credentials are saved under ignored `todos/screenshots/insights-mcp-local-results.json`.

Run DB-backed unit/integration tests independently with `TOKAMAK_AUTH_TEST_DB_DSN`
on auth and `TOKAMAK_CORE_TEST_DB_DSN` on core. These suites create/drop isolated
random schemas. Plain PostgreSQL is enough.

## Native Linux bridge

`cli-stack.mjs` uses the real built Rust binary, private session D-Bus and an
unlocked **disposable** Secret Service keyring. Build the CLI first. Set HOME to a
new `/tmp/tokamak-mcp-keyring-home-*` directory, create a private mode-0700
`XDG_RUNTIME_DIR`, then start `gnome-keyring-daemon --unlock --components=secrets`
inside `dbus-run-session`. Feed a synthetic keyring passphrase on stdin, not argv.
Run `node qa/mcp/cli-stack.mjs` from that same private session. Never run it with
your real HOME/keyring. The review downloaded/extracted Ubuntu's keyring runtime
under `/tmp`; it did not install packages or alter the user's credential store.

This verifies real CLI OAuth, loopback callback validation, native Secret Service
storage, protocol-clean stdio reads through the three services, missing/spoofed
identity refusal, server revocation and local forget. Concurrent refresh is tested
separately with a mock credential entry and the real filesystem lock/HTTP path.

`node qa/mcp/capture-results.mjs` captures the credential-free local response
samples in an explicitly labeled acceptance viewer. It is not a product screen.

## Verification limits

- Real local service checks do not certify a deployed reverse proxy, TLS/CORS or
  external OAuth client registration. Every organization remains default-off until its own administrator opts in.
- CLI transport, callback binding, token checks, refresh serialization and
  credential-store failures have local tests; isolated Linux Secret Service was
  exercised end-to-end. Native macOS Keychain/Windows Credential Manager prompts
  and named desktop MCP clients still need their own machine validation.
- Browser screenshots are synthetic API fixtures; the original HTML design
  preview remains a mockup. The local response samples are real service responses
  over synthetic data. Neither is a screenshot of customer records.
- Cross-replica cancellation notifications are best-effort; hard deadlines and
  HTTP cancellation remain. Rate limits are per process, not globally coordinated.
