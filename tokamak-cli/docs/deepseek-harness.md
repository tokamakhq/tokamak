# DeepSeek Harness through Tokamak

Run `tokamak launch deepseek-harness --model <catalog-id> -- --port 3081`.
Tokamak installs `@deepseek-ai/dsh@0.2.2-rc.1` (the pinned release, npm
`latest`; DeepSeek publishes only release candidates) if needed and invokes its `dsh web` command.
The launch name is `deepseek-harness`; the executable retains its upstream name.

Harness has no terminal UI (the npm package ships web, headless, SDK and ACP
profiles), so the launch serves a Web UI and keeps running until Ctrl+C; the
last line is Harness's own `dsh web: <url>`. Before starting it the launcher
says so and names the port (`--port` or 3080); in an SSH session
(`SSH_CONNECTION`/`SSH_CLIENT`/`SSH_TTY`), where upstream only prints the URL,
it also prints the `ssh -L` forward to use.

Harness 0.1.7 and later keep settings as id-keyed entries in profile patch
files and no longer read `settings.yaml`. The launch passes a private temporary
`--patch` overlay holding the complete `agent-default-model` and `llm-pi-ai`
entries: it starts from the member's own values (`DSH_HOME/cordis.patch.yml` over
`DSH_HOME/profiles/web/cordis.patch.yml`; `DSH_HOME` defaults to `~/.dsh`),
because a later patch replaces an entry's config wholesale. A
`DSH_HOME/settings.yaml` that Harness has not imported yet refuses the launch:
Harness would import it during the run, rename it first and refuse the writes
for the two pinned entries, leaving them only in `settings.yaml.imported`. Run
`dsh web` once without `tokamak launch`, then launch again. It selects the `tokamak` provider, Chat
Completions endpoint and model; the API key is referenced through
`TOKAMAK_API_KEY`. The home, profiles, sessions, credentials and other providers
are preserved. Existing Tokamak provider retry/compatibility settings, model
reasoning capabilities and additional model entries remain available. The
selected model receives catalog context metadata when known. Either entry
written as a `!!js` expression is refused, since it cannot be merged.
Additional `--patch` flags are rejected because they can replace the managed
route. The overlay is removed on exit and never written to the member's files;
while the launch runs, Harness refuses Settings/Models page edits to those two
entries ("overridden by a home patch or command-line overlay").

The provider headers carry `X-Client-Name: deepseek-harness` and the launch's
`X-Tokamak-Launch-Id` (plus tags and capture mode), and Harness forwards them on
every inference request, so the server groups a launch's requests by its launch
id. Harness's Chat Completions route sends no per-conversation session id to a
non-OpenRouter endpoint: pi-ai adds session headers only with
`sendSessionAffinityHeaders`, which the Harness `llm-pi-ai` schema does not
accept, and `prompt_cache_key` only with `cacheRetention: long`, which also adds
`prompt_cache_retention` and longer cache TTLs, so the launcher leaves it off.
A `dsh` started without `tokamak launch` sends neither id.

The developer-preview schema is version-sensitive. Existing tools/plugins and
their configured services remain available; web search is not automatically
replaced by an unimplemented Tokamak search endpoint. User-defined alternate
provider routes are outside Tokamak metering. Tokamak meters API inference;
Harness client OTLP export is not configured by this launcher.

Local checks verify YAML round trips, layer precedence, provider/model
capability preservation, malformed-settings and expression rejection, secret
exclusion and cleanup. A local run of `@deepseek-ai/dsh` 0.2.2-rc.1 with the
generated overlay against a mock endpoint showed both headers on every Chat
Completions request; no server or billing test was run.
See [plan](launch-plan.md) and [upstream provider contract](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/llm/llm-pi-ai/README.md).

Upstream's [OTLP session plugin](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/session/session-telemetry-otel/README.md)
exports session history when new explicit feedback is submitted. It provides no
continuous operational usage feed and rejects a `FULL` mode. The launcher leaves
that feedback-sharing configuration under the client's control; it is not a
second usage meter. Tokamak server inference remains the usage authority.

The [profile loader](https://github.com/deepseek-ai/deepseek-harness/blob/master/apps/cli/src/profile-boot.ts)
applies explicit patches after the home/profile layers. The
[environment loader](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/boot/app-boot/src/index.ts)
retains inherited process variables over `.env` values. The explicit provider
`apiKeyEnv` reference takes precedence over ambient provider credential discovery.
