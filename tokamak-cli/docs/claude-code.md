# Claude Code through Tokamak

`tokamak launch claude` retains native Claude model selection through the server's
Messages route and server-side pool policy when native routing is configured.
Otherwise an interactive launch offers the current Tokamak catalog, grouped by vendor
with each model's context window, with the saved default highlighted if available. Pick a model compatible with Anthropic Messages;
the launcher uses its exact catalog ID for this session without changing saved
defaults. Noninteractive runs must pass an explicit model. Network/authentication
errors and an empty catalog are not treated as native routing being unconfigured.
`--model <catalog-id>` selects a
Tokamak catalog model for this session. `--native` uses local Claude
authentication and is outside Tokamak metering. Arguments after `--` belong to
Claude Code (including resume, print, plugins, MCP and permission options).

Routed launches turn on Claude Code's gateway model discovery, so `/model` is
built from `{TOKAMAK_BASE_URL}/v1/models` rather than Claude Code's built-in
list: the picker shows exactly what this deployment serves, with each row's
label taken from the catalog's `display_name`. Tokamak pins the selected model
as the session default and pins a tier only where a different model is
configured for it, so one catalog model no longer appears once per tier. A
catalog whose model ids Claude Code's discovery does not recognise as Anthropic
models returns no rows, so those launches keep every tier and the custom model
option pinned by name. `--native` strips the discovery flag along with the rest
of the Tokamak environment.

Routed launches also set `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1`. Every request
Claude Code sends through Tokamak then carries `x-claude-code-request-class`
(`main` or `subagent`) and `x-claude-code-prompt-id`, which a turn shares with
its subagent calls. Subagent requests also carry `x-claude-code-agent-id`,
`x-claude-code-agent-type` and `x-claude-code-prev-tool-durations`. Tokamak can
use them to attribute a subagent's requests to its turn and to tell a client
retry from a new prompt. They are headers only and the request body does not
change. A value you set yourself, for example
`CLAUDE_CODE_GATEWAY_HINT_HEADERS=0`, is kept. Checked with Claude Code 2.1.283
through `tokamak launch claude` against a mock: the Messages request carried
`x-claude-code-request-class: main` and `x-claude-code-prompt-id`. `--native`
does not set it.

Claude Code turns tool search off whenever `ANTHROPIC_BASE_URL` is not
Anthropic's, which means every MCP tool definition is resent on every turn.
Routed launches set `ENABLE_TOOL_SEARCH=true` when every model the session can
send is a Claude model. That covers an unpinned launch, where discovery offers
only Claude rows, and a pinned model whose id names Claude or Anthropic. A
pinned catalog model of another family keeps Claude Code's default (off),
because its upstream may not accept deferred tools. Orchestrator profiles that
pin such a model are treated the same way. A value you set yourself (`false`,
`auto`, `auto:N`) is kept. Checked with Claude Code 2.1.283 against a mock,
using `--model claude-sonnet-4-5` and one MCP server with six tools. The
previous release sent 30 tools, the six MCP ones with full schemas, in a
117,901 B request. This one sends 12 tools, with `ToolSearch` and the
`advanced-tool-use-2025-11-20` beta, in 80,573 B. The upstream must accept that
beta and `tool_reference` blocks. One successful tool-search call
through a self-hosted gateway on 2026-09-17; it was not rerun for this change.

Fast mode is the one tier that is withdrawn rather than reassigned. Against a
non-Anthropic base URL, Claude Code offers it only while the Fable model
variable names a model, and Tokamak used to point that variable at the Opus
tier — Fast mode then ran the Opus model under another name. On a discovered
catalog Tokamak no longer sets it, so `/fast` is simply unavailable, and a Fable
model the deployment does serve is selected from `/model` like any other row.
Launches discovery does not cover keep the old aliasing unchanged.

The launcher no longer disables nonessential traffic or experimental betas by
default. Existing explicit `claude_disable_nonessential_traffic` and
`claude_disable_experimental_betas` configuration values remain authoritative.
This preserves client features but does not make unsupported upstream tools,
images, thinking or subscription features available on every model.

To opt out of nonessential traffic, save the choice:

```bash
tokamak config set claude_disable_nonessential_traffic true    # opt in
tokamak config set claude_disable_nonessential_traffic false   # back to the default
```

Launched Claude Code sessions then start with
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`. That removes Claude Code's
startup calls to Anthropic, and with them its release notes, auto-generated
session titles and usage metrics, as well as its telemetry, error reports,
feature flags, auto-update (launches on the version pin already have that off),
the MCP registry, and feedback and transcript sharing. Gateway model discovery
still runs. Claude Code's OTel export, which feeds Insights, is unaffected. The
default stays off; whether to recommend opting in is the product owner's call.

The setter writes only the saved `config.json`, under the same credentials lock
`tokamak auth` holds, and never creates one: with no saved config it asks you to
run `tokamak auth` first, and an unreadable file is reported and left as it is.
The value survives `tokamak auth`. A re-login that mints a fresh key keeps the
saved `claude_timeout_ms`, `claude_disable_nonessential_traffic`,
`claude_disable_experimental_betas` and `auto_compact_pct` (older CLIs reset
them to the defaults; a value saved before 2026-09-08, or a hand-edited timeout
or compact percentage, now survives too), and a re-login that reuses a cached
organization credential migrates the file and keeps it. Environment logins
(`TOKAMAK_API_KEY` with `TOKAMAK_BASE_URL`) do not read the saved file, so the
saved value cannot apply; they opt in by exporting
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` (or `true`) in the launching shell,
which the launcher passes on to the session. Any other value, including `0`,
leaves the default. The launcher still clears every other inherited value of
the variable. `tokamak config claude` bakes the
current value into the shell profile a plain `claude` reads, so rerun it after
changing the setting; launched sessions override the profile.

Checked locally with Claude Code 2.1.283 against a mock server, one
`claude -p "say hi"` with the launcher's OTel variables: the default run opened
two outbound connections to Anthropic and the opted-in run none, and both
exported `/v1/logs` and `/v1/metrics` to the configured endpoint.

**One-hour prompt cache (opt-in, off by default).** Claude Code caches its
prompt for 5 minutes on an API key. Set `"claude_prompt_cache_1h": true` in
`~/.tokamak/config.json` and routed launches write `promptCacheTtl: "1h"` for
the main conversation and `subagentPromptCacheTtl: "5m"` for subagents into the
per-run `--settings` overlay. A 1-hour write is billed at a higher rate than a
5-minute one (2x base input against 1.25x at Anthropic list price), so it pays
off only for sessions that pause for more than 5 minutes between turns;
subagents are short-lived and stay at 5 minutes. Claude Code's own
`CLAUDE_CODE_PROMPT_CACHE_TTL` and `CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL`
environment variables still take precedence. The setting applies to
`tokamak launch claude` only, not to a plain `claude` configured by
`tokamak config claude`. `tokamak config show` reports it. Offer it only on a
deployment whose core meters 1h cache writes separately. A fresh-credential `tokamak auth` rebuilds the config
and turns the opt-in off again.

Competing Bedrock, Vertex, Foundry and OAuth selectors are cleared for Tokamak
launches. OTLP signal-specific endpoints/headers inherited from another session
cannot override the Tokamak exporter. API inference usage is recorded server-side;
Claude OTLP logs/metrics are supplemental activity, not another billable request.

`tokamak launch claude --model example/model --check` inspects local configuration
without API probes, updates, installers, settings writes or agent execution. It
does not verify a server, model, installed version or billing settlement.
The tool positional is always an agent name; pick a model with
`tokamak launch claude --model <catalog-id>`, which a normal launch resolves
against the server catalog (exact id, short form or family prefix). Any other
word, `--check` or not, fails with "Unknown tool" before authentication,
updates, installs or network calls.
Claude-only flags are rejected for other launch targets before updates or
authentication, consistently in both normal launch and offline inspection.

Plan: [integration plan](launch-plan.md). Reference:
[Claude environment and settings](https://code.claude.com/docs/en/settings),
[monitoring](https://code.claude.com/docs/en/monitoring-usage).

Routed launches use a private temporary `--settings` overlay; global and project
settings are preserved. Explicit client `--settings` conflicts with that overlay.
Normal exit and spawn failure remove it; abrupt termination may leave private
OS temporary files. Fresh configs and missing-field migrations use feature-enabled
defaults while preserving explicit saved preferences. See [launch reference](launch-command.md).
