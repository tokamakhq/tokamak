# New architecture: ServeMux, slog and sqlc

**Status: plan, not implemented.** This page is the guide for introducing three
things into the Go services, in the order that keeps the running system safe:

| Concern | Today | Target for new code |
|---|---|---|
| HTTP router | Gin (`contract.Registrar` wraps it) | `net/http` `ServeMux` with plain `http.Handler` middleware |
| Logging | zerolog | `log/slog` (JSON) |
| SQL | GORM (core), hand-written pgx (billing ledger, auth) | sqlc on pgx v5 |

It also fixes the layering every service follows and lists the checks that
enforce it. Read it with [coding-standards.md](./coding-standards.md) (the rules)
and [architecture/overview.md](./architecture/overview.md) (the system).

## The decision, and what it is not

**New code follows the target. Existing code is not rewritten.**

Measured on this repository (non-test Go files that import the package):

| Package | Files | Notes |
|---|---|---|
| `gin-gonic/gin` | 236 (plus 198 test files) | 455 routes registered in core alone |
| `rs/zerolog` | 234 (plus 106 test files) | global logger in `core/internal/infra/logger` |
| `gorm.io/gorm` | 102 (plus 88 test files) | 82 of them under `core/internal/infra/database` |
| `google/wire` | 12 | core's dependency injection |

About 300,000 lines of Go sit behind a **frozen** inference API, money paths and
authorization. Rewriting the router, the logger and the data layer in place would
touch every handler and every query, which is where billing and authorization
defects would be introduced. The target stack earns its keep on code that is
written once and reviewed once: new routes, new services, new queries.

Non-goals:

- Replacing Gin, zerolog or GORM across the existing services.
- Removing `wire` from core. New services wire by hand; core keeps `wire`.
- Changing any frozen route (path, method, auth shape, body, SSE events). See
  the frozen-API rules in [AGENTS.md](../AGENTS.md) (R-series).
- Changing money semantics. Exact money stays a decimal string and billing
  writes go through typed operations (R12).

## Layering

Every service keeps one shape. The directory names differ slightly today
(`app` in billing, `application` in auth, `handlers` in core); keep the existing
names and apply the same rules.

```text
cmd/<service>/main.go        config, construction, start/stop. Nothing a test needs to reach.
internal/domain/             entities, value types, rules, domain errors. Standard library only.
internal/app (application)/  use cases: one exported method per command or query; owns
                             transactions, idempotency and authorization checks; declares
                             the small interfaces it needs.
internal/http/               transport: decode, validate the wire shape, call a use case,
                             map domain errors to wire errors. No business rules.
internal/infrastructure/     outbound clients and storage (or repository/ for storage).
migrations/                  versioned SQL (see "sqlc").
```

Rules, and how each is enforced today (`make lint`, `services/tools/depguard`):

| Rule | Enforced by |
|---|---|
| domain imports nothing from app, http, infrastructure, repository (all three services) | depguard |
| app/application never imports http | depguard (billing `app`, auth `application`) |
| auth storage and adapters never import application or http | depguard |
| billing `app` imports no payment adapter; Stripe SDK only in `stripegw` | depguard |
| `contract` imports no service | depguard |
| core `handlers` and `gateway` do not import each other; domain stays neutral | depguard |
| auth never imports core | `auth/internal/dependency_test.go` |
| only the registrar registers routes; every route has a policy | route manifest (`make lint`) |

When you add a layer rule, add it to `services/tools/depguard/main.go`, run
`cd services/tools && go run ./depguard -root .. -check` (note `-root ..`: the
default root is the current directory and scans nothing from `tools/`), and prove
it bites by adding a temporary violating import.

Interfaces are declared by the package that uses them and kept to the methods it
calls. Constructors take explicit dependencies and return concrete types. New
services wire by hand in `cmd/<service>/main.go`; no DI framework, no
package-level mutable state, no `init()` side effects.

## Part A: ServeMux

### What has to keep working

- `contract.Registrar` is the only way to register a route; it records a
  `contract.RoutePolicy` (auth kind, scope, frozen flag) into the process
  manifest. `make lint` (`routemanifest-check`) compares that manifest with the
  gateway's `services/gateway/internal/server/route_policies.go`. A route that
  bypasses the registrar is invisible to both.
- Handlers read the caller through `contract.AuthorizedRequestFromContext`, which
  today takes a `*gin.Context` (`contract/principal.go`).
- The frozen inference routes have golden tests
  (`core/internal/bootstrap/httpserver/routes/v1/frozen_api_pin_test.go`,
  `refusal_golden_test.go`) and a CI script (`scripts/ci/verify-frozen-api-handlers.sh`).
- Streaming passes through `http.Flusher` (`core/internal/infra/inference`).

### Steps

1. **Context-based principal.** Add `contract.WithAuthorizedRequest(ctx, ar)` and
   `contract.AuthorizedRequestFromCtx(ctx)`. Make the Gin accessors write and read
   the same value through `c.Request.Context()`, so a ServeMux handler mounted
   under Gin and a Gin handler see the same principal. Unit-test both directions.
2. **`contract.MuxRegistrar`.** Same `Register(method, path, policy, handler)`
   semantics, backed by `*http.ServeMux`, writing the same `RoutePolicy` into the
   manifest. Teach `services/tools/routemanifest` to recognize its call sites.
   Acceptance: a route registered through it appears in the manifest and fails
   `routemanifest-check` when the gateway policy is missing.
3. **Plain middleware.** Port the pieces new routes need as
   `func(http.Handler) http.Handler`: request ID, panic recovery, CORS
   (`core/internal/cors`), body limit, and the gateway-JWT verification
   (`AcceptGatewayJWT` shares its verification logic with the Gin version; do not
   fork it). Each middleware gets a test that runs it under both routers.
4. **Mount without moving anything.** A ServeMux subtree is mounted into the
   existing Gin engine with `gin.WrapH` under its own prefix, so new route
   families coexist with Gin routes. The first family should be new, or a
   low-risk existing one (health/readiness), not an inference route.
5. **Servers.** A new service owns its `http.Server` with explicit
   `ReadHeaderTimeout`, `IdleTimeout`, a body limit on every listener and graceful
   shutdown from `cmd`. Streaming handlers use `http.NewResponseController(w).Flush()`.

### Gin to ServeMux, line by line

| Gin | ServeMux (Go 1.22+ patterns) | Watch for |
|---|---|---|
| `GET /v1/x/:id` | `GET /v1/x/{id}`, `r.PathValue("id")` | |
| `GET /v1/models/*modelPublicId` (ids contain `/`) | `GET /v1/models/{modelPublicId...}` | catch-all must be last |
| `Group` + `Use` | a wrapper function composing middleware | order is explicit; there is no implicit group |
| wrong method on a known path | **405 with an `Allow` header** | Gin answers 404 by default. The frozen routes pin their 404/405 bodies; pin them for any new family too |
| trailing slash | exact match needs `{$}`; `/x/` is a subtree | Gin redirects; ServeMux patterns do not |
| `c.ShouldBindJSON` | `json.NewDecoder(http.MaxBytesReader(...))` + explicit validation | keep the existing error envelope (`platformerrors`) byte for byte |
| `c.JSON`, `c.Status` | `w.Header().Set`, `w.WriteHeader`, encoder | one place maps domain errors to wire errors |

### Done means

- The route manifest and gateway policy checks pass for the new family.
- A golden test pins every non-2xx body (404, 405, 400 validation, 401/403).
- `go test -race` is green; no frozen test changed.

## Part B: slog

### Target

- One constructor in `contract` (for example `contract/slogx`) that builds a JSON
  `slog.Logger` and is called from `cmd`; the logger is injected, not global.
- **Same field names as today** so existing log queries keep working. zerolog
  writes `level` (lowercase), `time` and `message`; slog's defaults are `INFO` and
  `msg`. Use `ReplaceAttr` to emit `level` lowercase and `msg` as `message`.
  Check the Loki queries and dashboards in
  `infra/docker/tokamak/observability` before shipping, and any queries you run
  outside this repository.
- Request-scoped attributes (request ID, organization ID, trace ID) come from the
  `context.Context` through a small `slog.Handler` wrapper; handlers call
  `logger.InfoContext(ctx, ...)`.
- Redaction is by construction: never log tokens, API keys, passwords, secrets,
  card data or request/response bodies. Put a deny-list in `ReplaceAttr` as a
  second line of defence, not the first.

### Coexistence

Core keeps zerolog. To keep one ordered output stream, point both loggers at the
same writer in `cmd` and give both the same service name. New packages take a
`*slog.Logger` in their constructor; they do not import zerolog.

### Add the lint rule once the first slog package exists

`forbidigo` for `fmt.Print*`, the standard `log` package and `time.Now` below
`cmd` in **new** packages only (scope it by path), so the rule does not light up
the existing backlog.

### Done means

- Output of a new package, run next to an old one, parses with the same queries.
- No secret appears in logs in a test that logs a request with an authorization
  header and an API key.

## Part C: sqlc

### What was checked

sqlc v1.30.0 compiles each service's `000001_baseline.up.sql` (after removing the
`{{SCHEMA}}.` placeholder) and generates typed models: **28 for billing, 39 for
auth and 119 for core**, including core's 11,000-line schema with functions,
triggers and partitions. So the baselines are usable as sqlc's schema input.

### Layout

```text
internal/<store>/
  queries/*.sql        hand-written, static SQL, one file per use case
  db/                  sqlc output: checked in, never edited by hand
sqlc.yaml              per service
```

`sqlc.yaml` per service: `engine: postgresql`, `sql_package: pgx/v5` where the
service owns a pgx pool (billing's ledger, new services), `database/sql` where it
holds a `*sql.DB` (auth today, core through GORM's `DB()`).

### The schema input

Migrations are templated: `{{SCHEMA}}` is replaced by the runner, and the DSN
carries `search_path`, so queries use unqualified table names. Add a
`make sqlc-schema` target that renders `migrations/*.up.sql` into a temporary
schema file by stripping `{{SCHEMA}}.`, and point `sqlc.yaml` at it. Do not commit
the rendered schema (core's is 11,000 lines); commit only `db/`.

### Rules

1. Static queries live in `queries/*.sql`. Optional filters use nullable
   parameters (`sqlc.narg`), not string-built SQL.
2. Hand-written pgx stays for `COPY`, `pgx.Batch` and the rare query whose shape
   truly varies, in the same store package, with integration tests against real
   PostgreSQL.
3. Transactions are opened in the use case through a store helper
   (`WithTx(ctx, func(Store) error)`); the store never applies business rules.
4. **Money tables.** Writes to financial tables keep going through the typed
   billing operations (R12). sqlc covers reads and the statements inside those
   operations; it does not add a second way to write a ledger row. `numeric`
   columns map to `pgtype.Numeric`; convert to the existing money types at the
   store boundary, never to `float`.
5. **CI fails on drift:** render the schema, run `sqlc generate` and
   `sqlc vet`, and fail on any `git diff` in `db/`. Pin sqlc like the linter
   (`go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.30.0`, under the toolchain from
   `go.mod`).
6. GORM models in core (`dbschema`) are not touched. New queries in core sit
   beside them; a table can be read by both.

### Pilot

Pick one read-only report or lookup query in billing or auth, convert it to
sqlc, and compare its results with the old query in an integration test over the
same rows. Judge the pilot on: generated code size, reviewability of the diff, and
whether the drift check is quick enough for CI.

## Checks that must exist before the first new-stack PR

Already in place:

- `make lint` (vet, route manifest, forbidden headers, depguard layer fences,
  billing class, swagger drift) and `make verify` (adds golangci-lint on new code
  and `go test -race`).
- golangci-lint v2: `errcheck`, `staticcheck`, `errorlint`, `gosec`, `bodyclose`,
  `noctx`, `rowserrcheck`, `sqlclosecheck`, `exhaustive`, `nolintlint`, gated on
  new and changed lines.

To add with the work above: manifest support for `MuxRegistrar`, the sqlc drift
check, and the path-scoped `forbidigo` rule.

## Rollout

| Phase | Work | Size | Exit |
|---|---|---|---|
| 0 | Lint set, race, fences, `make verify` | done | CI green |
| 1 | Context-based principal; `slogx`; plain middleware; `MuxRegistrar` plus manifest support | 3 to 4 small PRs | parity tests under both routers |
| 2 | First ServeMux route family, mounted under Gin | 1 PR | manifest, policy and golden checks green |
| 3 | sqlc pilot and `make sqlc-schema` | 1 to 2 PRs | drift check in CI |
| 4 | New-service skeleton using all of the above | 1 PR | a service starts, serves, logs and queries |
| 5 | Decide per feature whether to convert existing code | by feature | only when that code is being rewritten anyway |

Every phase ships on its own and can be reverted on its own; nothing in phase 1
changes behaviour of an existing route.

## Risks

- **Silent behaviour differences** between the routers (405 versus 404, trailing
  slashes, redirect behaviour, header canonicalization). Mitigation: golden tests
  on non-2xx responses for every new family.
- **A second way to do the same thing.** Two routers, two loggers and two data
  layers cost reviewers attention. Mitigation: the target applies to new code
  only, written down here, with the lint rules scoped by path.
- **Log field drift** breaking queries or alerts. Mitigation: match zerolog's
  field names and check observability configuration first.
- **sqlc and the templated schema.** The render step must stay trivial; if the
  migrations stop being plain SQL after rendering, fix the migrations, not the
  generator.
