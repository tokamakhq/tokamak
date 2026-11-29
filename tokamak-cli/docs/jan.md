# Jan Agent through Tokamak

Plan: start Jan's coding agent (`tokamak launch jan-agent`; the binary is `jan`,
[janhq/jan](https://github.com/janhq/jan)) on its built-in `tokamak` provider,
with this CLI's key, band and attribution headers supplied at run time. Nothing
is written to Jan's files, so there is nothing to restore.

When no Jan Agent is found, the launcher installs it with the official
[Jan Agent](https://www.jan.ai/docs/agent/quickstart) installer (the latest
agent-nightly build) and looks again. It skips that, and prints the command,
on Windows when the Jan desktop app is in `%LOCALAPPDATA%\Programs\Jan`, the
installer's default folder. To install by hand:

- macOS / Linux: `curl -fsSL https://delta.jan.ai/jan-cli/install-jan-agent.sh | bash`
  (installs to `~/.local/bin`)
- Windows: `irm https://delta.jan.ai/jan-cli/install-jan-agent.ps1 | iex`
  (installs to `%LOCALAPPDATA%\Programs\Jan`)

The launch name is `jan-agent`, not `jan`: the Jan desktop app is also Jan, and
it puts a `jan` CLI of its own (`serve`, `launch`, `threads`, `models`) on PATH.

The installers add themselves to PATH only on request, so the launcher looks for
`jan` in every absolute PATH directory (empty and relative entries are
skipped), then in `$JAN_INSTALL_DIR`, `%LOCALAPPDATA%\Programs\Jan` and
`~/.local/bin`. Only the native binary counts; Jan Agent ships no `.cmd` or npm
shim. A candidate must answer `jan --version` with `jan <version>` and have
`jan cli agent`; the desktop app's `jan` prints the same version line but has
no `cli`, so it is skipped with a warning. Only a file spelled exactly
`jan`/`jan.exe` is run: on Windows the desktop app's own `Jan.exe` also lives
in `%LOCALAPPDATA%\Programs\Jan`, the installer's default, and running it opens
the app.

With the desktop app in that folder, installing Jan Agent there replaces the
app's `Jan.exe` (the names differ only in case). The launcher's install hint
then names another folder instead (`$env:JAN_INSTALL_DIR`), to add to PATH.

## Usage

```bash
tokamak launch jan-agent                                   # the TUI, saved default model
tokamak launch jan-agent --model <catalog-id>              # the TUI on a chosen model
tokamak launch jan-agent "fix the build"                   # the TUI with a first task
tokamak launch jan-agent -- --safe --plan                  # native TUI flags after --
tokamak launch jan-agent -- cli agent run "fix the build"  # a headless run
tokamak launch jan-agent -- cli agent run --project ../svc --output-format stream-json "task"
```

Only agent sessions are started: the TUI and `cli agent run|step`. Other native
subcommands (`login`, `auth`, `config`, `usage`, `update`, `plugin`, `mcp`,
`cli threads|models|mcp`, `cli agent rpc|status|schema`) are refused before any
side effect — run them with `jan` directly. `--model`, `--provider`, `--api-key`
and `--base-url` are set by the launcher and refused in passthrough. A
top-level `--project` before `cli agent run` is refused, because Jan ignores it
there: put it after `run`.

## What the child gets

| Setting | Value |
|---|---|
| argv | `--provider tokamak --model tokamak/<catalog-id>`, first for the TUI, right after `run`/`step` for a headless run. The `tokamak/` prefix is always added (Jan strips exactly one provider prefix), so `tokamak/auto` is sent as `tokamak/tokamak/auto`. |
| `TOKAMAK_API_KEY` | This CLI's key. Jan reads it as `<PROVIDER>_API_KEY` for the named provider and keeps it for the whole session. Jan's shell tool never inherits secret-named variables. |
| `JAN_BASE_URL` | `<endpoint>/v1` of this band. |
| `JAN_CUSTOM_HEADERS` | `X-Client-Name: jan-agent` and `X-Tokamak-Launch-Id: <id>`, plus `X-Tokamak-Tag` / `X-Tokamak-Capture` when the launch carries them; any other lines you exported are kept, the owned ones replaced in any case. |
| Unset | `JAN_API_KEY` (it would beat `TOKAMAK_API_KEY`), `TOKAMAK_BASE_URL` (this CLI's form has no `/v1`), `TOKAMAK_WEB_URL`, and every telemetry variable the launcher owns. |
| Telemetry | With a resolved identity: `JAN_AGENT_ENABLE_TELEMETRY=1`, OTLP/HTTP protobuf to `<endpoint>/v1/telemetry/users/<id>` with the `x-api-key`, client and launch-id headers, `tokamak.launch.id` resource attribute, logs every 15 s, metrics (delta) every 30 s when the build reports `otlp-delta`, traces off, `OTEL_SERVICE_NAME=jan-agent`. Prompt text (`OTEL_LOG_USER_PROMPTS=1`) only when the organization turned prompt summaries on. Without an identity, `JAN_AGENT_ENABLE_TELEMETRY=0`. |

Jan keeps a provider configured this way **session-scoped**: its model list and
prices stay in memory, it is never written to `~/.jan/config.toml`,
`model_catalog.json` or the project `agent.toml`, and changes to the Tokamak
sign-in (`/login`, `/logout tokamak`, the `/settings` tokamak row) are refused
inside the session. Other providers work normally.

## The capability probe

Before spawning, the launcher runs `jan cli agent status --project <dir>
--provider tokamak` with the child's inference environment (update check and
telemetry off). The launch goes ahead only when the report:

- lists `provider-overrides`, `session-overrides`, `custom-headers` and
  `session-scoped-providers` in `capabilities` — for an older build the
  launcher runs `jan update` once and probes again; a build still refused
  gets "update Jan with `jan update`" (exit 2);
- resolves `tokamak` to this band with `base_url_source` `env` or `flag` — a
  project `[provider]` override for tokamak is refused (exit 2);
- shows a key and both attribution header names.

A build whose `jan cli agent status` rejects the probe's arguments (clap's
`error: …` line, shown as is) gets the same single `jan update`, then is told
to `jan update` (exit 2). So do a missing `tokamak` provider, key or header
name. A project override and unreadable output are refused without one.

Metrics are exported only when the report also lists `otlp-delta` (delta
points that each carry `session.id`); otherwise the launch exports logs only.
The raw status JSON is never printed.

## Insights

Requests carry `User-Agent: Jan-Agent/<ver>`, `X-Session-Id: <session>` and
the two attribution headers, so usage rows are labelled `jan-agent` and join
the OTLP session at the `session` or `launch` tier. One credential serves both
inference and telemetry, so the `window` fallback links too.

## Known limits

- A model role that names another provider (`smol_model`, a subagent
  definition's `model`) or a `/model` switch to another provider leaves
  Tokamak for those calls; telemetry still reports them.
- The TUI's `/new` keeps Jan's process-wide session id, so several
  conversations share one Tokamak session and one `tokamak/auto` routing
  memory.
- A launched thread saves `tokamak/<id>`. A later native `jan -c` resumes it on
  your native `tokamak` entry and key; on a home with none, pass `--model`.
- Until Jan's MCP credential scrub ships, stdio MCP servers inherit the
  launch environment, including the key in `OTEL_EXPORTER_OTLP_HEADERS`. The
  same OS user can already read that key in `~/.tokamak/config.json`.
- `jan cli agent rpc` (the ADK runtime) is not started by the launcher: RPC
  hosts pick their own model per session and set their own environment.
