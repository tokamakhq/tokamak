# Isolated customer UX verification

Run from an isolated repository checkout. This setup uses fresh local secrets,
separate volumes/network and loopback ports. It never needs production credentials.

```powershell
./infra/docker/tokamak/scripts/setup-customer-ux.ps1
pnpm install --frozen-lockfile
$uxCompose = @('--env-file','tokamak-services/.env','-p','tokamak-customer-ux','-f','infra/docker/tokamak/compose.yml','-f','infra/docker/tokamak/compose.preview.yml','-f','infra/docker/tokamak/compose.billing-dev.yml','-f','infra/docker/tokamak/compose.customer-ux.yml','--profile','api','--profile','web','--profile','admin')
docker compose @uxCompose build
docker compose @uxCompose up -d
```

The environment generator refuses to replace an existing environment file.
Customer: `http://localhost:33001`; platform console: `http://localhost:33003`;
API: `http://localhost:38080`; docs: `http://localhost:33002`;
Mailpit: `http://localhost:38025`. Fake payments and inference are local services.
The mail sink being present does not establish that invitations were delivered.

Seed the local service credential using the existing script (Git Bash on Windows).
Read it from the generated environment without printing it:

```powershell
$uxConfig = Get-Content tokamak-services/.env | ConvertFrom-StringData
$env:TOKEN = $uxConfig.TOKAMAK_AUTH_SERVICE_TOKEN
$env:DB_CONTAINER = 'tokamak-customer-ux-api-db-1'
$env:DEV_USER_EMAIL = 'preview@tokamak.local'
& 'C:/Program Files/Git/bin/bash.exe' tokamak-services/scripts/seed-dev-service-token.sh
Remove-Item Env:TOKEN, Env:DB_CONTAINER, Env:DEV_USER_EMAIL
```

Open the customer app, create a shared organization and use its numeric ID below.
The fixture script inserts only disposable identities; tenant memberships,
platform admission and active organization selection use their API contracts.
Auth is restarted once after preview login because its startup process seeds
the configured operator's durable platform-owner assignment.

```powershell
./qa/scripts/seed-customer-ux.ps1 -OrganizationId 1
./qa/scripts/check-customer-ux-permissions.ps1 -OrganizationId 1
```

Generated sessions live under ignored `todos/ux`; do not commit or share them.
The `custom` fixture is a member used for denial scenarios: custom-role creation
must return 409. Personal organization provisioning, team assignments, invitations,
payments and inference need their corresponding journey checks; these scripts
alone do not certify those capabilities.

After source edits rebuild the affected services with the same Compose arguments,
run `up -d`, and reload browser tabs. Reset any viewport/network overrides after QA.
The [browser journey suite](customer-ux/customer-ux.spec.ts) encodes the repeatable
acceptance checks. Record deployment-specific prerequisites with the test results.

## Invitation fixture

As the disposable owner in UX Atlas, open People > Invitations, create an invitation for `ux-recipient@example.invalid`, select Research, edit the pending invitation to also select Engineering, and open its local link as the recipient fixture. Accept and open the organization. Inspect Mailpit at `http://localhost:38025`; all messages remain local. Run `./qa/scripts/check-customer-ux-invitations.ps1` to check delivery evidence, recipient/team memberships and negative permission cases. The script selects a completed Atlas invitation with a retained Mailpit message, resolves its recipient from the roster, and expects foreign team3; it never prints the link credential.

See [invitation configuration and recovery](../tokamak-services/docs/architecture/organization-invitations.md). Full database tests use disposable schemas via `TOKAMAK_AUTH_TEST_DB_DSN` against local port 35432; obtain credentials from the ignored local configuration without printing them.

## Budget fixtures and tests

Run `./qa/scripts/check-customer-ux-budgets.ps1` after refreshing fixture sessions. It verifies owner/billing-admin budget reads, member denial, foreign-team refusal, stale-organization rejection and minimal target metadata. The browser fixtures include a shared calendar-month team budget and a fixed 30-day member threshold. Review and save both modes, edit optional caps back to blank, attempt a child above an organization parent, and inspect the confirmation before delete/reset.

Core migration tests must use a separate disposable database (for this stack, `tokamak_ux_tests`), never the running app database. Set `TOKAMAK_TEST_DATABASE_URL` from the ignored local configuration in memory, then run `go test ./internal/infra/database/migrationtest -run 'Test000092|TestBudgetTeam' -count=1` from `tokamak-services/services/core`. The harness recreates `llm_api`.

At 320 and 390 CSS pixels inspect nested scroll containers as well as document width. A page can conceal horizontal overflow inside an `overflow-y-auto` ancestor. Reset browser device and network overrides after verification. See [budget semantics](../tokamak-services/docs/architecture/usage-budgets.md).


## Final customer journey matrix

See [the automated suite](README.md#complete-disposable-customer-journeys) for
session-token setup and the opt-in command. Create fixture organizations UX Atlas
(id1), UX Borealis(id2), the personal account(id3), and teams Atlas Research(id1),
Atlas Engineering(id2), Borealis Private(id3), Atlas Browser Journey(id4). Member2
belongs to team4. The receipt check requires a fake-provider USD10 credit purchase
with total10.80 under Atlas; IDs are disposable and must not be copied from production.

`check-customer-ux-key-membership.ps1` creates a temporary member key attributed
to team4, removes its member through the API, verifies403 after auth outbox
synchronization, then restores the member and revokes the key. Membership changes
are mirrored asynchronously; this check does not claim instant revocation at the
core response boundary. New invitation identities in the browser suite have no
preapproved invitation and receive tenant/team grants through the actual workflow.
The suite also exercises the explicit Open organization retry while membership
mirroring completes. All email remains in Mailpit; it is restarted in a finally block.

Primary button contrast is measured from rendered foreground/background colors in
both themes, including hover. Reflow checks cover320/390CSS pixels and named controls.
These are focused accessibility checks, not a conformance certification or a human
usability study. Shared color overrides live in root packages/ui/src/tokens/tokens.css; upstream
generated tokens remain unchanged because their generator is not in this checkout.

Mailpit keeps its local message database in the project-owned mailpit-data volume so delivery-failure restarts retain prior evidence.
