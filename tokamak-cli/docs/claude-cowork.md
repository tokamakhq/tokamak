# Claude Cowork through Tokamak

Plan and feasibility evidence are in [the investigation](claude-cowork-investigation.md).

The launch command is `tokamak launch claude-desktop`; it was `claude-cowork`
until 2026-11-15, and that name still resolves to it with a note. The wire
identity is unchanged: requests and telemetry still carry
`X-Client-Name: claude-cowork`, which the server's client identity, OTLP
adapters and Insights key on.

Reviewed version: Claude Desktop 5.11492.5 (the latest Windows release on
2026-11-15), with its bundle re-read and verified live on Windows with
`tokamak launch claude-desktop`: the profile loaded, the picker filled from
`/v1/models`, and Chat and Cowork requests completed through Tokamak. The
config library paths, the UUID `appliedId` rule and every key the launcher
writes are unchanged, the OTLP comma-header drop is still there, and nothing
new is required. Two changes the launcher now handles:

- On every start Claude replaces plaintext secrets in config library profiles
  with a `__sealed__:v1:` value (DPAPI on Windows), so our profile stops
  matching the journal seconds after it is written. Before this fix every
  relaunch asked to rebuild and `--restore` refused. The journal comparison now
  treats a sealed string as equal to any string in the same place; any other
  edit is still caught, and a relaunch writes the key again in plaintext for
  Claude to seal.
- `chatTabEnabled` is deprecated and stops being accepted on 2026-12-17. The
  profile sets `desktopHome: "standard"` instead, drops the `chatTabEnabled:
  true` earlier launchers wrote, and keeps a user's `chatTabEnabled: false`.
 4.23118.1 (2026-11-10, a new major) and 2.37337.1 (2026-10-15) were
pinned without re-reading the bundle. The last bundle review covered 2.9939.4 and 2.19675.0
(2026-10-02, review record).
The launch compares the installed version (the `Claude` MSIX package, or the
`com.anthropic.claudefordesktop` bundle) with that review and warns only below
2.7032.0, the first 2.x build seen running this profile; it never blocks. The
profile loader, the UUID `appliedId` rule, `_meta.json`, every profile key the
launcher writes or removes, the `/v1/models` discovery filter and the OTLP
values are unchanged from 1.46388.4 through 2.19675.0.

Discovery follow-up plan (2026-09-08, Claude Desktop 1.46388.4): remove the
launcher's fixed model list and context preference, enable native authenticated
`GET /v1/models` discovery, and keep model selection inside Claude. Reject Cowork
`--model` before network or configuration writes. Preserve the UUID migration,
restore journal, credentials and telemetry boundaries. Test fresh configuration,
upgrades from pinned profiles, exact restore, and offline diagnostics; rebuild
the local CLI and verify the resulting profile and authenticated catalog response.
The installed gateway discovery parser accepts recognizable Claude IDs or an
`anthropic_family_tier` supplied by the gateway; do not relabel non-Claude models
to bypass that filter. A successful catalog request is not an inference test.

With a current Claude Desktop installation on macOS or Windows, run
`tokamak launch claude-desktop`. Claude fetches the model picker from the configured
Tokamak gateway's authenticated `GET /v1/models` at startup. Cowork `--model` is
rejected; the CLI's saved default does not affect this profile. Select a model
inside Claude. The selected model must support
Tokamak's Anthropic Messages API, streaming and tool use on a Claude-capable
route. Arbitrary non-Claude model equivalence remains unverified. Fully quit and reopen
Claude to apply configuration if it is already running; active tasks are not killed.

Tokamak updates four files: `Claude-3p/configLibrary/8b92564c-7eaf-41ab-a34c-68e6b6f412d0.json`,
`Claude-3p/configLibrary/_meta.json`, and `claude_desktop_config.json` in both
`Claude` and `Claude-3p`. Claude 2.x opens its third-party deployment because the
applied profile sets `inferenceProvider`; it reads `deploymentMode` only from
`Claude-3p/claude_desktop_config.json`, where only `"1p"` (the user switching
back to Claude.ai sign-in) changes anything, and an absent value means first
run. The fourth file, `<data root>/Claude/claude_desktop_config.json`, is what
1.x read; 2.x keeps normal-mode data under `%APPDATA%\Claude` (or its MSIX
copy) and never reads it, so writing it is inert there. It stays in the managed
set so existing restore journals keep validating. Third-party mode affects the
regular desktop app too. Other profiles, MCP configuration, permissions, existing
chat-tab preferences and egress policy are preserved. Standard data roots are `~/Library/Application Support` on macOS and
`%LOCALAPPDATA%` on Windows; the MSIX manifest excludes `%LOCALAPPDATA%\Claude-3p`
from file-system virtualization, so the packaged app reads what Tokamak writes.
A `CLAUDE_USER_DATA_DIR` set for the app moves its data elsewhere and is not
followed. `TOKAMAK_CLAUDE_DESKTOP_DATA` can select a different
absolute parent containing the `Claude` and `Claude-3p` directories. This changes
which files Tokamak targets; it does not relocate the app's own data directory.
The target must match the installed app. Alternate release-channel roots such
as Claude Nest are not configured by this launcher. Set
`TOKAMAK_CLAUDE_DESKTOP` to an absolute desktop executable for nonstandard installs.
Organization-managed policy still takes precedence over local configuration.

The profile contains the configured Tokamak API key in a private user file and
uses bearer authentication. Treat profile, backup and restore-state files as
credentials. The profile sets `modelDiscoveryEnabled=true`, removes
`inferenceModels` (which would override discovery), and removes
`modelPrefer1mContext`. No model list, alias or context capability is invented by
Tokamak. The [native gateway discovery contract](https://claude.com/docs/third-party/claude-desktop/gateway#models)
filters the response to recognizable Claude model IDs or entries the gateway
marks with `anthropic_family_tier`. Non-Claude test models do not become Cowork
models simply because they appear in the catalog. If no eligible models are
returned, or discovery fails, the picker can be empty; Tokamak does not install a
fallback model. Configure a real Claude-capable route on the server.

Existing saved model choices inside Claude may need to be changed in the app's
picker, or start a new task. A conversation retaining a model such as
`claude-opus-5[1m]` is not repaired by rewriting the profile alone. Stale credential helpers (including the 2.x `inferenceCredentialHelperArgs` and
`inferenceCredentialHelperWindows`), OIDC and identity-provider settings
(`inferenceIdpOidc`, `inferenceIdpAuthFlow`) and auth headers are removed from
the selected profile; `inferenceGatewayManagedClaudeCode` is a feature flag and
is kept.
The filter removes `Authorization`, `Proxy-Authorization`, `x-api-key`,
`api-key`, `x-auth-token`, `x-access-token` and `Cookie` case-insensitively.
Other header names are retained; remove credentials carried under any other
custom header before launching. Local cost displays are client estimates,
not Tokamak wallet debits or authoritative server charges.

Client logs/metrics and explicitly enabled traces use the authenticated per-user OTLP endpoint with
`otlpAuthMode=inference-credential`, HTTP/protobuf, and `otlpContentCapture` empty
unless the organization's Insights prompt-summaries switch is on, when it is
`["userPrompts"]` (prompt text only).
Deploy the companion telemetry ingestion
before enabling this profile's protobuf signals; the earlier backend accepts only
JSON logs. The desktop's own events go to `<endpoint>/v1/logs` as JSON whatever
`otlpProtocol` says. Missing user identity leaves client export disabled. Claude
Desktop omits any OTLP header whose value contains a comma, so a multi-tag
`X-Tokamak-Tag` never reached Cowork's telemetry; the tags now also ride as the
`tokamak.tags=a;b` entry of `otlpResourceAttributes` (other entries the user set
are kept). The launcher clears Anthropic endpoint/auth/model variables from the
process it starts, but a Start-menu or `open` activation does not pass that
environment to Claude at all; the app sets the gateway URL, token and headers for
its own Claude Code sessions from the profile. Inference metering remains
server-authoritative.

`tokamak launch claude-desktop --restore` restores the prior files offline. It
checks all files before restoring and preserves unrelated desktop preferences;
profile, profile-selection or foreign deployment-mode conflicts stop the plain
restore and are offered to the interactive reconcile below instead.
Missing or malformed journals cannot adopt already-managed settings as an original
baseline. Reconfiguration does not create backups of managed profiles. Successful
restore removes matching backups and the journal; unknown backup edits stop the
preflight. The pre-write journal permits recovery after partial writes or rollback,
and restore can be retried after interrupted cleanup.
The launcher does not enable auto mode, wildcard network access or permission bypass.

Local tests cover profile serialization, credential transport, preserving policy
and other profiles, discovery without a CLI model, upgrading pinned profiles,
exact restore, and rejecting malformed/edited files. The local authenticated
`/v1/models` response was checked; the installed CLI profile was updated. Live
Cowork inference remains unverified. Subscription-only,
remote and hosted connector features retain Claude's own deployment requirements.

Reconfiguration preserves desktop preferences while refusing profile conflicts and
foreign deployment modes.
Multi-file restore can be retried after a partial failure: already-restored files
are accepted, while conflicting edits still stop recovery. The profile uses
`inferenceCustomHeaders` and authenticated `otlpHeaders` for client attribution.

## Conflicts never dead-end the launch

Claude Desktop rewrites, resets and deletes its own preference files. Because
Tokamak manages exactly one key there, a `claude_desktop_config.json` whose
`deploymentMode` is absent, deleted along with the file, already `3p`, or `1p`
is simply written again — the launch continues without a prompt. Claude 2.x
writes `1p` itself when the user switches back to Claude.ai sign-in; the launch
prints a one-line notice and switches it to the Tokamak deployment, and a plain
`--restore` accepts it too, keeping the user's other preferences. Only a value
Claude never writes (something else selected another deployment) is a real
conflict.

Every remaining conflict — a foreign deployment mode, a profile or config-library
document edited since setup, a missing or malformed journal, a backup that
disagrees — asks instead of failing:

```
⚠ …/claude_desktop_config.json changed since setup; restore or reconcile edits before reconfiguring
? Rebuild the Tokamak Cowork configuration and launch?
  › Yes — restore your saved baseline, reapply Tokamak, then launch
    No — leave every file untouched and exit
```

Accepting rebuilds the managed settings from the recorded baseline (journal
`original`, else the private `.tokamak-backup`, else by stripping only the keys
Tokamak owns), configures again so the fresh journal records a true original,
and proceeds with the launch. Everything Tokamak does not own survives: MCP
servers, desktop preferences, and config-library profiles added beside ours.
Declining exits having written nothing. A later `--restore` still returns the
original baseline, not the reconciled state.

Non-interactive sessions keep a hard, actionable error rather than rewriting a
user's files with nobody watching; set `TOKAMAK_AUTO_RECONCILE=1` to authorize
the same repair unattended. `--restore` offers the same prompt when a drifted
file blocks it, and `tokamak launch codex-app` behaves the same way for
`~/.codex/config.toml`.

## Profile loading compatibility

Follow-up plan (2026-09-08, Claude Desktop 1.46388.4; rechecked on 2.9939.4 and
2.19675.0 on 2026-10-02): use a stable UUID for the
profile filename and `appliedId`, migrate the former `tokamak` profile through
its existing restore journal, and test the desktop loader's UUID acceptance rule,
legacy upgrade, unknown edits and exact restoration before rebuilding the CLI.

Each Claude Desktop build bundles its own Claude Code for Cowork sessions
(2.9939.4 bundles 2.1.284, 2.19675.0 bundles 2.1.286); Tokamak's Claude Code pin
and release manifest do not apply to it.

The installed desktop loader ignores non-UUID `appliedId` values, including the
old `tokamak` ID, and falls back to standard Claude sign-in. This was a launcher
bug, not a request for a Claude subscription. The profile display name remains
Tokamak. Re-running the updated launcher restores the verified legacy files first
and then configures the UUID profile; changed files or malformed journals still
require reconciliation. A failed new setup leaves the original files restored.

Observation record: on 2026-09-08, read the installed Windows MSIX build
1.46388.4's `app.asar`. Its loader checks `appliedId` against
`/^[a-f0-9-]{36}$/`, gives `hybridPointer` precedence over the selected local
profile, and its discovery function calls the configured gateway's
`/v1/models?limit=1000` using the configured credentials and routing headers,
then filters the response to Claude models. On 2026-10-02 the same rules were
found in 2.9939.4 and 2.19675.0, where `hybridPointer` applies only to
`api.anthropic.com`, `api-staging.anthropic.com` and `api.claude.ai`. A model is
offered with 1M context only when the gateway lists `max_input_tokens` of at
least 1,000,000 (or `supports_1m`), which `/v1/models` now publishes.
Minified function names change with every build, so search a new bundle for
stable strings instead: `[managedConfig] Failed to read config library meta`,
`="deploymentMode",`, `/v1/models?limit=1000`, `flatKey:"<key>"`,
`no inference bearer; exporting without it`, and the manifest's
`ExcludedDirectory>$(KnownFolder:LocalAppData)\Claude-3p`. This was direct
source inspection, not a desktop inference test or a modification of the app.

A saved profile is not a successful desktop connection test. Fully quit and
reopen Claude to load it. The local `openai/usagestub-mini` fixture speaks only
Chat Completions and cannot run Cowork; configure a Claude-capable Messages
provider so its catalog model can be discovered and selected before a real
Cowork session. Re-running the launcher updates an unchanged older pinned
profile while preserving its original restore baseline.

Claude may reformat these JSON files after reading them. Setup and restore accept
formatting-only changes by comparing parsed JSON values; changes to managed
profile or deployment settings still require reconciliation. This also permits a saved key rotation without treating
native whitespace changes as conflicting edits. Original restore bytes remain
in the journal. See [Windows validation](windows-client-validation.md).

In both `Claude/claude_desktop_config.json` and
`Claude-3p/claude_desktop_config.json`, only `deploymentMode` is managed (the
first is inert on 2.x, see above). Changes
to preferences and MCP settings survive relaunch, credential rotation and restore,
and drift of that one key is re-applied rather than treated as a conflict.
The config-library profile and selection metadata retain whole-document conflict
checks; this change does not weaken their credential or policy protection.

Restore recreates a missing desktop preferences file, or one reset to only the
managed deployment flag, from its original recorded content. A file Claude
switched to `1p` keeps its other keys and gets the baseline mode back. Any other
replacement without the expected deployment setting must
match a complete recorded state; it is not assumed to be restored. Exact restore
targets are journaled before writes so partial cleanup remains retryable without
accepting unrelated replacement files.
