---
name: tokamak-tool-integration
description: Add or upgrade a coding-client launcher in Tokamak, including configuration compatibility, version changes, attribution, docs and offline validation.
---

# Maintain Tokamak client integrations

Start at root AGENTS.md and `tokamak-cli/docs/launch-command.md`. Locate the
client adapter in `tokamak-cli/src/launch/`, installer catalog in `adapter.rs`,
CLI parser/help, and per-client guide. Claude also uses `src/claude/`; inspect
`version.rs` and release manifest wiring when changing its pin.

Before implementation, record a short client-specific plan: supported version or
reviewed upstream revision, native executable/install method, wire API, provider
schema, model roles, auth transport, configuration precedence, persistence and
restore, exporter support, and local validation. Read current official client
source/schema and version notes. Check the native loader acceptance rules too:
profile IDs, filenames, selection metadata and bootstrap-pointer precedence
must produce a configuration the installed client actually loads. Integration examples are references; use
Tokamak provider names and its authenticated endpoint. Never invent an exporter
or copy a vendor alias to make setup appear supported.

Prefer per-invocation overlays. Preserve real client homes, sessions, MCP,
plugins, permissions and user instructions. Trace all auxiliary model roles and
model-level routing overrides. Clear conflicting inherited auth/routing only
within the child. Use the client's documented environment-key syntax, not one
copied from another client. Credentials do not belong in argv, logs or
repository examples. Create private temporary files only after installation can
succeed; remove on normal exit/spawn failure and document abrupt-termination
limits. Persistent desktop config requires edit detection, a recoverable restore
journal and private backups. Bind persistent provider helpers to endpoint, band
and saved-key fingerprint rather than relying on desktop environment; do not
allow key rotation or account switches to silently diverge from exporter
credentials. Never adopt already-managed settings as a new baseline when a
journal is missing; validate the journal shape, preserve unknown edits and make
restore cleanup retryable. Cache a resolved telemetry identity only if both
saved key and endpoint still match those used to resolve it, including after
partial environment overrides.

Verify X-Client-Name transport in the client's primary contract. Normalize the
same label server-side; unknown attribution remains in totals. Preserve
unrelated headers and replace attribution keys case-insensitively; use the
shared header builders. Test merged configurations as well as fresh ones. If no
header or exporter exists, document the coverage gap. Client telemetry must not
create usage or charges. Feature availability depends on model/provider and
client; local fixture success is not live certification of hosted features.

Use fixtures for precedence, model roles, native mode, malformed config, secret
placement, lifetime, restore/retry and identity changes. Run cargo fmt --check,
cargo test, and strict clippy for changed Rust. Offline --check must perform no
network, update, install, settings write or client execution. On Windows,
isolate both HOME and USERPROFILE and use Git Bash explicitly for shell suites;
count actual tests, not skipped suite summaries. Follow the user's live-test
constraints.

Update help, launch catalog, the tool registry (`BUILTIN_TOOLS` in
`src/launch/mod.rs`, `SUPPORTED` in `src/launch/external.rs`), per-client guide,
launch-command.md, CLI README, both CLI skill references, public coding-agent
pages with their `meta.json` and the sidebar icons in `tokamak-docs/app/layout.tsx`,
BYOC docs and attribution guidance. Preserve root architecture/product boundaries. When PR work is
authorized, use the existing review workflow, address actionable findings and
CI, and record unresolved external validation honestly. Do not infer
authorization to merge or deploy from a launcher change.

For Windows installation/runtime work, read
[the machine validation procedure](../../../tokamak-cli/docs/windows-client-validation.md).
Test native loader behavior and a second launch after client-written settings
normalization. Test a changed endpoint/key using dummy credentials and controlled
servers before live keys; a reused daemon may ignore a new temporary overlay.
Do not equate a zero process exit code with API success. Preserve native subcommand
dispatch before injecting model flags, and account for desktop package identities
whose display labels change. Accept formatting-only rewrites of managed JSON
without accepting changed values or resetting restore history.

## Reviewed versions and upgrades

Claude Code is pinned and reconciled. Codex CLI is installed at its
`reviewed` version when missing (`CODEX_CLI_PINNED_VERSION`), so bumping
`reviewed` also moves fresh installs; existing installs are left alone. Pi,
OpenCode, Droid, DeepSeek Harness and Copilot install the exact `version` in
`src/launch/adapter.rs` the same way (never npm `latest`). For
Codex CLI, the Codex app and Claude Desktop
(Cowork), `src/launch/client_versions.rs` records the release each launcher was
reviewed against and the oldest it supports; launches warn below the floor and
never block, and `--check` prints the review without running the client. The
weekly `client-upstream-watch` workflow (`scripts/client-upstream-watch.py`)
reads those literals and keeps one issue open while an upstream release, or
Codex's published config schema, has moved past the review. To clear it, run
the checklist below against the new release, then bump `reviewed` (and `floor`
only when a setting the launcher writes needs a newer client).

- Codex (CLI and the app's bundled CLI): diff `model-provider-info/src/lib.rs`,
  `codex-client/src/retry.rs`, `core/src/responses_retry.rs`,
  `codex-api/src/api_bridge.rs`, `protocol/src/error.rs`, `features/src/lib.rs`
  (`unbounded_connection_retries`, `daemon_auto_start`,
  `api_key_model_discovery`), `tui/src/daemon_startup.rs`, the OTel fields in
  `config/src/types.rs`, `config/src/shell_environment_policy.rs` and
  `config/src/merge.rs`, `otel/src/events/*` and `otel/src/metrics/names.rs`,
  `models-manager/models.json` and `model_info.rs`, and
  `login/src/auth/default_client.rs` (originator / User-Agent). Load the
  launcher's settings with the real binary in a temporary `CODEX_HOME`
  (`codex mcp list`, `codex sandbox -- <env dump>`). Re-measure the retry table
  in `docs/codex-cli.md` on a mock. The app bundles its own CLI: read it from the
  package (`app/resources/codex.exe`, copied out; `WindowsApps` refuses
  in-place execution) or the macOS `codex-package.json`, and check the
  Electron main bundle for new `-c` overrides, originator and `clientInfo`.
- Claude Desktop: minified names change every build, so search the bundle for
  stable strings — `[managedConfig] Failed to read config library meta`,
  `="deploymentMode",`, `/v1/models?limit=1000`, `flatKey:"<profile key>"`,
  `no inference bearer; exporting without it` — and the AppxManifest's
  `ExcludedDirectory` for `Claude-3p`. Check every key `cowork::profile` writes
  or strips against its `flatKey` entry, new credential sources, and the version
  of Claude Code the build bundles.
- Server side: compare event and metric names with `clienttelemetry/adapters.go`
  and User-Agent products with `clientidentity` (aliases and `clientExpr`
  together); use real wire shapes in fixtures, never invented ones.

On every Droid upgrade, compare native help's subcommands with `native_command`
in `src/launch/droid.rs`, update its dispatch fixtures, and verify interactive
prompts and `exec` still receive the selected model. A positional argument can
be a prompt, so do not assume every unknown first argument is a subcommand.
