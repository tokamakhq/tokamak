---
name: tokamak-local-stack
description: Bring up, log into, and tear down the Tokamak stack locally with Docker Compose. Use when asked to start/stop/rebuild the local Tokamak stack, run tokamak locally, check the local gateway/core/auth/web containers, get a local admin token or API key, or when the local stack is crash-looping or returning "auth route not found".
---

# Tokamak local stack (Docker Compose)

Brings up gateway + core + auth + postgres + redis from source, with **preview login**
(local sandbox auth) so no Keycloak is needed.

Run every compose command from `infra/docker/tokamak` inside the repo. Sections tagged
**(Windows)** are host-specific; everything else is portable.

## Facts

| | |
|---|---|
| Repo root | `$(git rev-parse --show-toplevel)` — referred to as `<repo>` below |
| Compose dir | `infra/docker/tokamak` |
| Env file | `tokamak-services/.env` (copy of `tokamak-services/config/env.dev.example`) |
| Compose project | `tokamak` (`-p tokamak`) |
| Gateway (public) | `http://localhost:8080` |
| Core / auth | `8090` / `8092` (internal only) |
| Web SPA / docs / admin | `http://localhost:3001` / `http://localhost:3000/docs/` / `http://localhost:3003` |
| Postgres / Redis | `localhost:5432` / `localhost:6379` |
| DB user / pass / db | `tokamak` / `jan_password` / `tokamak` |
| DB schemas | core = **`llm_api`**, auth = **`tokamak_auth`** |
| Preview login user | `dev@tokamak.local` (admin), also `preview@tokamak.local` |
| Docker network | `tokamak_default` |

Compose files are `include:`-based: `compose.yml` pulls in `infrastructure.yml`,
`services-{core,auth,billing,gateway}.yml`, `apps-web.yml`, `apps-admin.yml`, `apps-docs.yml`,
`observability.yml`. `compose.preview.yml` is an **override** that forces `PREVIEW_AUTH_MODE=local`.

**Compose service names do not match container names.** The web and docs services are `web` and
`docs`, not `tokamak-web` / `tokamak-docs` (their *containers* are `tokamak-web-1`,
`tokamak-docs-1`). The Go services are `tokamak-{core,auth,gateway}`.

Profiles: `infra`, `api`, `web`, `docs`, `admin`, `full`, `monitoring`.
**`COMPOSE_PROFILES` is not set in `.env`, so `make up-full` starts nothing profiled — pass
`--profile` explicitly (as below) or set `COMPOSE_PROFILES`.** `api` includes postgres + redis. You do not need `web` for API work.

## Bring-up (the sequence that works)

```bash
cd "$(git rev-parse --show-toplevel)"

# 0. The Docker daemon may not be running — start it and WAIT for it.
#    Symptom if you skip this on Windows: "failed to connect to the docker API
#    at npipe:////./pipe/dockerDesktopLinuxEngine".
#    (Windows) powershell -c 'Start-Process "C:\Program Files\Docker\Docker\Docker Desktop.exe"'
#    (macOS)   open -a Docker
#    (Linux)   sudo systemctl start docker
until docker info >/dev/null 2>&1; do sleep 3; done

# 1. Env file (copies config/env.dev.example, generates the billing secrets, creates backups/ and logs/)
make tokamak-setup

cd infra/docker/tokamak
C="docker compose --env-file ../../../tokamak-services/.env -p tokamak -f compose.yml -f compose.preview.yml"

# 2. Infra first
$C --profile infra up -d --wait

# 3. Check for the api-db alias hijack before starting services (see Gotchas)
docker network inspect tokamak_default --format '{{range .Containers}}{{.Name}} {{.IPv4Address}} {{end}}'

# 4. Build from source (a few minutes, 3 Go services)
$C --profile api build tokamak-auth tokamak-core tokamak-gateway

# 5. Start the API tier
$C --profile api up -d --remove-orphans
```

For the browser UI, build `web` with the API base pointed at the **local** gateway (see the
`API_PUBLIC_URL` gotcha — the default bakes in a placeholder host) and start the `web` profile:

```bash
API_PUBLIC_URL=http://localhost:8080/ $C --profile web build web
$C --profile web up -d      # starts web (3001) and docs (3000)
```

Core auto-migrates on boot (`AUTO_MIGRATE=true`). Expect `Database migrations completed
successfully` plus a version number in `docker logs tokamak-tokamak-core-1`.

**Then seed the service token and restart** — the seed script needs tables that only exist after
migration, so it must run *after* first boot, not before:

```bash
bash ../../../tokamak-services/scripts/seed-dev-service-token.sh
$C --profile api up -d --force-recreate tokamak-core tokamak-auth
```

Verify the containers are healthy with no DB errors:

```bash
docker ps --filter name=tokamak-tokamak --format '{{.Names}}\t{{.Status}}'
docker logs --since 60s tokamak-tokamak-core-1 2>&1 | grep -cE 'FTL|password authentication failed'   # want 0
curl -sS -o /dev/null -w '%{http_code}\n' http://localhost:8080/healthz                               # want 200
```

## Fresh database: give the preview admin a payer before billing works

On a freshly migrated database `dev@tokamak.local` has **no organization**, so `GET /v1/billing/credits`
answers **403 permission denied** (no `org.billing.view` anywhere) and, once an org exists but is
not the active one, **503 `principal_provisioning`** ("no billing subject is bound to this
principal"). `make billing-dev-provision` inherits both. The sequence that works:

```bash
J=$(curl -sS -X POST http://localhost:8080/auth/preview-login -H 'Content-Type: application/json'   | python -c 'import sys,json;print(json.load(sys.stdin)["access_token"])')
# 1. create an org owned by the preview admin (core → auth mirror takes a few seconds)
curl -sS -X POST http://localhost:8080/v1/admin/organizations -H "Authorization: Bearer $J"   -H 'Content-Type: application/json' -d '{"name":"Acme Local","owner_email":"dev@tokamak.local"}'
until curl -sS http://localhost:8080/v1/me/organizations -H "Authorization: Bearer $J" | grep -q '"id":1'; do sleep 2; done
# 2. make it the ACTIVE org — this is what mints the tokamak.billing.subject_id claim
curl -sS -X PUT http://localhost:8080/v1/me/active-organization -H "Authorization: Bearer $J"   -H 'Content-Type: application/json' -d '{"organization_id":1}'
# 3. a fresh token now carries the payer; reading the balance provisions the wallet (DISABLED)
J=$(curl -sS -X POST http://localhost:8080/auth/preview-login -H 'Content-Type: application/json'   | python -c 'import sys,json;print(json.load(sys.stdin)["access_token"])')
curl -sS -i http://localhost:8080/v1/billing/credits -H "Authorization: Bearer $J" | grep -E '^HTTP|X-Tokamak-Organization-Id'
```

Then `make billing-dev-seed-provider` (priced `openai/usagestub-mini`) and, to enforce the wallet,
either the admin console (Billing → wallet → Change activation, `force` for DISABLED → ENFORCED) or
`POST /v1/billing/admin/wallets/<org>/activation` with a platform-admin session. The Go e2e
(`make -C tokamak-services test-e2e-billing`) resets the billing schema between its two phases;
run it BEFORE any browser walk that needs wallet state, and re-provision afterwards.

**Admin console (`http://localhost:3003`, profile `admin`):** preview auth shows a "Platform
Administrator — Sign in" gate first; the button completes preview login with no credentials. Its
Billing area reads `/v1/billing/admin/*` through the gateway (platform scope +
`admin.workspace.manage`); an org-scoped session gets `platform_admin_required`.

## Log in (preview auth)

```bash
curl -sS http://localhost:8080/v1/auth-config          # want "auth_mode":"preview_local"

mkdir -p /tmp/lt
curl -sS -X POST http://localhost:8080/auth/preview-login -H 'Content-Type: application/json' > /tmp/lt/login.json
sed -E 's/.*"access_token":"([^"]+)".*/\1/' /tmp/lt/login.json > /tmp/lt/jwt.txt
J=$(cat /tmp/lt/jwt.txt)

curl -sS http://localhost:8080/v1/me/identity -H "Authorization: Bearer $J"
# -> {"email":"dev@tokamak.local","is_admin":true,...}
```

Mint an API key (`sk_live_...`). The api-key principal takes a **different code branch** from JWT,
so verify both when testing:

```bash
curl -sS -X POST http://localhost:8080/auth/api-keys -H "Authorization: Bearer $J" \
  -H 'Content-Type: application/json' -d '{"name":"local-verify-key"}'
# -> 201 {"key":"sk_live_...","expires_at":...}
```

Both `Authorization: Bearer <jwt|sk_live_...>` and `x-api-key: sk_live_...` are accepted.

## Lifecycle

```bash
$C stop                      # stop, keep containers
$C --profile api up -d       # start again
$C down                      # remove containers, KEEP volumes
docker logs -f tokamak-tokamak-core-1
```

`down-clean` / `down -v` deletes the database volume; do not use them unless you want an empty database.

## Gotchas (each of these cost real time)

- **A second Compose project on the same network can hijack the `api-db` hostname.** If another container carries the network alias `api-db` (for example a database restore helper), Docker DNS round-robins and ~half of all connections hit a Postgres with no `tokamak` role. Symptoms: *intermittent* `password authentication failed for user "tokamak"`, core crash-looping on `FTL create application`, and auth answering `{"error":"auth route not found"}` on every `/auth/*` route. Check `docker network inspect tokamak_default` and disconnect the stray container.

- **An old DB volume may use a different role.** Postgres only runs its init (which creates the `tokamak` role) on an *empty* data dir, so a volume created with another role rejects `env.dev.example`'s credentials. Add the role alongside rather than wiping the volume, and confirm over TCP (`psql -h api-db -U tokamak`): the local socket uses trust auth and passes even when the password is wrong.

- **`.env` ships `example.com` placeholder URLs.** `ISSUER`, `KEYCLOAK_PUBLIC_URL` and `TOKAMAK_API_BASE_URL` reference `auth-dev.example.com` / `api-dev.example.com`; point them at your own hosts, or at the local gateway, before relying on the stack.

- **`API_PUBLIC_URL` is baked into the SPA at BUILD time, and it defaults to a placeholder URL.**
  `apps-web.yml` passes it as the `TOKAMAK_API_BASE_URL` build arg, and `.env` sets it to
  `https://api-dev.example.com/`. Build `web` without overriding it and you get a page that renders
  from localhost but sends every API call to the placeholder host — no error, just the wrong backend.
  Runtime env vars cannot fix it; you must rebuild:
  `API_PUBLIC_URL=http://localhost:8080/ $C --profile web build web`.

- **`docker compose build <wrong-service>` exits 0.** It prints `no such service: tokamak-web` and
  returns success, so a backgrounded build looks like it worked. Check the tail of the output for
  `Image ... Built`, not the exit code.

- **Core's org table is separate from auth's and nothing seeds it.** There are two `organizations`
  tables: `tokamak_auth.organizations` (auth) and `llm_api.organizations` (core).
  `seed-dev-service-token.sh` inserts only into the auth one. On a fresh DB `llm_api.organizations`
  stays **empty**, so core cannot resolve the caller's active org — `/v1/usage/active-org*` returns
  500 `failed to resolve organization`, and `/v1/admin/active-org/{members,settings}` **panics**
  core with a nil-pointer deref (gateway logs `core proxy error: EOF`, browser sees 502). Check
  before blaming your change:
  ```bash
  MSYS_NO_PATHCONV=1 docker exec tokamak-api-db-1 psql -U tokamak -d tokamak \
    -c "select id, name, is_default from llm_api.organizations;"
  ```

- **Git Bash rewrites Unix-looking arguments to `docker exec`.** `docker exec ... psql -c "select
  ... from llm_api.organizations"` is fine, but any argument starting with `/` (`/usr/share/nginx/
  html`, `\dt tokamak_auth.*`) gets mangled into `C:/Program Files/Git/...` and fails with a
  confusing "No such file or directory". Prefix the command with `MSYS_NO_PATHCONV=1`.

- **The docs URL needs the trailing slash.** `http://localhost:3000/docs/`; the bare `/docs` 308-redirects. Grafana (profile `monitoring`) uses 3002.

## Billing dev override (purchase flow with no Stripe account)

`compose.billing-dev.yml` layers on the preview stack: a `fakestripe` container (Stripe
stand-in with a browser `/pay/<session>` page, port 12111), billing on a fake `sk_test_` key
pointed at it via `TOKAMAK_BILLING_STRIPE_BASE_URL`, billing ports published (8093/9094),
core at `TOKAMAK_BILLING_MODE=AUTHORITY`, `ORG_PROVISIONING_ENABLED=true` on auth and core.

```bash
cd "$(git rev-parse --show-toplevel)"
make -C tokamak-services setup      # generates TOKAMAK_BILLING_{INTERNAL_TOKENS,STRIPE_WEBHOOK_SECRET,DEPOSIT_BINDING_SECRETS} into .env
cd infra/docker/tokamak
make up-billing-dev                 # = compose.yml + compose.preview.yml + compose.billing-dev.yml, --profile infra --profile api
make billing-dev-provision          # GET /v1/billing/credits once as the preview user -> wallet exists
make billing-dev-seed-provider      # registers the usagestub container as a PRICED provider -> openai/usagestub-mini
make billing-dev-enroll ORG=org_<16hex> STATE=ENFORCED   # SQL fallback; the ops verb POST /internal/v1/ops/wallets/:id/activation is preferred
make -C ../../../tokamak-services test-e2e-billing       # Go e2e: quote, replay, pay, no double credit, browser leg
make billing-dev-reset              # DROP SCHEMA tokamak_billing; restart billing + fakestripe
```

Web build for this stack: `API_PUBLIC_URL=http://localhost:8080/ $C --profile web build web`
(the billing screen is at `/settings/billing`).

Gotchas:

- **Under AUTHORITY an org with no wallet gets `503 billing_unavailable` on paid models.**
  Free models still serve. Read the balance once (`billing-dev-provision`) or emit its
  `org.created` fact. `TOKAMAK_BILLING_MODE_DEV=SHADOW` in `.env` observes without charging.
- **The override refuses to start (`:?` interpolation error) without the three generated
  secrets.** That is deliberate; run `make -C tokamak-services setup`.
- **`payment-flows.sh` asserts absolute figures** and refuses a non-empty wallet. Reset first.
  Ports/tokens are env-driven now (`GW`, `FAKE`, `BILLING`, `INT_TOKEN`; defaults 8080/12111/8093,
  token read from `.env`).
- **`fakestripe` is a stand-in, not a simulator.** It answers the nine calls `stripegw` makes and
  signs webhooks the way Stripe does; nothing else.

## Related

- **tokamak-browser-test** — drive a real Chrome window over the running stack to smoke-test
  routes, screenshot pages, and collect per-page HTTP/console errors.
- **tokamak-local-provider** — register a model provider/endpoint, and passthrough semantics.
- **tokamak-cli** — the `tokamak` CLI (unrelated to this stack).
