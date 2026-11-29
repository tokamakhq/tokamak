# Copilot CLI through Tokamak

`tokamak launch copilot --model <catalog-id>` starts GitHub Copilot CLI using
Tokamak's authenticated Responses API. Missing installations use `@github/copilot@1.0.108`, the pinned release in
`src/launch/adapter.rs`; an existing install is never changed.
For headless use: `tokamak launch copilot --model <catalog-id> -- -p "explain this repository"`.

The launcher sets `COPILOT_PROVIDER_BASE_URL`, `COPILOT_PROVIDER_API_KEY`,
`COPILOT_PROVIDER_TYPE=openai`, `COPILOT_PROVIDER_WIRE_API=responses` and
`COPILOT_MODEL`. Existing GitHub authentication remains available for repository
tools. Client permissions, MCP, plugins and session storage are unchanged.
Claude-only launcher switches fail instead of being silently ignored.

When Tokamak user identity is available, Copilot's documented OTLP traces/metrics
exporter is enabled with Tokamak authentication; GenAI message content
(`OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT`) is captured only while the
organization's Insights prompt-summaries switch is on.
Competing exporter settings are cleared. Missing identity is resolved through
`/auth/me` before launch. It is cached only when the saved API key and server
still match the request, so environment overrides cannot relabel another account.
If identity resolution fails, client export is off;
server inference metering remains in effect. GitHub-hosted features may require
GitHub authentication; model capabilities depend on the selected upstream.

Local validation covers environment, passthrough, credentials and no home changes.
No live inference/telemetry was run. See [plan](launch-plan.md),
[custom providers](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/use-byok-models)
and [CLI/OTLP reference](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-command-reference).

The Responses wire setting follows the [reference integration manual setup](https://docs.ollama.com/integrations/copilot-cli#manual-setup); runtime URLs, credentials and model IDs come from Tokamak.
