# CLI organization credentials and shared inference capacity

Each inference key belongs to one account and one organization. Billing uses
the key's immutable organization subject; a browser or CLI organization switch
cannot move an existing key's charges to another wallet. Organization credit,
configured spending budgets, and traffic capacity remain separate checks.

```mermaid
flowchart LR
  Login[Account login] --> Org[Explicit organization approval]
  Org --> Key[Installation credential]
  Key --> Clients[Clients on one or more servers]
  Clients --> Caller[Shared organization, user, team and key limits]
  Caller --> Pool[Shared provider and account capacity]
  Pool --> Billing[Existing credit and budget admission]
  Billing --> Upstream[Provider request]
  Upstream --> Usage[Terminal usage and settlement]
```

## CLI behavior

```sh
tokamak-stag auth                  # Approve an organization in the browser
tokamak-stag auth --org 42         # Request a particular organization
tokamak-stag org list
tokamak-stag org current
tokamak-stag org switch "Acme"    # Name, slug or numeric ID
tokamak-stag switch 42             # Shortcut
tokamak-stag auth --org 42 --team 7          # Attribute this key to team 7 (numeric id)
tokamak-stag auth-token --stdin --org 42
tokamak-stag auth logout           # Revoke/remove the active saved credential
```

One membership is selected automatically. Multiple memberships require a choice;
the browser's active organization is not a fallback. A new account with no
memberships retains the existing personal-organization provisioning flow. First
browser login accepts a numeric `--org`; names can be resolved once an account is
saved. Unattended token login must provide `--org` when membership is ambiguous.

The team a key attributes its usage to follows the same cascade, after the
organization and only within it: one team is taken without asking, several are
offered as a choice, and none skips the question. A key's team is fixed when the
key is created and cannot be changed afterwards, so this is the only point at
which it can be set. `--team` accepts a `/`-joined path such as `engineering/platform`, a unique name or slug, a numeric ID, or `none`; an ambiguous name is refused with the matching paths.
Browser approval resolves the team on the approval page, where the account is
already signed in; `--team` on that path must therefore be a numeric ID, because
the CLI holds no credential able to resolve a name until approval completes.
Unlike `--org`, an unresolved team is never fatal: several teams with no terminal
to ask attributes nothing rather than failing the login, since a key with no team
still works and only reports less. A key created without a team is not left
unattributed at read time — auth derives the owner's first team in the key's
organization on each authentication (see
[usage-budgets.md](usage-budgets.md)).

The existing private `config.json` remains the active client configuration.
Its `organization_profiles` entries partition credentials by API endpoint,
account ID and organization ID. Switching verifies the saved credential's
server-side payer, preserves model preferences, and atomically saves the new
active credential. It does not set the user's global active organization.
Already running clients retain their original key and payer; restart them to use
the new selection. Environment credential/endpoint overrides must be unset before
using `org` or `switch`.

Each environment's configuration directory also contains an `installation-id`
and an OS credential lock. Concurrent login/switch/logout commands refuse to race.
Configuration writes use unique private temporary files and atomic replacement.
Logout removes the active profile; other organizations' saved profiles remain.
Profiles contain credentials and must not be committed or copied between servers.

Repeated login and organization switches reuse valid saved keys. If a secret is
lost, auth cannot return it again: it stores a hash. Browser approval explicitly
confirms replacement of that installation's existing key. Token login is an
explicit recovery operation and compares the current key ID before replacement.
A stale concurrent recovery cannot revoke the newly issued winner. A lost claim
response requires a fresh approval/replacement, not automatic unlimited minting.

## Server key inventory and limits

Auth owns issuance and the classifications `manual`, `cli`, `system`, and
`keycloak`. Public `/auth/api-keys` creation always records `manual`; caller
`source`, `is_system`, or header values do not grant system or CLI provenance.
`POST /auth/cli/api-keys` (also `/api/auth/cli/api-keys`) requires an account JWT
or OIDC login and a UUID installation ID. An inference key cannot issue another
CLI credential or approve a login. Source describes the issuance channel, not
proof that a particular executable or physical machine made the request.

The existing key inventory displays source, installation, client name, payer,
expiry and last use, with source and lifecycle filters. Legacy keys stay usable
and retain their recorded source; their installation is unknown. No migration
revokes them or infers provenance from their name.

| Auth environment setting | Default | Scope |
|---|---:|---|
| `API_KEY_MAX_ACTIVE_CLI` | 20 | Account + organization, across installations |
| `API_KEY_MAX_ACTIVE_MANUAL` | 50 | Account + organization + other source |
| `API_KEY_MAX_CREATES_PER_MINUTE` | 30 | Account + organization, all sources |

Disabled, unexpired keys still count toward inventory limits. Revocation or
expiry frees an active slot. Successful issuance events survive permanent key
deletion, so create/revoke/delete loops cannot reset the minute throttle. The
advisory lock, rotation, issuance event and key insert share one transaction.

## Capacity across servers and keys

Multiple servers and keys are supported. Extra keys never multiply the shared
user-in-organization, team or organization allowance. Caller limits protect all
six generation routes: Chat Completions, Messages, Responses, System One, image generation
and image edits. Model-list, identity, login and resource reads do not consume
generation capacity; this change introduces no model-list cache. Neither does a
text generation that names a model nothing can serve. The model gate resolves
the model before traffic-guard and exempts the request from it, and the
handler answers 404 (see [models.md](../reference/models.md#resolution-cache-and-the-model-gate)).

The byte-preserving inference forwarder additionally reserves provider and actual
credential/account capacity before billing admission, and checks it again before
each credential rotation. This covers relay-backed routing and native pooled
forwarding. Other provider adapters retain caller limits; do not treat this as an
account limiter for traffic that bypasses the forwarder or Tokamak itself.

Native pooled tokens use their stable account fingerprint, shared across
organizations and refreshed secrets. Provider-key requests use a secret hash;
no raw key is persisted in capacity tables. A provider's `metadata.capacity_group`
can name an aggregate pool, for example `lab-shared`. Otherwise the group is a
SHA-256 fingerprint of its base URL. Provider aliases for the same gateway should
set the same group, especially when their URLs differ. An upstream relay hides its
own upstream accounts: Tokamak can bound the gateway aggregate, while the relay
must enforce its own underlying account limits.

`INFERENCE_TRAFFIC_POLICY` accepts a JSON object. Omitted scope fields retain defaults;
an entry in `overrides` replaces all three limits for its scope. Zero disables that
dimension. Negative or unknown fields fail startup. Platform operators also edit the setting online on the console's Platform › Traffic limits page (typed `GET`/`PUT /v1/admin/traffic-policy`, `DELETE …/override`, `admin.settings.manage`): each limit is a named field, values above the sanity ceilings are refused, a save shows its diff first and takes effect on the next admission without a restart, and a bad stored value keeps the last good policy. The same page carries `INFERENCE_COOLDOWN_MAX` and the `enforce.disable_cooldown` / `disable_concurrency` / `disable_rate` switches, which suppress the refusal but keep the accounting.

| Scope | Concurrent | Requests per minute |
|---|---:|---:|
| Organization | 32 | 600 |
| User in organization | 8 | 120 |
| Team in organization | 16 | 300 |
| Key | 4 | 60 |
| Provider group | 16 | 600 |
| Upstream account | 4 | 60 |

These are deployment defaults, not vendor entitlements. Tune them below the
upstream contract and load-test the resulting limits. Example:

```json
{
  "user": {"concurrent": 4, "rpm": 60, "tpm": 0},
  "overrides": {
    "organization:42": {"concurrent": 12, "rpm": 180, "tpm": 0},
    "provider:lab-shared": {"concurrent": 8, "rpm": 120, "tpm": 0}
  }
}
```

Optional `tpm` is a conservative reservation budget per fixed UTC minute, disabled
by default. It reserves serialized input bytes plus the largest declared output
bound multiplied by `n`, without refunding or manufacturing usage. With TPM enabled,
an omitted/unreadable output bound, server-side history, multimodal input or
provider-executed tools are refused with 422. This reservation metric is separate
from measured billable tokens and the existing usage-budget policies.

PostgreSQL locks all relevant scopes in sorted order and checks/inserts leases
atomically across replicas. One admission is four round trips whatever the
number of scopes (`trafficlimitrepo.Acquire`): BEGIN, one
statement taking the sorted advisory locks, one set-based statement that reads
every scope, decides and writes only when nothing refused, and COMMIT. It was
six statements per scope (20 for three scopes, 26 for four). The locks stay a
statement of their own so the decision reads a snapshot taken after they are
granted. A 90-second lease renews every 20 seconds; losing
renewal cancels the upstream before the lease expires. Client disconnects retain
capacity while the bounded forward drains terminal usage. Completed work releases
capacity once; a crashed process's leases expire. Minute windows are conservative:
attempts rejected later by billing still count, and adjacent windows can burst.

Overload returns 429 with `Retry-After`; an unavailable capacity store returns
503. A provider 429 establishes a shared cooldown, honoring Retry-After up to
`INFERENCE_COOLDOWN_MAX` (60 seconds by default, live-editable up to a hard
15-minute clamp; 30 seconds, or the ceiling if lower, when no header is sent).
That bounds how long Tokamak parks the model; the client sees the provider's own
429 `Retry-After`. A relayed upstream 5xx `Retry-After` is capped at 60 seconds
on the way out, because Codex 0.158+ waits it out before every re-send.
It parks the refused model, the account for a pool or organization key, and the
whole endpoint only when no model was identified. Credential rotation permits at
most two retries, with no queue or unbounded retry loop. Native account cooldowns
also update enrolled sibling credentials across organizations.

Billing remains evidence-based. Post-dispatch outcome writes have a separate
15-second persistence timeout, preserving completed evidence after client
cancellation. Unknown outcomes still go to the existing fenced finalizer; this
change never releases credit holds using inferred zero usage or direct SQL.

## Infrastructure rollout and local verification

1. Apply auth migration 26 and core migration 96 using the migration role. Both
   add tables/columns; no existing credential or wallet is changed. New runtime
   table grants follow existing application-writer grants.
2. Roll all auth and core replicas, with the same capacity policy on every core
   replica and one shared core database/schema. Old replicas do not enforce these
   controls; complete the backend rollout before shipping the updated CLI/web.
3. Set a shared `capacity_group` on aliases of the staging gateway, and choose
   provider/account limits with infrastructure. Keep gateway/provider state on its
   existing persistent volumes. No new cache or queue service is required.
4. Deploy web and CLI, then test login with one and multiple organizations,
   switching back without minting, expiry/recovery, and two independent servers
   sending simultaneous requests. Check payer/usage in the existing dashboards.
5. Verify 429/503/422 responses, replica termination, streamed cancellation and
   recovered capacity. Watch existing request/error telemetry and billing
   reconciliation; avoid interpreting 402 as an overload response.

Local regression suites include real PostgreSQL issuance races and rotations,
HTTP account approval/provenance, shared capacity/rate/cooldown transactions,
actual forwarding to a mock upstream, canceled billing dispatch, CLI subprocess
switching and environment isolation. DB tests require `TOKAMAK_AUTH_TEST_DB_DSN`
and `TOKAMAK_CORE_TEST_DB_DSN`. Run core DB packages with `go test -p 1 ./...` on
an isolated pgvector database: the existing test migrations install an extension
in each temporary schema and cannot run those migrations concurrently.
