# OpenCode through Tokamak

Run `tokamak launch opencode --model <catalog-id>`; use `--` before client
arguments, for example `-- run "summarize this repository"` or `-- --continue`.
Missing OpenCode installations use the existing npm installer at the pinned
release, `opencode-ai@1.19.5` (`src/launch/adapter.rs`); an existing install is
never changed.

The runtime `OPENCODE_CONFIG_CONTENT` overlay adds the `tokamak` provider,
Chat Completions base URL and `TOKAMAK_API_KEY` environment reference. Both
`model` and `small_model` select the requested model so auxiliary summaries do
not silently use a different provider. Existing inline configuration is merged;
inline JSON/JSONC supports comments and trailing commas. Invalid syntax,
non-object configuration or an empty selected model fails before launch. No project/global config file is written.

Project JSON/JSONC, plugins, MCP, permissions and client session storage retain
their normal behavior. Explicit agent-specific model overrides and managed policy
still apply; inference sent elsewhere is outside Tokamak metering. Image/tool
support depends on the model and router. API usage is server-metered. With a
resolved telemetry identity the overlay turns on `experimental.openTelemetry` and
the launcher exports OpenCode's spans (http/protobuf, traces only) to the user's
OTLP endpoint; setting generic OTEL variables alone does not add an exporter.

Verified locally: overlay preservation, JSONC compatibility, rejection of malformed
configuration and JSON5 extensions, model/auth serialization and Rust tests.
Live requests and billing were not exercised. See [plan](launch-plan.md) and
[OpenCode configuration precedence](https://opencode.ai/docs/config/).
