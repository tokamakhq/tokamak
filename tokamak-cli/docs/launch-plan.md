# Agent integration plan

Prepared 2026-09-08 before implementation, against `62281f5e` (main).
Each row is a separate implementation PR, in dependency order. PRs are stacked
to keep shared launcher changes reviewable. All generated provider names and
configuration use Tokamak; the reference integration is not a runtime dependency.

| Integration | Plan | Local acceptance checks |
| --- | --- | --- |
| Claude Code | Keep Anthropic Messages routing and server-side pool selection; stop suppressing supported client features by default; isolate conflicting auth/telemetry variables; make launch inspection offline. Explicit opt-outs are saved with `tokamak config set claude_disable_nonessential_traffic true` and survive re-authentication. | Native/catalog/pool plans, explicit opt-outs (setter persistence, lock, missing/unreadable config, fresh and cached re-auth carry-over, environment logins), telemetry paths, argument boundaries. |
| OpenCode | Replace destructive project config writes with inline provider configuration, using the selected Tokamak model for primary and small-model work. Preserve project plugins, MCP and permissions. | JSON schema shape, credential indirection, no project writes, model selection. |
| Codex CLI | Preserve the real home and Codex sessions/skills; select a named Tokamak provider with per-run overrides; use Responses and distinct OTLP signal paths without credentials in argv/config. Bound request and stream retries and turn off the unbounded reconnect loop per launch. | Provider and telemetry serialization, retry keys, no home replacement, passthrough, resume. |
| Copilot CLI | Configure custom provider base URL, API key, Responses wire format and model through its documented environment variables. | Exact env/argv, install descriptor, preflight. |
| DeepSeek Harness | Load a Tokamak patch overlay last; select a custom provider and model without replacing the Harness home, profiles, sessions or credentials. | YAML parsing, patch precedence, conflicting patch rejection, credential indirection. |
| Droid | Add/update a Tokamak custom model in the supported Factory settings schema and launch that model; preserve existing settings. | Custom-model selection, idempotent merge, credential indirection and malformed-config preservation. |
| Oh My Pi | Register a Tokamak provider through OMP's own configuration schema and select it for launch, retaining plugins and sessions. Skip the startup update check and local/keyless provider probes through the temporary overlay only. | Provider/model schema, OMP-specific paths, merge preservation, overlay denylist and argument routing. |
| Jan Agent | Name Jan's built-in `tokamak` provider and give it the key, band and attribution headers through Jan's run-time overrides (`TOKAMAK_API_KEY`, `JAN_BASE_URL`, `JAN_CUSTOM_HEADERS`); Jan keeps it session-scoped, so nothing under `~/.jan` changes. Launch only when `jan cli agent status` reports the overrides and resolves the provider to this band. | Argument classification (TUI vs `cli agent run`/`step`, refused native subcommands and owned flags), probe decisions, environment disjointness, no credentials in argv. |
| Codex App | Configure a persistent, separately named Tokamak app profile; preserve existing settings and provide restore; use supported platform startup. | Profile/restore round trip, credentials, platform command construction; no actual desktop restart in this review. |

## Claude Cowork investigation (separate PR)

Verify official managed third-party inference support, supported desktop platforms,
authentication, model selection, telemetry and product limitations. If the current
documented gateway contract can use Tokamak's Messages endpoint, follow with a
separate implementation PR. Do not infer support merely from Claude Code env vars.

## Metering and feature boundary

All model inference must use the configured Tokamak server and caller API key.
The gateway authenticates the key; core's Messages, Chat Completions and Responses
handlers record request usage through the existing usage/settlement domain. The
launcher must not create a second billable usage stream or write financial tables.
OTLP client activity is supplemental to server usage; setting OTEL environment
variables does not establish that a client implements an exporter. Record only
verified exporter support. Never claim local tool/MCP calls are metered inference.

Model context size, tools, reasoning, images and upstream-hosted web search depend
on the selected model/provider. Preserve client permissions and extensions. Do not
add server-side tool execution or vendor-specific web-search shims to the router.

## Validation scope

User-authorized scope: local checks only, no Docker setup or running services.
Run Rust formatting and full tests, plus meaningful isolated config/process tests.
Use synthetic keys in fixtures. Do not run real inference or change the current
user's agent settings during tests. Runtime schemas are checked against current
official docs/source. Live provider, desktop UI, telemetry ingestion and billing
settlement remain explicitly unverified until exercised on a test deployment.

Reference setup pages: [Claude Code](https://docs.ollama.com/integrations/claude-code),
[OpenCode](https://docs.ollama.com/integrations/opencode),
[Codex CLI](https://docs.ollama.com/integrations/codex),
[Copilot CLI](https://docs.ollama.com/integrations/copilot-cli),
[DeepSeek Harness](https://docs.ollama.com/integrations/deepseek-harness),
[Droid](https://docs.ollama.com/integrations/droid),
[Oh My Pi](https://docs.ollama.com/integrations/oh-my-pi),
[Codex App](https://docs.ollama.com/integrations/codex-app).
