# Native Claude models through Pool

Ordinary `tokamak launch claude` leaves model selection, context size and
compaction to Claude Code. Tokamak resets a saved model for that session using
`--model default`; an explicit Claude argument after `--` wins. Explicit Tokamak
catalog launches retain their configured models and context overrides.

The server must still resolve and price the model Claude chooses. An Anthropic
provider can opt into native discovery without copying a pooled secret to a
client. This uses the existing provider administration and inference routes;
there is no new credential-distribution or billing-bypass API.

## Enable discovery

Use a platform administrator's existing provider API access. The provider must
be active, have kind `anthropic`, and point only at HTTPS endpoints allowed by
`TOKAMAK_CLAUDE_POOL_ALLOWED_HOSTS`. The Pool must be enabled both platform-wide
and for the discovery organization, with an active shared credential.

1. Publish an operator-approved price document at a credential-free HTTPS URL.
   Start from [the versioned price snapshot](../../config/claude-native-prices.json).
   Its standard token rates were checked against
   [Anthropic pricing](https://platform.claude.com/docs/en/about-claude/pricing)
   on 2026-09-07; current model IDs and limits were checked against the
   [model reference](https://platform.claude.com/docs/en/models/overview).
   Review the rates as Tokamak's configured tariff before activation. This feed
   is not a complete implementation of every upstream feature/tier surcharge.
2. Read `GET /v1/admin/providers/{providerPublicId}` and retain its existing
   metadata. Add the following metadata entry through
   `PATCH /v1/admin/providers/{providerPublicId}`:

   ```json
   {
     "metadata": {
       "claude_native_models": "{\"organization_id\":123,\"pricing_url\":\"https://pricing.example.com/claude-native-prices.json\"}"
     }
   }
   ```

   Replace the example organization and URL. Merge with the provider's existing
   metadata rather than deleting its other entries. The discovery organization
   supplies a shared credential for metadata verification only; inference
   continues to select credentials using the authenticated caller's organization.
3. Preview with `POST /v1/admin/providers/{providerPublicId}/models/preview`.
   Confirm model IDs, limits and all four token prices.
4. Apply `POST /v1/admin/providers/{providerPublicId}/sync` with
   `{"auto_enable_new_models":true}`. Explicit native opt-in also enables
   startup/periodic reconciliation, independently of `MODEL_SYNC_ENABLED`.
   The interval is `MODEL_SYNC_INTERVAL_MINUTES`.
5. Verify `GET /v1/models`, then a real Claude launch. Do not force a Haiku
   default to make the smoke test pass.

Opting in authorizes synchronization and activation of newly verified routes,
including on an unknown-model request. A preview after opt-in is not a separate
activation approval barrier. For pre-activation review, review the published
price document and configuration before setting the metadata entry.

## Discovery and failure behavior

The server reads Anthropic's paginated Models API using a server-held shared
Pool credential. Private member credentials are excluded. Undated aliases are
verified using Anthropic's model lookup, while retaining the original alias in
inference requests. For subscription credentials that cannot use the Models API
(403/404), the server verifies the configured price-feed IDs using non-generation
`count_tokens` probes. These internal probes never change a user's request.

Only the intersection of verified model IDs, complete exact-decimal pricing and
verified token limits can become a route. A price document has a `version` and
`models` array. Each entry supplies an exact `id` and decimal strings for
`input_usd_per_million`, `output_usd_per_million`,
`cache_read_usd_per_million` and `cache_write_usd_per_million`.
Missing prices never mean free. `context_length` and `max_completion_tokens`
provide reviewed fallback limits when discovery does not return positive limits.
No client model or context setting is generated from this document.

Prices must be exactly representable by the existing micro-USD-per-1K catalog.
Malformed/duplicate prices, failed pagination, redirects and network failures
fail discovery without deleting existing routes. Existing model prices refresh
through the normal catalog; disabled model rows stay disabled, including when a
disable races a refresh. A conflicting upstream alias fails instead of changing
which model is served.

When discovery creates a provider-model row for an existing disabled catalog,
the new row remains inactive even when automatic activation is enabled. Repeated
syncs preserve that state; discovery does not override the catalog disable.

A missing Claude model triggers one bounded refresh and one catalog retry.
Concurrent callers share that refresh; successes, misses and failures are
throttled to once per minute per core process. A discovery outage answers 503
for an unresolved model; an unavailable/unpriced model remains a 404. Existing
routes do not wait for discovery. New native models still require approved prices
in the feed; the server never guesses prices from a model family.

Pool selection recognizes the exact Claude Code and Claude Agent SDK identity
blocks. It still enforces organization eligibility and endpoint allowlisting,
and preserves credential rotation, request bytes, model identity, usage limits,
pricing admission and settlement. Recognition is not proof of upstream account
entitlement; Anthropic remains authoritative for each credential's access.

## Release and verification

The rollout prerequisite is also enforced by the client. `GET /v1/models`
advertises `X-Tokamak-Native-Claude-Routing: configured` only when an active
Anthropic provider has parseable native discovery configuration. Otherwise it
advertises `unconfigured`; old servers do not send the header. The listing body
is unchanged and the signal contains no provider or credential details.
This is configuration capability, not proof of Pool entitlement, feed health,
or access to every Claude model; inference retains those checks.
The signal means any active provider is configured, independent of provider order
and the caller's organization. It does not grant that organization Pool access.

Ordinary CLI launches and unconfigured orchestration profiles require the signal
before writing Claude settings or starting Claude. Missing/negative signals,
rejected authentication and network failures stop with an actionable error;
they never select a saved fallback model. Explicit Tokamak catalog launches,
explicit model profiles (including tier-only overrides), and native Claude auth
bypass this gate. Thus an early CLI release fails clearly before spawning Claude
against an unconfigured server instead of allowing an unexplained model 404.
Ordinary `tokamak config claude` also checks the signal before creating exports
or modifying a shell profile. Explicit `--model-selection` and `--remove` retain
their existing behavior without requiring native routing.

This changes the default client behavior and requires coordinated rollout.
Before publishing the unpinned CLI/manifest to an environment, deploy the backend,
configure its native provider and approved pricing feed, synchronize verified
routes, and verify Claude's default plus the advertised model selections through
that environment. A missing `claude_native_models` configuration does not enable
automatic discovery; manually provisioned exact routes also remain supported.
Do not publish the client first against a catalog containing only Haiku.

If the release tooling couples the backend and CLI artifacts, stage and verify
the backend/provider configuration before promoting that combined release. Until
then, retain the prior CLI manifest. Catalog-only users can explicitly run
`tokamak launch claude --model <catalog-id>` or set `ANTHROPIC_MODEL` in their
orchestrator profile. Ordinary Pool launches deliberately have no saved-model
fallback: silently substituting a Tokamak model would violate their selection.

Native IDs are case-sensitive. The handler supports bare IDs, the `anthropic/`
prefix and surrounding whitespace; verified upstream aliases retain the alias
as their forwarding ID. Mapping an alias to a different snapshot in a native
provider is rejected intentionally. Ordinary providers retain their existing
model-substitution behavior.

The CLI pin is 2.1.321 (npm `latest` on 2026-11-10, not re-run through the
smoke); neither were 2.1.305 (npm `latest` on 2026-10-21) nor 2.1.300 (npm `latest` on 2026-10-15). The pin before
that, 2.1.282 (npm `latest` on 2026-09-25), was verified
locally with a mock upstream by `native_claude_smoke.py`. The mock observed `claude-opus-5-5` after
resetting a saved selection (2.1.263 reset to `claude-opus-5`), `claude-fable-5-1`,
`claude-sonnet-5` and `claude-haiku-4-5-20251001` for the fable/sonnet/haiku
selections, `[1m]` stripped from `claude-fable-5-1[1m]` on the wire, and the exact
Agent SDK identity block. This is client compatibility evidence, not an upstream
generation.

Rerun the real-client check with
`python tokamak-cli/tests/native_claude_smoke.py --tokamak /path/to/tokamak-stag`
from the repository root. It isolates home/settings, supplies deliberately stale
model variables, and verifies default, Fable, Sonnet, Haiku and a 1M-context
selection against a local mock. It performs no external inference.

Deploy the backend and the CLI together: the CLI manifest and binaries must
advance with the backend.

After deployment and provider configuration, test default selection, explicit
model selection, saved-model reset, an explicit Tokamak catalog model, and an
unsupported ID. For each successful JSON/SSE generation, verify the requested
model, `X-Tokamak-Credential-Source`, input/output/cache usage and settlement.
Check Pool rotation with controlled fixtures, and verify that another
organization cannot use this organization's Pool credential.

Before rollout, save the provider metadata and the affected provider-model
prices/limits/active states through the admin APIs. To stop discovery, remove
only `claude_native_models` from metadata. Previously verified rows remain:
restore prior prices/limits and disable newly created rows through the model
administration APIs if rolling back the catalog as well. Roll back the backend
image and CLI manifest together when reverting the client/backend change.
