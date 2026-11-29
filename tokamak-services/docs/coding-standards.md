# Coding Standards

> General coding standards for the `tokamakhq/tokamak` repository. Language-specific and service-specific rules live in each subtree's `AGENTS.md` or `README.md`. For the Go backend, [../AGENTS.md](../AGENTS.md) is the authoritative contract and wins on any conflict.

## General

- Follow the existing code style in each file; consistency within a file beats matching a global style
- No hardcoded secrets — use `.env` files only
- All errors should be traceable (UUIDs, structured logging)
- Input must be validated at handler/entry points before calling services

---

## Version Control

- **PR required** — no direct commits to `main`
- **No force pushes** to shared branches
- **Wait for approval** — owning team + one repo maintainer
- Run `git status` and show the staged file list before committing
- Never commit: `.env*` files, `node_modules/`, build artifacts, large binaries, `.git/`

---

## TypeScript / React (`apps/*`, `packages/ts/*`)

### Package Manager
- Use **pnpm** with a single root `pnpm-lock.yaml`
- Shared versions in `pnpm-workspace.yaml` `catalog:` block
- After editing `pnpm-workspace.yaml`, run `pnpm install` before committing

### Design System (`@tokamak/ui` = `packages/ui`)

- All standard UI primitives live in `packages/ui/src/components/`, consumed via `import { X } from "@tokamak/ui"`
- Do **not** create per-app `components/ui/` directories
- Add framework-generic primitives to `@tokamak/ui`; keep app-specific compositions in the app
- Tokens live in `src/tokens/tokens.css`, consumed via `@import "@tokamak/ui/tokens.css"`
- Colors in TS/TSX must come from CSS variables (`var(--status-blocked)`, etc.), not hardcoded hex
- For opacity over a token: `color-mix(in srgb, var(--token) NN%, transparent)` — not hex-alpha suffixes
- Segmented controls / filter chips: use `<ToggleGroup variant="segmented">` from `@tokamak/ui`
- Co-locate stories with components: `button.tsx` next to `button.stories.tsx`
- `import * as React from "react"` is required at the top of every `.tsx` file (JSX desugars against it)
- Use `function X({ className, ...props })` — NOT `React.forwardRef` (deprecated in React 19)
- Add `data-slot="<name>"` to rendered elements for E2E selectors
- Use `cn()` from `../lib/utils` to merge classes

### Component Pattern (React 19)
```tsx
import * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";
import { cn } from "../lib/utils";

const myThingVariants = cva("base classes", {
  variants: { variant: { default: "...", outline: "..." } },
});

interface MyThingProps extends VariantProps<typeof myThingVariants> {
  className?: string;
  // ...other props
}

export function MyThing({ className, variant = "default", ...props }: MyThingProps) {
  return (
    <div data-slot="my-thing" className={cn(myThingVariants({ variant }), className)} {...props}>
      ...
    </div>
  );
}
```

### Story Pattern
```tsx
import * as React from "react";
import type { Meta } from "@storybook/react";
import { MyThing } from "./my-thing";

const meta: Meta<typeof MyThing> = { title: "Components/MyThing", tags: ["autodocs"] };
export default meta;
export function Default() { return <MyThing />; }
```

---

## Go (`services/*`)

### Architecture Boundaries (Tokamak)

| Layer | May import |
|-------|-----------|
| `domain/` | domain only |
| `handlers/` | domain, contract interfaces |
| `infra/` (db, auth) | domain, contract interfaces |
| `gateway/` | domain, contract interfaces — **no DB drivers** |

Domain packages **never** import HTTP or database packages.

### Microservices Split (Tokamak)

Tokamak ships as **four** binaries from four peer Go modules under `services/`:
- `tokamak-gateway` (`services/gateway`) — the only public listener; resolves identity and authorization against auth, mints delegation JWTs, proxies to core/auth/billing
- `tokamak-core` (`services/core`) — cluster-private; owns the `llm_api` schema and the business logic
- `tokamak-auth` (`services/auth`) — cluster-private; owns identity, API keys, and the `tokamak_auth` RBAC store
- `tokamak-billing` (`services/billing`) — cluster-private; owns the `tokamak_billing` schema: credit grants, credit authorizations, the append-only ledger, the explicit debt account

Plus `services/contract` (shared wire types + `billingcontract`) and `services/tools` (build-time lints).

`services/tools/depguard` enforces six fences inside `services/core` (plus three inside `services/billing`; see AGENTS.md R12):
- `internal/gateway/...` → `internal/handlers/...` — forbidden
- `internal/handlers/...` → `internal/gateway/...` — forbidden
- `internal/handlers/...` → `internal/infra/auth/...` — forbidden (use `contract.TokenValidator`)
- `internal/domain/...` → gateway/handlers/bootstrap/infra — forbidden
- `internal/handlers/...` → `tokamak/contract/authz/delegation` — forbidden except in `handlers/middleware/accept_gateway_jwt.go` and `handlers/auth/`
- **product scope:** anything under `services/core/` → `domain/pm`, `domain/agentpool`, `domain/automation`, `domain/connector`, `domain/issueusage`, `domain/pmusage`, `domain/mcp`, `domain/mcptool`, `infra/slack`, `infra/githubbot`, `infra/e2b` — forbidden.

`internal/gateway/...` → any DB driver is also forbidden, but by the shell lint `scripts/ci/verify-no-db-from-gateway.sh`, **not** by depguard.

### Money rules (inside `services/billing/` only)

- All money is `numeric(24,12)` in storage and a **decimal string** on the wire, never a JSON number. The Go type is `internal/domain/money.Amount`, an int64 at scale 1e-12; parsing is exact-or-error, never rounded.
- Every mutation goes through a typed operation on `billing.Store`. There is **no ad-hoc SQL path into a financial table**: each operation takes the wallet lock, writes its effect conditionally, mutates lots and debt, and asserts the ledger invariants before commit.
- `ledger_effects` and `debt_movements` are append-only, and `org_public_id` is immutable on every financial table — both enforced by triggers, not convention.
- Protocol decisions are delegated to `services/contract/billingcontract`. Do not reimplement the guard precedence or the money equations; the order and the equations are contract.
- Refusals travel as typed codes (`insufficient_credit`, `authorization_cancelled`, `fenced_out`, …) and a `503` is never a `402`.

### Routes

- Every route registers through `contract.Registrar.Register(...)` — see `services/contract/registry.go`
- Direct `gin.GET/POST/...` outside the registry fails CI (`services/tools/routemanifest`)
- Path params use scoped camelCase: `:mediaId`, `:providerPublicId`, `:policyId` — `:id` is forbidden. The frozen routes (`/v1/chat/completions`, `/v1/messages*`, `/v1/responses*`) are exempt.
- Deprecated paths get a 308 redirect with `Deprecation: true` + `Sunset: <date at least 6 months out>`
- **A gated route also needs an entry in `services/gateway/internal/server/route_policies.go`** — that table is what actually checks the permission before the request reaches core

### RBAC

- Every protected route gates on a typed permission constant, never a hardcoded role name
- The RBAC scopes are `platform`, `org` and `team`. Do not introduce any other scope kind.
- New permissions: add to the next forward **auth** migration (`services/auth/migrations/`, numbered after the highest existing file) AND mirror as a Go constant in `services/core/internal/domain/rbac/permissions.go`
- `users.is_admin` is gone — use `RequirePermission`, `RequireOrgPermission`, `RequireScopePermission`, or `IsCentralPlatformAdmin()`.
- Owner-floor invariant: every `platform`, `org` and `team` scope must keep at least one Owner — enforced in auth's store methods (409 `owner_floor`); never write RBAC state outside auth's APIs
- To replace the only Owner: the ownership-transfer endpoint (atomic promote-then-demote, forwarded to auth)

### Error Handling

- All errors must have unique UUIDs for tracking

### Conventions for new Go code

These apply to code you write now; existing code is not rewritten to match (see
[new-arch.md](./new-arch.md) for the target stack and the plan).

| Area | Rule |
|---|---|
| Interfaces | Declared by the package that uses them, limited to the methods it calls. Constructors return concrete types. No interface only to mock. |
| Wiring | Explicit constructor arguments, wired by hand in `cmd/<service>/main.go` for new services. No package-level mutable state, no `init()` side effects. |
| Context | `ctx context.Context` is the first parameter of anything that can block or do I/O. Never stored in a struct. |
| Errors | Wrap with `fmt.Errorf("...: %w", err)`; compare with `errors.Is` / `errors.As`. SQL, provider and stack details never reach a caller. No `panic` outside start-up. |
| Money | Never `float`. Exact amounts are decimal strings or the billing money types. |
| Time and randomness | Injected (a clock, an ID generator) so tests are deterministic. Store and compare times in UTC. |
| Logging | Never log tokens, API keys, passwords, secrets, card data or request bodies. |
| Config | Read once into a typed struct in `cmd`; fail fast when a value is missing or invalid. |
| Concurrency | Every goroutine has an owner and a stop path. Queues and caches are bounded. `go test -race` stays green. |
| Naming | Short package names that say what they hold; no `util`, `common`, `helpers` or `models` packages. |
| Tests | Table-driven unit tests for `domain` and the use cases; integration tests against real PostgreSQL for stores, not mocks. |

### Linting

`make lint` runs the repository guards: `go vet`, the route manifest, forbidden
headers, the import fences in `services/tools/depguard`, billing class, swagger
drift and the shell lints. The layer fences cover all three services (domain
imports no outer layer; use cases never import `http`; storage and adapters never
import use cases; `contract` imports no service) and are the single place import
rules live.

`make golangci` adds golangci-lint v2 (`.golangci.yml`): `errcheck`, `govet`,
`staticcheck`, `ineffassign`, `unused`, `errorlint`, `gosec`, `bodyclose`,
`noctx`, `rowserrcheck`, `sqlclosecheck`, `exhaustive` and `nolintlint`.

- **It gates new and changed lines**, not the existing backlog
  (`--new-from-rev`, against the merge base with `origin/main`). `make
  golangci-all` prints everything. Fix findings in files you touch; do not add a
  suppression to make a PR pass.
- Every `//nolint` names the linter and gives a reason (`nolintlint` enforces it):
  `//nolint:gosec // G115: value is bounded by the column type`.
- A linter is added or removed by a reviewed change that names the defect class it
  prevents.

### Migrations

- Always use migrations — never direct SQL alterations
- Backfill migrations must JOIN through the canonical user table to filter orphan FKs
- Never modify file contents in the same commit as a move

---

## Docker / Compose

- Compose fragments and Dockerfiles live under `infra/docker/tokamak/`
- Do not drop the `COPY packages/ui/src` line from app Dockerfiles — workspace package source must be on disk before `pnpm install`
- `inject-workspace-packages=true` requires source files present during the deps stage

---

## Build & Test

Run from `tokamak-services/` unless noted.

| Command | Scope |
|---------|-------|
| `make build` | Build gateway + core + auth + billing |
| `make test` | Short unit tests across contract / gateway / auth / billing / core |
| `make lint` | `go vet` + route manifest + forbidden-header + `depguard` + billing-class + swagger checks + 5 shell lints |
| `make fmt` | `gofmt` every module |
| `make golangci` | golangci-lint v2 on **new and changed code** (see "Linting" below) |
| `make golangci-all` | The whole lint backlog, report only |
| `make race` | `go test -race` on every Go module |
| `make verify` | `lint` + `golangci` + `race`: what CI checks, offline |
| `make swagger` / `make swagger-all` | Regenerate (and merge) the OpenAPI documents |
| `make -C services wire` | Regenerate Wire DI |
| `make test-e2e-all` | auth + delegation + boundary + usage suites |
| `make tokamak-up` / `make tokamak-health` *(repo root)* | Bring the stack up and smoke it |
| `cd tokamak-web && npx tsc -b` | Frontend type check |
| `cd tokamak-docs && pnpm build` | Public docs site build — fails on a dangling nav entry |

---

## Adding New Code

### Adding a Domain Entity (Go)

1. Create domain files: `entity.go`, `service.go`, `repository.go`
2. Domain packages never import HTTP or database packages
3. Register routes through `contract.Registrar.Register(...)`
4. Add migrations for schema changes

### Adding a UI Primitive (`@tokamak/ui`)

1. Create `src/components/my-thing.tsx` with correct pattern (see above)
2. Co-locate `src/components/my-thing.stories.tsx`
3. Export from `src/index.ts`
4. Do not create per-app `components/ui/` directories

### Adding a New Workspace (TS/JS)

- Add under `packages/*` or an app directory listed in `pnpm-workspace.yaml`
- Reference shared deps from `catalog:` in `pnpm-workspace.yaml`

---

## When in Doubt

- Check the relevant `AGENTS.md` or `README.md` for the subtree
- Ask before acting — the cost of asking is low; the cost of a bad merge is not