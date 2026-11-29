# `tokamak launch`

Use `tokamak launch <tool> --model <catalog-id> [-- client-arguments]` after
`tokamak auth`, or supply `TOKAMAK_API_KEY` and `TOKAMAK_BASE_URL` in the process
environment. Do not put credentials in command arguments or committed files.
For a self-hosted stack see [Launch Claude Code against your local stack](../../docs/launch-claude-local.md).
`--model` selects a model served by the configured Tokamak endpoint. Omit it to
use the saved default for clients other than ordinary Claude Code and Cowork; an empty
required model is rejected. Login does
not choose a default: when none is saved, the first interactive launch of an agent
that needs one (Codex CLI, OpenCode, Pi, the external agents except Cowork) asks and
saves the pick. Codex CLI is included because its own default (`gpt-6.1-sol` since
0.159.1) is an OpenAI id outside Tokamak's catalog. Without a terminal or a readable catalog it warns and continues, so the empty
model is rejected as before. Pickers group models by vendor (a server `group` field,
when present, wins), sort A→Z inside each group (numbers numerically, so
`gpt-9` precedes `gpt-10`; an alias follows its base model) and show display
name, context window and an `alias` tag.
Cowork uses `tokamak launch claude-desktop` with no `--model`: Claude discovers
eligible models from Tokamak `/v1/models` and owns the model picker.

## The tool positional is an agent name

The tool positional is always an agent name; a model is chosen only with `--model`. For example, use `tokamak launch claude --model minimax`, not `tokamak launch minimax`. `--model` resolution is unchanged for
every agent: exact ids, short forms and family prefixes still resolve against the
catalog, and an ambiguous prefix opens a picker. Any other word now fails with
`Unknown tool '<word>'`, the list of tools and that hint, before authentication,
updates, installs or network calls, and exits with status 1. Codex App reports a
model outside the catalog as `Unknown model '<id>'` and lists the catalog.

## Client contracts

| Tool | API | Configuration and native features | Guide |
|---|---|---|---|
| `claude` | Messages | Private per-run settings overlay; user/project settings, plugins, MCP and permissions retained | [Claude Code](claude-code.md) |
| `opencode` | Chat Completions | Merged inline provider, primary and small models; project files preserved | [OpenCode](opencode.md) |
| `deepseek-harness` | Chat Completions | `dsh web --patch`, private overlay of the default-model and provider entries; profiles and sessions retained | [DeepSeek Harness](deepseek-harness.md) |
| `codex-app` | Responses | Persistent desktop provider with endpoint/band/key-fingerprint-bound credential helper and restore journal | [Codex App](codex-app.md) |
| `codex` | Responses | Per-invocation provider overrides; actual CODEX_HOME, sessions, instructions and skills retained | [Codex CLI](codex-cli.md) |
| `copilot` | Responses | Custom-provider environment; GitHub auth and native tools retained | [Copilot CLI](copilot.md) |
| `droid` | Chat Completions | Merged custom model, environment key reference, backup; installs the official npm package if missing | [Droid](droid.md) |
| `oh-my-pi` | Responses | Merged provider registry and temporary model-role overlay; profile paths pinned | [Oh My Pi](oh-my-pi.md) |
| `claude-desktop` | Messages | Named desktop third-party deployment profile; `/v1/models` discovery, private credential file and restore journal | [Claude Desktop (Cowork)](claude-cowork.md) |
| `pi` | Responses | Legacy Pi provider and settings under the Pi agent home | [Attribution](attribution.md) |
| `jan-agent` | Chat Completions | Built-in `tokamak` provider supplied at run time (argv and environment); nothing written to `~/.jan`; launch gated on the `jan cli agent status` capability report | [Jan Agent](jan.md) |

Client tools execute in the client. Tokamak forwards inference and meters its
usage; it does not execute shell commands or MCP tools. Streaming, images,
reasoning, tool calling and long contexts require a compatible routed model and
provider. Subscription, hosted connectors and remote features remain subject to
the client's own deployment requirements. Configuration fixtures establish the
launcher contract; they are not live compatibility certification for every version.

## Claude options

Plain `tokamak launch claude` resets Claude's model choice for the session to its
native default through Tokamak when native routing is configured. Otherwise an
interactive catalog picker, grouped by vendor, highlights the saved default and uses
the selected model for this session. Noninteractive runs need an explicit model. Network/authentication
failures and empty catalogs still stop launch. Configured native routing does not
force saved Tokamak model or compaction preferences. Explicit
`--model <id>`, `--model-selection`, or model presets select Tokamak model tiers.
Every routed Claude launch populates `/model` from Tokamak `/v1/models` instead
of Claude Code's built-in list; see [Claude Code](claude-code.md).
The server retains pooled credentials; the client receives only its Tokamak key.

`--native` uses the machine's Claude authentication and is outside Tokamak
metering. It conflicts with routed-model options. `--advanced-mode` reviews
per-run settings; `--agent-type` accepts the presets listed by the CLI.
Nonessential traffic and experimental betas are allowed by default; explicit
saved disable preferences remain authoritative. Enterprise managed policies
retain precedence. Routed Claude rejects an explicit client `--settings` because
it uses that option for a private overlay; use normal user/project settings. Conflicts fail before update, authentication or installation. Native mode preserves configuration files but clears inherited managed routing, auth and custom-header variables; see [attribution](attribution.md).

`--claude-version <version>` overrides the local Claude pin;
`TOKAMAK_CLAUDE_VERSION` is the environment equivalent. `--no-pin-claude` or
`TOKAMAK_SKIP_CLAUDE_PIN=1` skips enforcement. Normal launch may consult the server
version manifest and install/reconcile the client.

The manifest is read from a private copy under the config directory
(`cache/cli-manifest-<hash>.json`). A copy younger than 10 minutes is used with
no request. An older one, up to 7 days, is used at once and refreshed in the
background with `If-None-Match`, so a pin the server changes reaches the next
launch. With no copy, or one older than 7 days, the launch fetches the manifest
first with a 2 s deadline. If that fails it uses the old copy, and if there is
none it uses the built-in pin. Enforcement is unchanged: every launch compares
the installed Claude Code with the resolved pin and reinstalls on a mismatch
before starting it. `--no-install-skills` skips
Tokamak skill installation. Codex installs only a missing namespaced skill and
preserves existing global AGENTS.md and edited skills.

## Network before the agent starts

A launch reads Tokamak `GET /v1/models` once per process. The API-key check,
the native-routing check, the `--model` context-window fallback and the Codex
context window all use that one answer. The model list, the organization's
features (`/v1/me/org-features`), the identity read `GET /auth/me` (only for
an agent that exports telemetry and has no saved user id), for Claude Code
the version manifest (usually served from its copy on disk; see above), and
for an npm-installed client its `<client> --version` probe are all started on
background threads before the self-update check. Their real callers then
wait for those threads rather than sending requests of their own, so these
reads overlap instead of running one after another; a launch the update
check relaunches onto a new binary discards them. The install check and the
reviewed-version comparison share one `codex --version` run. The config file
is read once per launch; the identity cache re-reads the saved file before
writing to it. Against a mock that answers each request after 150 ms, a warm
`tokamak launch claude` with a stub `claude` took 0.18–0.20 s, against
0.55–0.89 s for the release before this change (5 runs each, Linux).

`TOKAMAK_LAUNCH_TIMING=1` prints how long each preparation phase took (config
load, self-update check, model list, org features, `/auth/me`, client install
and version probe, config and skill writes, child spawn) to stderr once the
client has started. Any other value except `0`/`false` is a file path the
report is appended to instead, which keeps it clear of a full-screen client.
The report holds phase names and durations only.

Every CLI request goes through one HTTP agent that keeps idle connections, so
requests to the same host reuse the connection. Each request has a 10 s connect
timeout and a 60 s limit on any single read or write. The launch probes also
keep their overall deadlines: 5 s for the model list, 5 s for `/auth/me`, 2.5 s
for org features and 2 s for the manifest. A failed or slow `/auth/me` only
turns client telemetry off for that launch; it never blocks it. The pre-launch self-update check (6 h cooldown) reads
its manifest with a 10 s deadline and each binary part with a 300 s one.
Its web origin comes from the configured endpoint, including a `TOKAMAK_BASE_URL` login: a loopback gateway asks
`http://localhost:3001`, not tokamak.sh. A self-hosted gateway on another host still resolves to the release host's band;
set `TOKAMAK_DISABLE_AUTO_UPDATE=1` there.

The model list is not cached on disk. A cached list would skip the API-key
check, and the org-features read, which is never cached because it decides
whether prompt text leaves the machine, would still cost a round trip.

## Tags and data capture

`--tag <tag>` labels every request and telemetry export of one launch, for every
agent: repeat it (`--tag exp-42 --tag team:robotics`) or give a comma list
(`--tag=exp-42,team:robotics`). Without `--tag`, `TOKAMAK_TAG` (comma list) applies,
then the saved `default_tags` (`tokamak config set-tag exp-42 team:robotics`,
`tokamak config clear-tag`, shown by `tokamak config show`). The first source that
is present wins; sources are not merged client side. The server adds the
organization's default capture tags to data capture records only (`token_usage`
keeps the request's own tags), and when the 16-tag cap is hit the request's tags
take priority over those defaults. `TOKAMAK_TAG` is read even under the
`TOKAMAK_API_KEY` + `TOKAMAK_BASE_URL` bypass, which skips the config file and so
its `default_tags`.

Tags are normalised exactly as the server does: split on commas, trimmed,
lower-cased, kept only when they match `^[a-z0-9][a-z0-9._:/@-]{0,63}$`,
de-duplicated, sorted, at most 16. Anything else is dropped with a warning on
stderr; a bad tag never fails a launch. The preflight matrix (Claude and `--check`)
prints `Tags: a, b`; other agents print the same line after the organization.
Tags are labels for Analytics, never authorization, routing or pricing.

When the organization has `data_capture` on (`GET /v1/me/org-features`, the same
fetch as prompt summaries), every routed launch prints a one-line notice on stderr
before it starts. `--no-capture` sends `X-Tokamak-Capture: off` (honoured only when
the organization allows member opt-out); `--capture=metadata` sends
`X-Tokamak-Capture: metadata`, which keeps the usage row and omits content.
`TOKAMAK_CAPTURE=off|metadata` is the environment fallback. A failed feature fetch
reads as off and never blocks the launch. See [attribution](attribution.md) for
the wire format per client.

`tokamak config claude` writes shell exports with the header line frozen at write
time, exactly like the launch id; `tokamak launch claude --tag …` is the supported
way to tag a run.

## Offline checks and desktop restore

`tokamak launch claude --model example/model --check` and equivalent checks for
other named clients inspect local configuration before network, update, install,
write or launch operations. They do not validate server availability, catalog
membership, installed versions, telemetry delivery or settlement; an offline
check does not resolve `--model` against the catalog. A local pin is reported
only when pinning is enabled. For `codex`, `codex-app` and `claude-desktop` the
check also prints the client version the launcher was reviewed against and the
oldest supported one (`src/launch/client_versions.rs`); it does not run the client.
The installed version is compared at launch instead: below the floor the launch
warns, newer than the review it prints a note, and it never blocks. The
`client-upstream-watch` workflow opens an issue when an upstream release moves
past a reviewed version.

`tokamak launch codex-app --restore` and
`tokamak launch claude-desktop --restore` restore prior configuration offline.
Quit/reopen the desktop app yourself to load a changed profile. The launcher does
not terminate active tasks. Restore refuses conflicting edits; see the client
specific recovery instructions before manually handling private backups.

## Usage and telemetry

[X-Client-Name attribution](attribution.md) identifies supported clients using
bounded labels. Unknown labels stay visible in total routed usage. Copilot's
inference label has no verified custom-header setting; its OTLP label is available.
Client exporters differ: do not assume that setting generic OTEL variables adds
telemetry support to a client without an exporter.

[Tool analytics and governance](../../tokamak-services/docs/reference/client-telemetry.md)
separates server-recorded requests, token/cost evidence and client-reported
logs/metrics/traces. The companion backend is required for standard OTLP JSON/protobuf ingestion. A launch alone is not usage.

Arguments after `--` belong to the client. Pool, issue and tracking flags are not supported
and are rejected before that separator. `--debug` enables diagnostic output. A rejected
API key may prompt inline re-authentication on an interactive terminal. `--model`
values resolve against the online catalog (exact id, short form or family prefix);
ambiguous matches require a picker or an explicit ID. Normal launch may self-update
with its existing cooldown.

Implementation: `src/launch/mod.rs`, client adapters, `src/claude/runtime.rs` and
`src/claude/settings.rs`. Maintenance skills live under the repository's
`.agents/skills/`; start with the [integration plan](launch-plan.md).

## Windows installation validation

npm installs extensionless Unix scripts beside `.cmd` shims. Tokamak selects a
Windows executable or batch shim, avoiding Win32 error 193. See the
[local installation/runtime matrix](windows-client-validation.md) for tested
versions and server/account prerequisites. Version/help success is not proof of
inference.

Desktop relaunch and restore preserve unrelated Codex settings and Claude desktop
preferences. Conflicting managed routing/credential settings still require
reconciliation; keep restore journals and backups private. Codex App resolves its
saved default against the available catalog, just like an explicit model. Existing
tasks may retain their own model ID; use the full catalog ID or start a new task.
