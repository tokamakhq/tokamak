# Launcher attribution contract

Plan: attach a bounded `X-Client-Name` through each client's documented custom
header configuration, keep authentication and scope unchanged, and verify config
fixtures. Use the same label for optional OTLP exports. Never infer humans or
financial usage from client telemetry. Labels remain caller-declared. Existing non-authentication headers and client capabilities are preserved; case variants of an existing attribution header are replaced rather than duplicated.

Claude Code, Codex CLI/App, Cowork, OpenCode, DeepSeek Harness, Droid,
Oh My Pi and Jan Agent (`JAN_CUSTOM_HEADERS`) have supported header configuration. Copilot's documented
custom-provider environment surface does not establish an inference-header
setting; its OTLP exports are labelled, while unattributed inference remains
visible as unknown. Metered totals still include those requests.

Each launch also sends a per-process `X-Tokamak-Launch-Id`. Launchers write
agent configuration files only when their content changes, so a relaunch with
the same inputs does not wake an agent's file watcher. Oh My Pi resolves a
header value that names a set environment variable, so its registry holds the
fixed reference `_TOKAMAK_LAUNCH_ID` and the launcher puts the id in the child's
environment; the registry is then byte-identical across launches. A native
`omp` start sends the bare name, which the server does not admit as a launch id
(it must start with a letter or digit), so those requests carry no launch id
instead of the previous launch's. Codex App (no environment path), Cowork,
Droid (whose `extraHeaders` are not documented to expand variables) and Pi
(whose `$VAR` header templates fail when the variable is unset) keep the
literal id, so their files still change on every launch. DeepSeek Harness
gets a `--patch` overlay in a new temporary directory per launch, so a native
`dsh` start sends no launch id.

## Tags and capture opt-out

The same shared builders (`src/launch/telemetry.rs`) carry the launch's labels, so
every client that gets `X-Client-Name` and `X-Tokamak-Launch-Id` also gets:

| Where | Format |
|---|---|
| Inference headers (Claude `ANTHROPIC_CUSTOM_HEADERS`, Jan `JAN_CUSTOM_HEADERS`, Codex CLI/App `http_headers`, Cowork `inferenceCustomHeaders`, Droid `extraHeaders`, OpenCode/Pi/OMP/DeepSeek Harness provider headers) | `X-Tokamak-Tag: a,b` and `X-Tokamak-Capture: off\|metadata` |
| OTLP header env (`OTEL_EXPORTER_OTLP_HEADERS`) | `X-Tokamak-Tag=a%2Cb` (the list's commas percent-encoded, as the SDKs URL-decode values), `X-Tokamak-Capture=off` |
| OTLP header maps (Cowork `otlpHeaders`, Codex App `otel.*.headers`) | `X-Tokamak-Tag: a,b` |
| `OTEL_RESOURCE_ATTRIBUTES` | `tokamak.tags=a;b` after `tokamak.launch.id` |
| Cowork `otlpResourceAttributes` | `tokamak.tags=a;b` (Claude Desktop omits any OTLP header whose value contains a comma, so a multi-tag header never reaches Cowork telemetry; the user's own entries are kept) |

The tag header is sent only with at least one tag, the capture header only when
`--no-capture`, `--capture` or `TOKAMAK_CAPTURE` chose a mode. Tags come from
`--tag`, else `TOKAMAK_TAG`, else config `default_tags`, normalised client side to the
server's rule (lower-case `^[a-z0-9][a-z0-9._:/@-]{0,63}$`, sorted, unique, at most
16) and resolved once per process like the launch id. Both header names are
Tokamak-owned: a case variant or a value an earlier launch wrote into a client file
is replaced or removed, never duplicated. `tokamak orchestrate` merges the tags
next to `X-Tokamak-Run-Id` and keeps a profile's own `X-Tokamak-Tag` when the run
has none. DeepSeek Harness forwards its provider headers (checked against
0.2.2-rc.1); whether OpenCode, Pi and Oh My Pi do is unverified; where the
client exports OTLP, its tags also reach the server on the resource attribute
and exporter headers.

References: [Claude environment](https://code.claude.com/docs/en/env-vars),
[Droid BYOK](https://docs.factory.ai/model-independence/byok),
[Harness provider contract](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/llm/llm-pi-ai/README.md),
and the client source references in the per-tool launch documents. The shared
[analytics plan](../../tokamak-services/docs/plans/tool-usage-governance.md)
explains denominators, evidence quality, retention and governance boundaries.

Claude routed sessions use a private temporary `--settings` overlay for managed
routing, telemetry and model settings. Global/project settings remain available
and are never rewritten by launch. Conflicting explicit `--settings` is rejected before update, authentication or installation;
put extra settings in the normal user/project configuration. Native mode keeps
the client's configuration files; it clears inherited Tokamak-managed routing, authentication and `ANTHROPIC_CUSTOM_HEADERS` environment variables, including user-supplied values under those names. The overlay and other per-run files are removed on
normal exit or spawn failure; abrupt process termination can require OS temp
cleanup. Client permissions and managed enterprise policies retain their precedence.

Local validation covers all twelve launcher names through offline `--check`,
supported custom-header formats, model-level routing override cleanup, private
settings lifetime and native-mode preservation. Rust tests, strict clippy and the offline launch suite pass. The broader
Git Bash command run passed eight suites; installer and orchestration suites
failed on Windows and are not counted as passing. No native client inference was executed.

The [official settings precedence guide](https://code.claude.com/docs/en/settings#settings-precedence)
documents command-line settings above user/project settings and below managed
policy. The launcher supplies only managed routing keys and does not disable
normal settings sources. A literal standalone `--settings` token in a prompt is
ambiguous with the reserved client option; use stdin for such prompt text.
