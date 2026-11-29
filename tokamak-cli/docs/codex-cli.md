# Codex CLI through Tokamak

Run `tokamak launch codex --model <catalog-id>`. Client arguments follow `--`,
for example `-- resume <session-id>` or `-- exec "summarize this repository"`.
When Codex is missing, the launcher installs the pinned release,
`@openai/codex@0.167.0`; an existing Codex install is never changed.

Reviewed version: Codex 0.167.0, pinned on 2026-11-10 (npm `latest`) without
re-running the upgrade checklist (as were 0.163.0 on 2026-10-21 and 0.162.1); the last source review was 0.160.0
(2026-10-02). Settings
are known to work from 0.150.0. The installed version is compared at launch: below 0.150.0 the launch
warns, newer than the review it prints a note, and it never blocks
(`src/launch/client_versions.rs`). `--check` names the reviewed version only and
does not run Codex. A weekly workflow (`client-upstream-watch.yml`) opens an
issue when npm's `latest` moves past the review.

Per-run `-c` overrides select the `tokamak` provider on `/v1/responses`. HOME,
USERPROFILE and CODEX_HOME are preserved, retaining sessions, skills, MCP,
permissions and project configuration. No temporary home or age-based deletion
of session directories remains. The Tokamak skill is installed in the normal
Codex home unless `--no-install-skills` is supplied.

Like Claude Code, an interactive launch without `--model` lists the Tokamak
catalog for the session, grouped by vendor with the saved default preselected;
the pick applies to that session only and is not saved. A model named after
`--` (`-m` or `-c model=`), a non-interactive launch or an unreadable catalog
skips the list. With no saved default, the first pick is saved as the default,
as for the other catalog-driven agents. Without any model, Codex's
own default (`gpt-6.1-sol` since 0.159.1) would reach Tokamak, which does not
list it. A non-interactive launch with no default still starts and warns.

When the catalog is readable, the launch checks the model Codex will actually
request, following Codex's precedence: `-m`/`--model` after `--`, then the
active profile's `model`, then `-c model=`, then the launch model, then `model`
in `config.toml`. A model inherited from Codex's own settings that the catalog
no longer lists (for example a retired `model = "tokamak-1-preview"`) stops the
launch instead of failing every request with "model not found"; so does a
saved default that left the catalog when there is no terminal to choose another
and no model is named after `--`. A model named after `--` replaces the saved
default and only warns, as `--model` does. Because an active
profile's `model` beats `-c model=`, the launch also overrides
`profiles.<name>.model` for that profile; a profile name containing a dot cannot
be addressed by `-c` and is checked instead.

The provider bounds Codex's retries: `request_max_retries = 1`,
`stream_max_retries = 2` and `stream_idle_timeout_ms = 300000`, matching core's
default stream idle timeout. Codex treats 401, 402, 404, 422, 502, 504 and most
403 and 503 replies as retryable, so with its defaults (4 and 5) one credit
refusal took about 7 s and six POSTs. Now a 4xx costs three POSTs and a 5xx
six; every 429 stays final (one POST). The launch also passes
`features.unbounded_connection_retries=false`, so a refused or reset connection
(a gateway deploy, a stopped local stack) fails after the bounded retries
instead of looping on "Reconnecting... waiting for network". Transient network
errors therefore surface sooner; the gateway and core already retry and fail
over upstream. Measured locally against a mock with Codex 0.156.1: 402 and 401
went from 6 POSTs and 7.4 s to 3 POSTs and 1.7 s, a 503 made 6 POSTs in 2.2 s,
and a refused port exited in 2 s where the default config was still
reconnecting when killed at 60 s. Explicit `-c` overrides after `--` still take
precedence.

Since Codex 0.158 both retry layers also sleep until a response's `Retry-After`
deadline (source-verified on 0.160.0; not re-measured). The POST counts hold,
but the time does not: a 503 `billing_unavailable` with `Retry-After: 5` now
holds a turn for about 25 s instead of about 2 s. Core caps a relayed upstream
5xx `Retry-After` at 60 s, so a provider asking for longer cannot hold a turn
indefinitely; a relayed 429 keeps the provider's value because Codex never
waits on one. A 401 with a stored ChatGPT login in the same `CODEX_HOME` costs
up to nine POSTs: Codex first reloads and refreshes that login before each
re-send.

Codex has no metadata for most Tokamak catalog ids and falls back to a
272,000-token window, so it compacted too late for smaller models. An id whose
last path segment matches one of Codex's built-in models (`openai/gpt-5.5`)
instead inherits that model's metadata and limit; the built-in list changes
between releases (0.158 removed `gpt-5.4`). When the launch's `/v1/models` probe
returned the selected model's `context_length`, the launch passes it as
`model_context_window` and sets `model_auto_compact_token_limit` to 90% of it
(Codex's own default ratio); no extra request is made. Codex caps the window at
the matched model's maximum (272,000 for the fallback). Codex still prints
`Model metadata for <id> not found. Defaulting to fallback metadata` for an
unmatched id: only a full `model_catalog_json` could replace the fallback, and
every entry of one must carry Codex's complete base instructions, so the
launcher does not write one. With an unreachable catalog, the launch keeps
Codex's defaults.

Codex's background memory pipeline asks for OpenAI-only ids
(`gpt-5.6-luna`, `gpt-5.6-terra`) unless configured, so the launch sets
`memories.extract_model` and `memories.consolidation_model` to the launch
model. Memories stay off unless the user enabled them. The Guardian
auto-review mode picks `codex-auto-review` from Codex's built-in list and has
no setting to change it; with that mode on, its review calls reach Tokamak
under that id.

Codex passes its whole environment to shell tools by default, so a model running
`env` could read the key. The launch keeps `TOKAMAK_API_KEY` and
`OTEL_EXPORTER_OTLP_HEADERS` out of tool processes with
`shell_environment_policy`, in whichever shape the user's `config.toml` already
uses (the `filters` table, or the legacy `exclude` list, re-sent with the user's
entries plus ours), because writing the other shape would displace the user's.
Verified with `codex sandbox` on 0.159.2 and 0.155.0-alpha.9.2: without the
policy both variables reach the tool; with it neither does. A
`shell_environment_policy` in a project-level `.codex/config.toml` is not read by
the launcher; if it uses the other shape, the launch's override displaces it for
that run (Codex's layer merge keeps one shape).
`CODEX_ACCESS_TOKEN` is cleared from the child environment so Codex does not
load an OpenAI login at startup.

Logs and metrics use their respective user-scoped OTLP URLs; the trace exporter
is `none` (Codex spans carry nothing Insights reads), and `otel.log_user_prompt`
follows the organization's Insights prompt-summaries switch. The content events
Codex 0.158 added (`otel.log_agent_responses`, final answers up to 64 KiB, and
`otel.log_guardian_assessments`) are pinned off whatever the user's config
says, because the organization's switch covers prompts only; older Codex
ignores the keys. Credentials are supplied through child environment variables;
neither argv nor a generated config contains a key. An unavailable user
identity disables supplemental client exporters without blocking
server-metered inference. Explicit Codex overrides after `--` retain their usual
precedence; selecting another provider is outside Tokamak metering. Hosted
tools, images and reasoning require upstream support.

Since Codex 0.157 the terminal client attaches to a shared background
app-server unless a launch carries a non-`features.*` `-c` override; Tokamak's
always do, which is what keeps this launch's provider, headers and telemetry in
its own process (a test enforces it). Resume and fork history is filtered to
sessions of the `tokamak` provider; resume by session id still works.

Local checks cover environment/argument preservation, secret exclusion and signal
URLs. Live inference, resumed sessions, OTLP ingestion and settlement are pending.
See [plan](launch-plan.md), [Codex configuration](https://developers.openai.com/codex/config-advanced/)
and [configuration schema](https://developers.openai.com/codex/config-schema.json).

The launcher installs its reference under `CODEX_HOME/skills/tokamak-cli/SKILL.md`
only when absent; existing skills and global `AGENTS.md` are preserved.

OTLP authentication is supplied in the child environment. The upstream
[OTLP HTTP exporter](https://github.com/open-telemetry/opentelemetry-rust/blob/main/opentelemetry-otlp/src/exporter/http/mod.rs)
merges signal-specific or generic environment headers after configured headers;
an empty header table does not suppress `OTEL_EXPORTER_OTLP_HEADERS`.
