# Claude Cowork gateway investigation

Reviewed 2026-09-08 against Tokamak `fbfe11a7` and the official sources below.
Rechecked 2026-10-02 against Claude Desktop 2.9939.4 and 2.19675.0: the decision
stands; what changed in 2.x is recorded in [the Cowork guide](claude-cowork.md)
and the review record. Decision: implement a separate Claude Desktop third-party
profile that points to Tokamak's Messages API. This is supported configuration,
not a patch to the subscription app or an attempt to reuse Claude Code environment
variables for Cowork.

## Evidence and compatibility

Anthropic's [third-party desktop overview](https://claude.com/docs/third-party/claude-desktop/overview)
documents Chat, Cowork and Code using a managed provider/gateway configuration.
The [gateway contract](https://claude.com/docs/third-party/claude-desktop/gateway)
requires the Anthropic Messages API with streaming and tool use. Tokamak already
routes `/v1/messages`; select a Claude-capable route with the exact Tokamak catalog
ID. Arbitrary non-Claude model equivalence is unverified. Streaming, tool use,
reasoning and image support still depend on the selected upstream model.

The gateway contract also requires preserving `cache_control` for prompt caching.
Tokamak's [Messages handler](../../tokamak-services/services/core/internal/handlers/messages/messages_handler.go)
forwards the raw request under its frozen model-substitution/stream-usage
exceptions; it does not strip cache fields or execute tools. Live cache-hit
rates remain unverified. Treat server-returned token/cache usage as the metering
source; client-reported estimates must not create a second billable usage record.

The [configuration reference](https://claude.com/docs/third-party/claude-desktop/configuration)
defines `inferenceProvider=gateway`, the gateway URL, bearer authentication,
static or helper credentials and explicit `inferenceModels`. These are supported
by [in-app configuration](https://claude.com/docs/third-party/claude-desktop/in-app-configuration).
The launcher can preserve existing profiles, add a named Tokamak profile and select
third-party deployment mode. Managed organization policy still takes precedence.

Claude Desktop's configuration supports `otlpEndpoint`, HTTP/protobuf or
HTTP/JSON, and `otlpAuthMode=inference-credential`. This is the client contract,
not a claim that the backend at this investigation revision accepts those signals.
That backend accepts JSON logs only; binary protobuf is rejected and metrics/traces
are not ingested. A launcher must not enable protobuf or other signals against it.
The planned companion backend change adds standard JSON/protobuf for all signals
and separates activity from inference usage. Deploy that backend before enabling
the Cowork profile's protobuf telemetry. Its `otlpEndpoint` covers logs/metrics;
traces additionally require the client's `otlpTracesEnabled` setting. Leave
`otlpContentCapture` empty and use
inference credentials rather than embedding secrets into routing headers.

## Original implementation plan (superseded for model selection)

1. Add `tokamak launch claude-cowork --model <catalog-id>` for macOS and Windows.
2. Resolve standard desktop data paths or explicit installation/data overrides.
3. Read every affected file before writing; reject malformed data. Preserve other
   profiles, MCP, egress restrictions and safety settings. Do not enable auto mode,
   wildcard egress or broad file permissions.
4. Create a named Tokamak gateway profile using a private credential-bearing file.
   Set one explicit catalog model and disable incompatible discovery assumptions.
5. Configure authenticated client telemetry only with the companion ingestion
   backend deployed, with content capture off and traces explicitly selected. Keep API
   usage metering and financial admission entirely on the server inference path.
6. Save a restore journal and provide offline `--restore`; refuse to overwrite
   edits made after setup. Open the installed app without killing active work.
7. Test serialization, profile preservation, journal restoration, credential
   handling and platform launch construction in temporary directories.

The [current guide](claude-cowork.md) supersedes the initial explicit-model
choice: the launcher now enables native `/v1/models` discovery without a model
argument or fixed model list. The same authenticated gateway and metering
boundaries apply.

## Limits and validation

Source-verified feasibility is not a live Cowork session test. No Docker, local
service, real API call or desktop restart is authorized for this review. Hosted
connectors, subscription-only services and local tool permissions remain governed
by Claude's deployment capabilities and administrator policy. This does not claim
that web/mobile Cowork can be redirected to Tokamak, nor that the API gateway can
observe or govern every local shell/filesystem/MCP action.

The separate implementation will use the documented gateway mechanism and
record any additional limitations discovered during local verification.
