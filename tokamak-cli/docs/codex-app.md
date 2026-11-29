# Codex App through Tokamak

Plan: use the official custom Responses provider configuration, retain the real
Codex home and account files, provide a credential helper and reversible setup.

Reviewed version: `OpenAI.Codex` 26.1103.7773.0, pinned on 2026-11-10 without
re-reading its bundle (as was 26.1007.9446.0 on 2026-10-15). The last bundle review covered the Windows package
26.930.2377.0 and the 26.915 build installed here, whose bundled CLI (the process that reads
`config.toml`) is 0.155.0-alpha.9.2; the macOS 26.928 build bundles 0.159.2
(2026-10-02). The launch compares the installed package version
(`Get-AppxPackage`, or `CFBundleShortVersionString` of the `com.openai.codex`
bundle) with that review and warns only below 26.901, the oldest build
validated on Windows; it never blocks. Every key the launcher writes is accepted
by 0.155.0-alpha.9.2, 0.159.2 and 0.160.0, and the published configuration
schema equals the one at `rust-v0.160.0`.

Authenticate a saved account with `tokamak auth`, then run
`tokamak launch codex-app --model <catalog-id>`. On macOS the launcher opens the
`com.openai.codex` bundle, now named ChatGPT.app (the classic ChatGPT app is
`com.openai.chat`); on Windows it uses the installed `OpenAI.Codex` package
identity, displayed as ChatGPT. The Beta package `OpenAI.CodexBeta` is not
matched.
Set `TOKAMAK_CODEX_APP` to an absolute desktop executable path for a nonstandard
installation. New tasks in a running app pick up the provider and model on their
own; telemetry settings apply only after the app fully quits and reopens (the
exporter is built at start). A key rotation while the app runs therefore leaves
OTLP on the old key until the restart. Tokamak does not terminate active tasks.
No desktop restart was performed in tests.

The shared `CODEX_HOME/config.toml` (default `~/.codex/config.toml`) selects the
separate provider `tokamak-app`. This also changes the default for plain Codex CLI
and the Codex IDE extension until restored; their requests carry the app's
`X-Client-Name`, and the server relabels a request whose Codex User-Agent names
the other Codex client (`clientidentity.Reconcile`). Existing MCP, approvals, sessions, skills and `auth.json` remain.
The [official configuration schema](https://developers.openai.com/codex/config-schema.json)
supports custom provider command-backed authentication. The helper reads the saved
Tokamak key and checks the configured endpoint, band and SHA-256 key fingerprint.
It refuses a replacement key after key rotation or account changes, preventing
inference from silently switching accounts while OTLP still uses the old key.
Run the launcher again after those changes. The native provider may cache the
previous token for up to five minutes; this is not instant credential revocation.
It performs no network request or update. Environment-only accounts must first be
saved through authentication. Keep the installed Tokamak executable at its path.

The `tokamak-app` provider table carries the same bounded retries as the CLI
launch (`request_max_retries = 1`, `stream_max_retries = 2`,
`stream_idle_timeout_ms = 300000`), so a credit refusal costs three POSTs rather
than six. The CLI also turns off `features.unbounded_connection_retries`, but
that feature is global to Codex: setting it in the shared `config.toml` would
change every other provider the user runs too. The app therefore keeps Codex's
endless "Reconnecting... waiting for network" loop when the gateway refuses or
resets connections; quit the task or the app to stop it. Codex 0.160.0 still has
no per-provider control for that loop. From 0.158 the bundled CLI also waits
out a response's `Retry-After` before re-sending (see the CLI guide); the
0.155 line in the 26.915 build does not yet.

Desktop processes may not inherit terminal variables, so OTLP authentication is
stored in the private user TOML. The official exporter schema accepts string
headers, with no command-backed credential field; model-provider auth helpers
cannot be used for exporters. Treat the TOML and restore journal as credentials.
Reconfiguration keeps the original baseline backup and does not back up managed
settings. Successful restore removes the journal and matching backup.
Logs and metrics use distinct per-user endpoints and the trace exporter is `none`;
prompt text (`otel.log_user_prompt`) is exported only while the organization's
Insights prompt-summaries switch is on. `otel.log_agent_responses` and
`otel.log_guardian_assessments` (Codex 0.158+, final answers and reviewer text)
are owned and pinned to `false`; the 0.155 line ignores them.
The startup process clears inherited OTLP endpoint/header/protocol and exporter
overrides, which otherwise could supersede the private TOML. That reaches only a
direct `TOKAMAK_CODEX_APP` launch: a Start-menu (`shell:AppsFolder`) or
`open -b` activation does not pass the launcher's environment, so a persisted
user-level `OTEL_EXPORTER_OTLP_*HEADERS` variable still extends the TOML
headers there. It cannot change the environment of an already running app or a
separately started OS service.
These exporters require the companion server telemetry ingestion implementation;
older servers reject unsupported signals. Server inference metering is separate.

Run `tokamak launch codex-app --restore` to undo the managed settings. Relaunch
and restore accept TOML formatting changes and preserve unrelated preferences,
MCP entries and permissions. Conflicts in the model, selected provider, Tokamak
provider definition or managed telemetry fields stop the launch and offer an
interactive reconcile instead of an error:

```
⚠ Codex settings changed since launch; restore or reconcile those edits before reconfiguring
? Rebuild the Tokamak Codex settings and launch?
  › Yes — restore your saved baseline, reapply Tokamak, then launch
    No — leave every file untouched and exit
```

Accepting gives the managed values back to their recorded baseline (journal
`original`, else `config.toml.tokamak-backup`, else by stripping only the values
Tokamak owns), configures again so the fresh journal records a true original, and
launches. Other providers, MCP entries, approval policy and every other setting
survive; declining exits having written nothing. `--restore` offers the same
prompt when drift blocks it. Non-interactive sessions keep a hard, actionable
error; set `TOKAMAK_AUTO_RECONCILE=1` to authorize the repair unattended. With no
unrelated edits, restore retains the exact original TOML.
This operation works offline without requiring the previous API account. Missing
or malformed journals cannot be replaced by treating managed settings as the
original. Unknown backup edits are preserved for manual reconciliation. Restore
can be retried if settings were restored but cleanup was interrupted: the journal
records the exact restored content before writing it. Missing or replaced files
are not accepted merely because they contain no managed keys; recovery files are
retained until the original or recorded restored content is present.

A custom `CODEX_HOME` with bundle/Start-menu launch is not desktop-verified: those
launch mechanisms may not inherit it. Use the default home, or launch a fully
closed desktop process directly through `TOKAMAK_CODEX_APP` so it inherits the
configured environment; actual desktop behavior remains a live validation item.

Local tests verify TOML parsing, comments/settings preservation, provider/auth
shape, signal paths, startup construction and exact restore. No live API, app UI
or OTLP ingestion was tested. Cloud tasks and account-hosted features are governed
by the app's own account capabilities; local custom-provider support does not
establish that every hosted feature can use a third-party model. New local tasks
use the configured defaults; existing tasks, explicit model selections and
higher-precedence native configuration retain their own routing behavior.

Both an explicit model and the saved default resolve against the available catalog.
A known catalog rejects unknown models before writing desktop settings; when the
catalog is unreachable, the existing warning-and-launch behavior remains.
Use the full returned ID, such as `openai/example-model`, not a native vendor alias.
Existing tasks are not rewritten: select the catalog ID in the task or start a
new task after fully reopening the app.

The app's picker lists Codex's built-in OpenAI models, not Tokamak's catalog.
Because the provider authenticates through a command, Codex asks
`GET /v1/models?client_version=…` for its own `{"models":[…]}` catalog format;
Tokamak's OpenAI-shaped list does not parse (Codex logs `failed to decode
models response`), so the picker falls back to its built-in list. Picking one
sends that bare id (for example `gpt-6-astra`), which Tokamak serves as the
catalog's one model carrying it under a vendor namespace (`openai/gpt-6-astra`;
see [bare model ids](../../tokamak-services/docs/reference/models.md#bare-model-ids)).
A built-in the catalog does not carry still answers 404 `model not found`. The
picker never offers Tokamak's other models (Claude and the rest): choose those
with `tokamak launch codex-app --model`. A pick is written into the owned
`model` key, which the next launch reports as drift. A `model_catalog_json`
would replace the list, but every entry must embed Codex's full base
instructions, so the launcher does not write one.

The launch also sets the background roles and window Codex otherwise takes from
its built-in list: `memories.extract_model` and `memories.consolidation_model`
use the launch model, and `model_context_window` /
`model_auto_compact_token_limit` come from the catalog's context length, as in the
CLI launch (left unset when the catalog has none, so a previous model's window
never carries over). All four are owned and returned to the baseline on restore.
The Guardian auto-review mode picks `codex-auto-review` from Codex's built-in
list and has no setting to change it.

In the app's WSL mode the Linux CLI reads the same `config.toml` but cannot run
the Windows `tokamak.exe` credential helper, so every turn fails; use the
Windows agent mode with Tokamak (not live-verified).

A config reset to only Tokamak-owned values has no live user preferences to retain;
restore recovers the full recorded baseline in that case.
