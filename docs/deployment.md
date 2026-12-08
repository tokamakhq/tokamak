# Deploying Tokamak

This guide covers running Tokamak yourself. The backend's own reference (ports, environment
variables, Compose fragments) is [tokamak-services/docs/deployment.md](../tokamak-services/docs/deployment.md);
the configuration contract is
[tokamak-services/docs/reference/configuration-contract.md](../tokamak-services/docs/reference/configuration-contract.md).

## What you deploy

This repository does not publish container images. Build the six below from it with the
Dockerfiles in [`infra/docker/tokamak`](../infra/docker/tokamak) (the Compose files do this):

| Image | What it is |
|---|---|
| `gateway` | The only public listener (`:8080`): route policy, delegation JWTs, proxying |
| `core` | Inference routing, catalog, usage metering, limits, admin APIs |
| `auth` | Identity, sessions, API keys, the single RBAC engine |
| `billing` | Wallets, grants, the append-only ledger, credit authorizations. Keep it cluster-private |
| `tokamak-web` | Customer web app. It serves the public docs under `/docs`, proxied to the `docs` Compose service or, with `--build-arg DOCS_MODE=static`, bundled into the image |
| `tokamak-admin` | Platform operations console |

The four services are versioned and released together. Mixing versions (gateway at one
release, core at another) is not supported.

For a single host without billing, [Tokamak Lite](#tokamak-lite) packages gateway, core, auth
and both apps into one image (`lite.Dockerfile`) that needs only PostgreSQL.

## Local and single-host: Docker Compose

```bash
pnpm install
make tokamak-setup      # scaffold tokamak-services/.env from config/env.dev.example
make tokamak-up-dev     # Postgres + Redis, then auth + core: migrate, seed the dev service token, restart them
COMPOSE_PROFILES=api,web,admin make tokamak-up   # gateway, billing and the frontends
make tokamak-health
```

Before exposing the stack beyond your machine, use `tokamak-services/config/env.prod.example`
as the starting point, set real secrets (see [SECURITY.md](../SECURITY.md#handling-secrets)),
and put a TLS-terminating proxy in front of the gateway.

## Tokamak Lite

Tokamak Lite is one application container plus PostgreSQL, for self-hosting, evaluation and
usage tracking. It runs gateway, core and auth as child processes of the `tokamak-lite`
launcher, serves the customer app (with the docs) and the platform console, and needs no
billing service, Keycloak, SMTP, Redis, S3 or monitoring stack.

```bash
IFS= read -rs -p 'PostgreSQL superuser password: ' LITE_POSTGRES_SUPERUSER_PASSWORD; echo
IFS= read -rs -p 'Auth database password: ' LITE_POSTGRES_AUTH_PASSWORD; echo
IFS= read -rs -p 'Core database password: ' LITE_POSTGRES_CORE_PASSWORD; echo
IFS= read -rs -p 'Administrator password: ' TOKAMAK_LITE_ADMIN_PASSWORD; echo
export LITE_POSTGRES_SUPERUSER_PASSWORD LITE_POSTGRES_AUTH_PASSWORD LITE_POSTGRES_CORE_PASSWORD TOKAMAK_LITE_ADMIN_PASSWORD
TOKAMAK_LITE_ADMIN_EMAIL=you@example.com \
  docker compose -f infra/docker/tokamak/compose.lite.yml up -d --build
```

Compose records the administrator password in the container's configuration, where `unset` in your
shell, `docker compose restart` or a reboot does not remove it; the one-time bootstrap stops it from
recreating the account but not from staying readable there. Once the first start has succeeded (the
log shows `ready`, and you can sign in), drop the password from the Compose inputs and recreate the
Lite service without it. Volumes are kept, so nothing else changes:

```bash
unset TOKAMAK_LITE_ADMIN_PASSWORD   # and remove it from any .env file Compose reads
TOKAMAK_LITE_ADMIN_EMAIL=you@example.com \
  docker compose -f infra/docker/tokamak/compose.lite.yml up -d --force-recreate tokamak-lite
```

Do not use `docker compose down -v`, which deletes the volumes.

On a newly initialized database volume, neither service runs as a database superuser, and neither
can read or change the other's tables. The PostgreSQL image's bootstrap superuser
(`LITE_POSTGRES_SUPERUSER`, default `postgres`, password `LITE_POSTGRES_SUPERUSER_PASSWORD`) is used
only on the volume's first start, by `infra/docker/tokamak/lite-db-init.sh`, which creates one
login role per service, each `NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS`:

| Role | Variables (Compose) | Owns | Extra privileges |
|---|---|---|---|
| auth | `LITE_POSTGRES_AUTH_USER` (default `lite_auth`), `LITE_POSTGRES_AUTH_PASSWORD` | schema `tokamak_auth` | `CONNECT`, `TEMPORARY` and `CREATE` on the database |
| core | `LITE_POSTGRES_CORE_USER` (default `lite_core`), `LITE_POSTGRES_CORE_PASSWORD` | schema `llm_api` | the same, plus `SET` on the custom parameters `tokamak.usage_maintenance` and `tokamak.usage_rollup_write` |

The database (`LITE_POSTGRES_DB`, default `tokamak`) and its `public` schema stay with the
superuser. Compose pins the image's own database (`POSTGRES_DB`) to `postgres`, so a custom
superuser name creates no database of that name, and the init script refuses a `LITE_POSTGRES_DB`
of `postgres` or a template. That refusal leaves a volume without the Lite roles: the healthcheck
never passes and Lite does not start, so remove that volume and start again with another name. The
superuser keeps both databases; `PUBLIC` loses `CREATE` on `public` and `CONNECT` on the `postgres` maintenance database,
and neither role has any right on the other's schema. Nothing crosses the schema boundary: core
reaches auth's data only through auth's HTTP API. The extra privileges are the minimum the
migrations need, found by running them as these roles on PostgreSQL 18. `CREATE` on the database
is needed because both services run `CREATE SCHEMA IF NOT EXISTS`, which PostgreSQL authorizes
before it looks for the schema; it lets a role create new schemas, never touch another role's.
The local initializer also grants `SET` on the two custom usage parameters. Managed PostgreSQL
can provision Lite's two schema-owning roles without those grants. The usage functions restore the
caller's settings after each call, and the billing activation check still requires PostgreSQL to
permit the maintenance declaration on the merge function. Lite never receives the superuser
password and does not enable billing.

The script runs only on an empty volume. A volume created by an earlier Compose file keeps the roles
it was created with (in the first version, a single superuser role shared by both services) until
you move the data to a newly initialized volume.

All three database passwords have no default: every `docker compose` command for this file needs
them, so keep them in a secret manager or a mode-0600 `.env` file rather than typing them on the
command line. Compose hands each service's login to the launcher as separate components
(`TOKAMAK_LITE_DB_HOST`, `_PORT`, `_NAME`, `_SSLMODE`, and `TOKAMAK_LITE_DB_AUTH_USER` /
`_AUTH_PASSWORD`, `TOKAMAK_LITE_DB_CORE_USER` / `_CORE_PASSWORD`), so a password may contain any
character. The launcher gives auth and `auth-local-user` the auth login and core the core login.
Outside Compose, a single shared `TOKAMAK_LITE_DB_USER` / `TOKAMAK_LITE_DB_PASSWORD` (or
`TOKAMAK_LITE_DATABASE_URL`) still works for both, without that separation, and
`TOKAMAK_LITE_AUTH_DATABASE_URL` / `TOKAMAK_LITE_CORE_DATABASE_URL` set either service's URL directly.
However they are given, the two logins may differ only in user and password: the host, port,
database name and connection options (such as `sslmode`) must be the same, or Lite refuses to start.
The install checks (fresh database, keyring claim, account commands) run over auth's connection, so
core must use that same database.

The database healthcheck logs in over TCP as both roles and runs `SELECT 1`, so Lite starts only
once both can authenticate. Compose initializes the database with
`POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 --auth-local=scram-sha-256`. Without it, initdb
trusts every local-socket and loopback connection, so connections made inside the database
container (this healthcheck, a `docker exec psql`) would not need a password. Like the roles, this
applies only to a newly initialized volume; an existing volume keeps its `pg_hba.conf`.

The customer app and API are on `http://localhost:8080` and the console on `http://localhost:8081`.
Compose publishes both on loopback only; set `TOKAMAK_LITE_WEB_BIND` / `TOKAMAK_LITE_ADMIN_BIND`
to widen that behind a firewall or proxy.

What differs from the full stack:

| Area | Lite behaviour |
|---|---|
| Billing | Not shipped. Core runs with `TOKAMAK_BILLING_MODE=DISABLED`, the gateway does not mount `/v1/billing/*`, and `GET /v1/auth-config` reports `billing_enabled: false` so both apps hide wallets, deposits and credit messaging. Usage is still metered and costed on `token_usage`. |
| Sign-in | Auth checks passwords locally (`TOKAMAK_AUTH_PASSWORD_DIRECTORY=local`) with Argon2id and a 10-failure / 15-minute lockout. Direct Google Workspace sign-in is optional. Both methods issue Tokamak sessions. Lite does not offer password self-sign-up, emailed codes or password reset email. |
| Accounts | The first administrator is created once, from `TOKAMAK_LITE_ADMIN_EMAIL` / `TOKAMAK_LITE_ADMIN_PASSWORD`, and granted platform Owner (`auth-local-user bootstrap-admin`, which records its completion in the auth database). Later boots never recreate it, even if accounts are deleted, so credentials left in the environment cannot bring back a retired owner. Password resets use `tokamak-lite user set-password --email a@b.c`; new accounts add `--create`. A new local account gets the platform Member role, the baseline every account has, in the same step. An additional platform Owner, for example a replacement for the first administrator, also needs `--platform-owner`, which additionally grants the platform Owner role to that one account. See the commands below. The command needs a container that has started once (it never generates the install's secrets) and does not read the bootstrap variables. Setting a password records an approved invite for the address (the operator's approval), clears any lockout and ends the account's sessions. Approved people get a personal organization at first sign-in; anyone signed in can create a shared organization from the web app, and the administrator turns on its features (data capture, guardrails, insights) in the console. |
| Data capture | Bodies are stored on the container's `/data` volume (`TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`) instead of S3; exports and raw records download through the API with the caller's session. One core instance only. |
| Insights summaries | Off until `TOKAMAK_CORE_INSIGHTS_SUMMARY_*` names a model endpoint; other insights work without it. |

![Tokamak Lite sign-in: email and password only](assets/tokamak-lite/web-sign-in.png)
![Billing replaced by usage cost on Lite](assets/tokamak-lite/web-billing-not-available.png)

Run the account commands on the Docker host, from the repository checkout. `docker compose ... exec
-T tokamak-lite` runs them inside the Lite service of that Compose project and passes the password
on standard input. Use the same project selection as at startup (the same `-p` / `--project-name` or
`COMPOSE_PROJECT_NAME`), so the command reaches the intended installation. To reset an existing account's password (it fails if no
account uses the address, so a typo cannot create one):

```bash
IFS= read -rs -p 'New password: ' TOKAMAK_LOCAL_USER_PASSWORD; echo
printf '%s\n' "$TOKAMAK_LOCAL_USER_PASSWORD" | \
  docker compose -f infra/docker/tokamak/compose.lite.yml exec -T tokamak-lite tokamak-lite user set-password --email person@example.com
unset TOKAMAK_LOCAL_USER_PASSWORD
```

To add a new person, add `--create`. Use it only when you intend to create the account:

```bash
IFS= read -rs -p 'New password: ' TOKAMAK_LOCAL_USER_PASSWORD; echo
printf '%s\n' "$TOKAMAK_LOCAL_USER_PASSWORD" | \
  docker compose -f infra/docker/tokamak/compose.lite.yml exec -T tokamak-lite tokamak-lite user set-password --email person@example.com --create
unset TOKAMAK_LOCAL_USER_PASSWORD
```

To add another platform Owner, for example a replacement for the first administrator:

```bash
IFS= read -rs -p 'New owner password: ' TOKAMAK_LOCAL_USER_PASSWORD; echo
printf '%s\n' "$TOKAMAK_LOCAL_USER_PASSWORD" | \
  docker compose -f infra/docker/tokamak/compose.lite.yml exec -T tokamak-lite tokamak-lite user set-password --email owner@example.com --create --platform-owner
unset TOKAMAK_LOCAL_USER_PASSWORD
```

Sign in to the console as the new owner and confirm the platform Owner role there before retiring
the original administrator.

#### Direct Google Workspace sign-in

1. In Google Cloud, open **Google Auth Platform**. Set **Audience** to **Internal**
   in a project owned by your Google Workspace organization.
2. Under **Clients**, create a **Web application** OAuth client. Add both Lite
   public origins with `/auth/callback` appended as **Authorized redirect URIs**
   (for example `https://tokamak.example.com/auth/callback` and
   `https://admin.example.com/auth/callback`).
3. Pass `TOKAMAK_AUTH_GOOGLE_CLIENT_ID`, `TOKAMAK_AUTH_GOOGLE_CLIENT_SECRET`
   and `TOKAMAK_AUTH_GOOGLE_WORKSPACE_DOMAIN=example.com` to the Lite
   container and restart it. Supply the client secret through the deployment's
   secret store. Omit all three settings for password-only sign-in.
4. Choose **Continue with Google** on either app. An existing Tokamak account
   requires its current Tokamak password on first use to link the Google
   identity to the same user ID. This preserves the account's password,
   platform role and organization memberships. A new verified Workspace
   account starts as a regular member and needs an organization invitation
   to join an existing shared organization. The admin console still requires
   an eligible platform role.

Use the existing internal email domain settings (`TOKAMAK_AUTH_INTERNAL_EMAIL`
and `TOKAMAK_CORE_INTERNAL_EMAIL`) for automatic personal organization setup
for employees.

#### Self-hosted CLI downloads

Deployments can publish customized CLI installers at `/install.sh` and `/install.ps1`
alongside binaries and a checksum manifest under `/cli/`.

Generate the checksum manifest with `scripts/release/make-manifest.py` (optionally
passing `--band dev|stag` for non-default bands). Render both installers at build time
with `TOKAMAK_INSTALLER_RELEASES_URL` (for example `https://tokamak.example.com/cli`),
and optionally `TOKAMAK_INSTALLER_BAND` and `TOKAMAK_INSTALLER_API_URL`. For Lite,
[the CLI asset Dockerfile](../infra/docker/tokamak/lite-cli-assets.Dockerfile) layers
the staged installers and `/cli/` release assets onto the deployed image.

#### Launcher configuration

Configuration is `TOKAMAK_LITE_*` for the launcher, plus any service runtime name
(`TOKAMAK_CORE_*`, `TOKAMAK_AUTH_*`, `TOKAMAK_GATEWAY_*`) passed through to that service alone.
The launcher variables are:

- The database, either as one URL in `TOKAMAK_LITE_DATABASE_URL` (its parts must be URL-encoded)
  or, when that is unset, as components the launcher escapes itself: `TOKAMAK_LITE_DB_HOST`,
  `TOKAMAK_LITE_DB_PORT` (default `5432`), `TOKAMAK_LITE_DB_NAME`, `TOKAMAK_LITE_DB_USER`,
  `TOKAMAK_LITE_DB_PASSWORD` and `TOKAMAK_LITE_DB_SSLMODE` (default `disable`). Compose uses the
  components. Only the host, port and database name are logged.
- `TOKAMAK_LITE_PUBLIC_URL` and `TOKAMAK_LITE_ADMIN_PUBLIC_URL`: browser origins (scheme, host and
  optional port; no path, query, fragment or credentials). They are canonicalized as a browser
  would (lowercase, default port dropped, IPv6 literals compressed) and must name different
  origins. Hosts must be ASCII: give an internationalized name in its punycode (`xn--`) form.
  IPv6 zones and IPv4 shorthands such as `127.1` are refused. Unset, they default to
  `http://localhost:<TOKAMAK_LITE_WEB_PORT>` and `http://localhost:<TOKAMAK_LITE_ADMIN_PORT>`; the
  Compose file instead defaults them to the published host ports.
- `TOKAMAK_LITE_TRUSTED_PROXIES`: comma-separated CIDRs or addresses of a proxy in front of Lite. Empty by
  default, and then Lite drops every client-supplied `X-Forwarded-*` and `Forwarded` header and
  rebuilds them from the connection before forwarding to the gateway. From a listed peer it keeps
  `X-Forwarded-Proto`, `-Host` and `-For` and appends the peer to the `-For` chain. Set it to your
  TLS proxy's address so the gateway sees `https`.
- `TOKAMAK_LITE_WEB_PORT` (default `8080`), `TOKAMAK_LITE_ADMIN_PORT` (default `8081`),
  `TOKAMAK_LITE_DATA_DIR` (default `/data`) and `TOKAMAK_LITE_START_TIMEOUT` (default `180s`;
  bounds the whole bootstrap, migrations included, and each service's start). The data directory
  must already exist: a mounted volume (Compose mounts `lite-data` at `/data`, and the image
  declares `/data` as a volume) or a directory you provision. Lite refuses to start without it and
  creates directories only below it.
- `TOKAMAK_LITE_ADMIN_EMAIL`, `TOKAMAK_LITE_ADMIN_PASSWORD` and `TOKAMAK_LITE_ADMIN_NAME`: the
  first administrator (see Accounts above).

The launcher owns the internal ports, peer URLs, database DSNs and schemas, the billing and sign-in
mode, and every setting that must agree between services or with bootstrap: the service secrets
(`TOKAMAK_AUTH_JWT_SIGNING_SECRET`, `TOKAMAK_AUTH_ENCRYPTION_SECRET`,
`TOKAMAK_CORE_MODEL_PROVIDER_SECRET`, `TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY`,
`TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET`), core's service token, the delegation key id and audience,
and the gateway's trusted proxies. Operator values for these are ignored with a warning; supply the
secrets through their `TOKAMAK_LITE_*` names instead.

First boot generates the signing and encryption secrets into `/data/secrets/lite.env` (mode
0600), holding a kernel lock on `lite.env.lock` so concurrent starts agree on one set. The secrets
directory must resolve inside the data directory, and `lite.env` and its lock must be regular files,
not symlinks, FIFOs or devices; otherwise Lite refuses to start before writing anything. On Unix an
existing `lite.env` must also be private: if group or others can read or write it (for example
after a restore), startup and the account commands stop and say to run `chmod 600` on it. The
account commands apply the same rules when they read the file, and never create it. On every
start, before any key is used, it syncs the file, the secrets directory, the data directory and the
data directory's parent to disk, so a start interrupted between writing and syncing is completed
by the next one. Each secret can instead
be supplied as `TOKAMAK_LITE_<NAME>` (see the file); externally supplied secrets are not copied
into the file. The first boot always writes `lite.env`, even when every secret is external and the
file holds only its header: its existence marks the install as initialized. Secrets are generated
only when `lite.env` does not exist yet: if the file exists and a secret is in neither the file nor
its `TOKAMAK_LITE_*` variable (a damaged or partly restored file, or an external key dropped from
the deployment), Lite refuses to start, names the missing keys and leaves the file alone. Restore
them from backup or set them as `TOKAMAK_LITE_*` variables; new keys would make data encrypted with
the old ones unreadable. A missing `lite.env` alone does not prove a new install either: before
generating any key, Lite waits for the database (up to `TOKAMAK_LITE_START_TIMEOUT`) and asks auth
(`auth-local-user install-status`). If the database already belongs to an install, Lite refuses to
start and asks you to restore `lite.env` or supply every secret as its `TOKAMAK_LITE_*` variable.
On every start Lite also binds the database to its secret set, identified by a SHA-256
fingerprint of the secrets (never the secrets themselves). The auth migrations and that claim are
one step, `auth-local-user migrate-and-claim`, run in a single process under one PostgreSQL
advisory lock: a database already claimed by different secrets answers `mismatch` before any
migration runs and is left untouched; otherwise the migrations run and the claim is written, with
no window for another install in between. Only a failed run (the database not up yet, a lost
connection) is retried, until `TOKAMAK_LITE_START_TIMEOUT`; an answer is final. A refused start
never seeds tokens, creates accounts or starts the services. The secret set is therefore fixed for the life of the database: changing any
`TOKAMAK_LITE_*` secret is refused, not rotated. Every secret must be 32 to 512 visible ASCII
characters (no spaces or control characters), and the service token must also be a Bearer token
(letters, digits and `- . _ ~ + /`, optionally ending in `=`). Only an empty variable counts as not
supplied; any other value, whitespace included, is validated as given. Invalid values are refused
before `lite.env` is written or the database is claimed. The `tokamak-lite user` commands check the claim
read-only (`auth-local-user check-keyring`) and change accounts only on `match`, refusing a database that is
unclaimed (`none`), not yet migrated (`absent`) or claimed by other secrets (`mismatch`).

The first-administrator bootstrap runs whenever `TOKAMAK_LITE_ADMIN_EMAIL` is set. After the first
start the password may be removed: auth's completion record lets the bootstrap succeed without it.
On a fresh install an empty password is refused and Lite does not start, so it never runs without
an owner. For `TOKAMAK_LITE_ADMIN_PASSWORD` without `TOKAMAK_LITE_ADMIN_EMAIL`, Lite asks auth
(`auth-local-user bootstrap-status`) on every start: once the first administrator exists
(`complete`) the leftover password is ignored with a warning; until then (`none` or `pending`) Lite
refuses to start, including on automatic restarts. It never blocks the account commands.

Back up the whole `lite-data` volume together with PostgreSQL, and restore them together. The
volume holds both the secrets file (losing it signs everyone out and makes stored provider keys
unreadable) and the data capture bodies under `/data/capture` (without them, capture records remain
but their bodies are gone), as well as uploaded media and the usage journal. `lite.env` holds only
the secrets Lite generated: any secret supplied externally as a `TOKAMAK_LITE_*` variable is not in
it, so the database and volume alone are not a complete backup. Keep the original values of external
secrets in a recoverable secret store and supply the same values when you restore; Lite refuses to
start without them, and a new value cannot decrypt the restored data.

On `docker compose stop`, the launcher drains HTTP for up to 25 seconds and stops its services
within a 40-second total budget; Compose's `stop_grace_period` is 60 seconds.

With `http://` public URLs Lite runs the `dev` configuration profile, which permits the
non-secure refresh cookie a plain-HTTP origin needs. For anything reachable by others, put a
TLS-terminating proxy in front, set both public URLs to its `https://` addresses, and Lite switches
to the `prod` profile. Gateway, core and auth listen on internal ports (18080, 18090, 18092)
that Compose does not publish; like the full stack, they are reachable from other containers on
the same Docker network, so keep Lite on its own network.

### Single-workspace access

Set `TOKAMAK_AUTH_WORKSPACE_ORGANIZATION` and
`TOKAMAK_CORE_WORKSPACE_ORGANIZATION` to the same public ID of an existing,
active shared organization to restrict customer workspace selection and CLI
approval to that organization and disable self-serve workspace creation.
In Tokamak Lite, set both on the Lite container.
An unknown, archived, or Personal workspace ID prevents auth from starting.

The workspace list and approval form show the configured workspace to its
active members. Verified-domain enrollment still runs during sign-in when
configured for the organization. Existing Personal workspace records are
retained. Keys bound to other organizations and legacy unbound keys are
refused, so affected CLI installations must authorize a new workspace key.

## Kubernetes

This repository does not ship a Helm chart. Model four workloads (gateway, core, auth,
billing) and the two frontends, expose only the gateway (and the web apps) through your
ingress or Gateway API, and keep billing cluster-private: the gateway reaches it under a
delegation JWT with audience `tokamak-billing`, and core reaches it with a separate service
credential on the inference admission path.

### Billing's fail-closed configuration

Three settings disable billing, loudly or silently, if they are wrong:

| Variable | Behaviour when unset or wrong |
|---|---|
| `TOKAMAK_BILLING_URL` | The gateway does not mount `/v1/billing/*` at all |
| the `/internal/v1/*` service secret | Those money routes are not registered, deliberately: an unauthenticated endpoint that moves customer money is worse than a missing one. Comma-separated so a rotation can hold two values |
| `TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION` | Development and CI only. Production must wire a real revocation checker |

Billing also refuses to boot without a DSN, and its `/readyz` fails until the configured
schema is migrated.

## Database migrations

Core, auth and billing each own a schema in PostgreSQL and migrate on boot. Core is gated by
`AUTO_MIGRATE` (default `true`); auth and billing always migrate, because an opt-in once let
a binary run against an older schema than it queried. Billing takes a cluster-wide advisory
lock while it does.

Each service ships one baseline migration (`000001_baseline`) for a fresh install; later
schema changes are numbered forward migrations after it. Rules for adding one are R6 in
[tokamak-services/AGENTS.md](../tokamak-services/AGENTS.md): numbers are monotone, merge
migration PRs in ascending order, and a down migration that cannot restore data says so.

`token_usage` is partitioned by month. The baseline creates the current and next month's partitions, and core's maintenance job (`ensure_usage_partition`) creates later ones; see
[usage-partitioning](../tokamak-services/docs/reference/usage-partitioning.md).

Post-deploy RBAC verification queries are in
[rbac.md](../tokamak-services/docs/architecture/rbac.md#operational-checks).
