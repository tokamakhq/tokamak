# Windows client installation and launch validation

Plan recorded 2026-09-08 before implementation. Reproduce npm shim selection on
this Windows host, fix the shared resolver without shell-building client
arguments, and test the extensionless/PowerShell/batch shim layout. Preserve
existing sessions, credentials and persistent configuration; use an empty test
workspace and scoped client-state overrides for disposable runs.

| Client | Install/runtime plan | Routed validation |
|---|---|---|
| Claude Code | Existing native install, normal Tokamak version reconciliation | Messages startup; model compatibility reported separately |
| Codex CLI | Existing official npm installation | Responses startup and passthrough arguments |
| OpenCode | Existing official npm installation | Chat Completions startup and local fixture request |
| DeepSeek Harness | Tokamak installs official `@deepseek-ai/dsh` | Start loopback web UI using temporary provider settings |
| Codex App | Installed desktop executable | Reversible provider configuration and startup; preserve active tasks |
| Copilot CLI | Existing GitHub runtime, official installer if absent | Responses startup and custom-provider compatibility |
| Droid | Tokamak installs official `droid` | Custom-model startup and local fixture request |
| Oh My Pi | Official Windows installer | Responses startup and provider registry |
| Jan Agent | Official `install-jan-agent.ps1` (without `-AddToPath`; the launcher looks in `%LOCALAPPDATA%\Programs\Jan`) | Capability probe, TUI and `cli agent run` startup; Jan's `config.toml` resolves through the Known Folder profile and ignores `USERPROFILE`, so back it up before a real run and use a fake `jan` in tests |
| Pi | Existing official npm installation | Responses startup and provider registry |
| Claude Cowork | Installed desktop executable | Discovery configuration and catalog reachability; preserve active tasks |

Use authenticated Tokamak `/v1/models` for available model IDs. Never substitute
an arbitrary provider alias or claim real inference support from `--version` or
`--help`. Record executable versions, actual commands, process outcomes and
external blockers. Server inference metering remains authoritative; client OTLP
is nonbilling activity. Run Rust formatting, full tests, strict Clippy and a
machine-level launch pass before installing the repaired Tokamak binary.

## Observed results (Windows, 2026-09-08)

The machine-level pass used disposable client homes/workspaces and the running
local gateway. Existing personal sessions and account logins were preserved.
Missing packages were installed through their official npm packages or Windows
releases. Newly added PATH entries require reopening an existing terminal.

| Client/version | Installation and startup | Inference result |
|---|---|---|
| Claude Code 2.1.263 | Native version command passes with an explicit catalog model | Default launch correctly refuses: local server has not enabled native Claude routing. No eligible Messages route available. |
| Codex CLI 0.153.4 | Version/help pass after the Windows shim fix | Reaches Tokamak Responses; local pricing guard returns 422 for missing output bound. |
| OpenCode 1.15.13 | Version/help pass | Reaches Tokamak; 402 reservation exceeds local fixture credit. Native exit status was 0 despite API failure. |
| DeepSeek Harness 0.1.2-rc.1 | Installed; web help and authenticated loopback UI pass (HTTP 200 HTML after token-to-cookie redirect) | UI startup verified; inference not exercised. Web-profile flags differ from launcher flags: use web help, not `dsh web --version`. |
| Codex App / OpenAI.Codex 26.901.6511.0 | Reversible test configuration and Windows package activation pass; installed display name is ChatGPT | Active app was not restarted; no desktop inference claim. |
| Copilot CLI 1.0.83 | Installed standalone package; version/help pass through existing VS Code wrapper | Reaches Tokamak Responses; 422 output-bound refusal. Native exit status was 0 despite API failure. |
| Droid 0.213.0 | Installed; repeated version and exec-help pass after dispatch/settings fixes | Native exec reaches Factory's missing-account-credentials gate; no inference claim. |
| Oh My Pi 18.1.14 | Official Windows binary installed; version/help pass | Reaches Tokamak; 402 reservation refusal. |
| Pi 0.65.2 | Existing install; version passes | Reaches Tokamak; 402 reservation refusal. |
| Claude Desktop / Cowork 1.46388.4 | Profile refresh and activation pass, including native JSON reformatting | Authenticated `/v1/models` contains no eligible Claude models. No Cowork inference claim. |

## Version recheck (Windows, 2026-10-02)

Source and offline-binary checks only: no launch, no desktop restart, no
inference. Installed here: Codex CLI 0.159.2 (npm `latest` 0.160.0),
`OpenAI.Codex` 26.915.4065.0 bundling codex-cli 0.155.0-alpha.9.2 (Store
26.928.4866.0, update feed 26.930.2377.0), Claude Desktop 2.9939.4 (latest
2.19675.0). Details: review record.

| Client/version | Check | Result |
|---|---|---|
| Codex CLI 0.159.2 and the app's bundled 0.155.0-alpha.9.2 (copied out of the package; `WindowsApps` refuses in-place execution) | A `config.toml` with every key the Codex app launcher writes, then `codex mcp list` / `features list` with the launch's `-c` overrides, in a temporary `CODEX_HOME` | Both load; each `shell_environment_policy` shape loads, alone and over a user policy of the same shape. |
| Same two binaries | `codex sandbox -- cmd /c set` with `TOKAMAK_API_KEY` and `OTEL_EXPORTER_OTLP_HEADERS` set | Without the policy both reach the tool; with the launch's exclusion neither does. |
| Claude Desktop 2.9939.4 / 2.19675.0 | Bundle source of the 3P profile loader, `_meta.json`, discovery and OTLP keys | Unchanged from 1.46388.4 for every key Tokamak writes; `deploymentMode` is read only from `Claude-3p` (see the Cowork guide). |

The local catalog contains `openai/usagestub-mini` and `openai/usagestub-error`.
The fixture implements Chat Completions only, uses deliberately high test prices
($1/1K input and $2/1K output tokens), and declares no output cap. The wallet had
about $9.95 test credit when checked: a 402 here means insufficient reservation
headroom, not an empty wallet. A 422 is the raw-forwarding pricing guard refusing
an unbounded request. No money, catalog prices, authorization rules or raw-body
forwarding safeguards were changed to make these checks pass. These results do
not establish hosted-model features or successful settlement for all clients.

## Fixes and regression coverage

- Resolve Windows native/batch executables instead of npm's extensionless Unix
  scripts. Exercise a real batch shim in a path with spaces and preserve its
  exit code and native argument boundaries.
- Locate Codex desktop by installed package identity as well as its old label.
- Preserve Droid subcommand dispatch, use its current display-name-derived model
  ID, recognize its normalized managed entry, and restore the environment-key
  reference after ordinary exit or spawn failure. Do not overwrite unrelated
  model credentials or concurrent credential changes.
- Treat equivalent Cowork JSON formatting as unchanged during setup/restore;
  still reject changed values and preserve the original restore baseline.

## Repeatable maintenance pass

Use the [integration maintenance skill](../../.agents/skills/tokamak-tool-integration/SKILL.md).
Record versions and verify the actual native loader, then test fresh launch,
repeat launch, endpoint/key change and normal cleanup. Use non-secret dummy
credentials with controlled endpoints while testing uncertain provider routing;
only introduce a scoped server test key after the destination is established.
Inspect errors and server evidence as well as exit codes. Some clients return
zero after a failed API request. Match daemon lifetime to credential/configuration
lifetime before declaring a temporary overlay compatible. Stop only processes
created by the test. Check both CLI flags and desktop activation; launching an
already running app does not demonstrate that it loaded the test configuration.

Validation for this change: 274 Rust unit tests and 10 process tests passed on
Windows; formatting, strict Clippy, changed-document relative paths, skill metadata
and git diff whitespace checks passed. Full hosted-provider feature tests remain
pending for the reasons above.
