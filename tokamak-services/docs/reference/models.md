# Providers and Models

The catalog that makes Tokamak a router: what a provider is, how its models are
discovered, how a request picks one, and how a request is forwarded to it
byte-for-byte.

All paths are relative to `services/core/internal/`.

## The three entities

```
Provider (prov_…)  ──<  ProviderModel (pmdl_…)  ──>  ModelCatalog (vendor/model)
  an upstream               one model on one           the vendor-neutral
  endpoint + credential     specific provider          description of a model
```

| Entity | Package | Table | Public id |
|---|---|---|---|
| `Provider` | `domain/model/provider.go` | `providers` | `prov_` + 16 lowercase alnum |
| `ProviderModel` | `domain/model/provider_model.go` | `provider_models` | `pmdl_` + 16 lowercase alnum |
| `ModelCatalog` | `domain/model/model_catalog.go` | `model_catalogs` | **no prefix** — the canonical `vendor/model` key |

GORM schema structs live in `infra/database/dbschema/{provider,provider_model,model_catalog,model}.go`.

`ProviderModel.ModelCatalogID` is the foreign key; `ProviderModel.ModelPublicID`
is a redundant string copy of the catalog's public id, and it is what routing
lookups match on. `(provider_id, model_public_id)` is unique
(`ux_provider_model_public_id`), and `model_catalogs.public_id` is globally
unique.

### Provider

Key fields: `PublicID`, `DisplayName`, `Kind`, `Category`, `BaseURL`,
`Endpoints` (JSONB), `EncryptedAPIKey` (never serialised), `APIKeyHint` (last
four characters), `Active`, `DefaultImageGenerate`, `DefaultImageEdit`,
`Metadata` (JSONB), `LastSyncedAt`. `OrganizationID` is nullable in SQL; `0` in
Go means platform-wide.

`BaseURL` **includes the `/v1` suffix** — every path the router appends is a
bare dialect suffix like `/messages`.

**Provider kinds** (`domain/model/provider.go`): `jan`, `openai`, `openrouter`,
`anthropic`, `google`, `mistral`, `groq`, `cohere`, `ollama`, `replicate`,
`azure_openai`, `aws_bedrock`, `perplexity`, `togetherai`, `huggingface`,
`vercel_ai`, `deepinfra`, `custom`, `ocr`, `jev`.

`ProviderKindFromVendor` also accepts aliases — `gemini`/`googleai` → `google`,
`azure-openai`, `bedrock`, `together`, `vercel`/`vercel-ai`,
`docling`, `typesafe`/`typesafe.ai`/`typesafe_ai`/`typesafe-ai` → `jev` — and
falls back to `custom` for anything unrecognised.

**`jev` is the one kind that is not a chat provider.** TypeSafe's Jev
(<https://docs.typesafe.ai>) is a "System One" model: `POST /systemone` takes a
`state` plus a map of typed `questions` (`noul`, `choice`, `score`) and answers
each with a probability, a choice or a score. Its models are served on
Tokamak's `POST /v1/systemone` (see [API dialects](#api-dialects)), never on
the three chat dialects; a `/v1/chat/completions` call naming a Jev model is
forwarded to a path the upstream does not have and answers 404. Register it
with `base_url` `https://api.typesafe.ai/v1` (the `/v1` suffix, like every
other provider) and a `Bearer` key. `domain/model/jev.go` holds the constants
and the defaults below.

**Categories**: `llm` (default), `image`, `ocr`, `docling` (legacy),
`embedding`. Only `llm` providers are ever probed for models.

**Metadata keys**: `image_input`, `file_attachment`, `description`,
`environment`, `auto_enable_new_models`, `tool_support`,
`image_edit_path`, `model`, `dimension`, `provider_tier`. There is no
`passthrough` key any more — every provider is forwarded to the same way (see
[Byte-for-byte forwarding](#byte-for-byte-forwarding)).

`provider_tier` is `budget` (rank 0), `standard` (1) or `premium` (2); unknown
values normalise to `standard`. It is a display label for filtering and
grouping; routing does not read it.

### ProviderModel

Carries everything provider-specific about one model: `ProviderOriginalModelID`
(the upstream's own id, which often differs from the canonical key), `Pricing`,
`TokenLimits`, `SupportsAutoMode`, `SupportsThinkingMode`,
`DefaultConversationMode`, `ReasoningConfig`, `ProviderFlags`, ordering numbers,
and `Active` — the enable flag that decides whether the model is listed and
routable.

Pricing is stored as `MicroUSD int64` against a unit. Units:
`per_1k_prompt_tokens`, `per_1k_completion_tokens`,
`per_1k_cache_creation_tokens`, `per_1k_cache_creation_1h_tokens` (one-hour cache writes; a catalog without it prices them at the 5m rate), `per_1k_cache_read_tokens`, `per_request`,
`per_image`, `per_web_search`, `per_internal_reasoning`, and the voice units
`per_1k_audio_input_tokens`, `per_1k_audio_cache_read_tokens`,
`per_1k_audio_output_tokens`, `per_1k_image_input_tokens`,
`per_1k_image_cache_read_tokens` and `per_1k_audio_input_seconds` (per 1,000
**seconds**; see [voice.md](./voice.md#pricing-units)).

### ModelCatalog

The vendor-neutral description: display name, description,
`SupportedParameters`, `Architecture`, `Tags`, `ContextLength`, `Family`,
`Experimental`, `RequiresFeatureFlag`, and the capability booleans
`SupportsImages` / `Embeddings` / `Reasoning` / `Instruct` / `Audio` / `Video` /
`Tools` / `Browser` (`supports_tools` defaults **true**, the rest false).

**`Status` is the sync guard**:

| Status | Meaning |
|---|---|
| `init` | Freshly created |
| `filled` | Auto-populated from a provider sync; a later sync may overwrite it |
| `updated` | **Manually edited by an admin. Sync will never overwrite it again.** |

`PATCH /v1/admin/models/catalogs/*modelPublicId` sets `updated`, permanently
opting the row out of sync. Changing `model_display_name` there cascades to
every `provider_model` pointing at the catalog.

## Provider API keys

Provider secrets live in the **auth service**, not core.

`infra/auth/provider_apikey_client.go` talks to
`{TOKAMAK_AUTH_URL}/api/auth/internal/providers/{public_id}/api-key?org_id=…`
with `Authorization: Bearer {TOKAMAK_AUTH_SERVICE_TOKEN}`. `org_id` is always
`SystemOrgID = 1` on the read path — provider keys are global, not per-tenant.

`Provider.EncryptedAPIKey` holds one of two things:

| Value | Meaning |
|---|---|
| `___auth_service_stored___` (`AuthServiceKeyMarker`) | Fetch from the auth service |
| anything else | Legacy local ciphertext, decrypted with `MODEL_PROVIDER_SECRET` |

`ResolveAPIKey` is the single read path. An empty stored key resolves to an
empty key (no auth header sent at all). A marker with no key in auth is an
error.

Keys are cached for **60 seconds**, max 1024 entries, keyed
`"<orgID>:<providerID>"`, invalidated on store and delete. Several services
construct their own client and therefore their own cache, so a rotation can be
served stale for up to a minute by the others.

Registration is not atomic: `RegisterProvider` stores the key in auth *then*
creates the provider row, so a failure between the two leaves an orphan key.

**Organization keys are separate.** An organization's own Anthropic or OpenAI key (bring your own key)
is not a `Provider` row and does not live in auth. It lives in core's `org_provider_credentials`,
encrypted with the Claude Pool cipher, and becomes a per-request synthetic provider only after catalog
resolution. See [byok.md](byok.md).

### Outbound auth header by kind

| Kind | Header |
|---|---|
| `azure_openai` | `api-key: <key>` |
| `anthropic` | `X-API-Key: <key>` and `Anthropic-Version: 2023-06-01` |
| everything else | `Authorization: Bearer <key>` |

A key of `""` or a case-insensitive `"none"` suppresses the header entirely.

## Endpoints and routing

`Provider.Endpoints` is a JSONB list of `{URL, Weight, Healthy, Priority}`.
`Weight` and `Priority` are **reserved and currently ignored** — the only
implementation is `infra/router.NewRoundRobinRouter()`.

Endpoint selection ladder, the same for every dialect's forward:

1. `router.Pick(provider.PublicID, endpoints, sessionKey)`: session hashing
   when the request carries a session (below), else round-robin
   (`NextEndpoint`)
2. `provider.BaseURL`
3. validation error — "provider has no endpoints configured"

### Session-aware endpoint choice

Self-hosted upstreams (vLLM, SGLang) cache prompt prefixes per replica, and
round-robin sent every turn of a session to a different one. A passthrough
forward whose request carries a session is now placed by **rendezvous hashing
with bounded load** (`infra/router/session_hash.go`):

- **The key** is `HMAC(server secret, org ‖ session)`
  (`domain/sessionrouting`), with length-prefixed fields. Two organizations
  that send the same session id never share a placement, and nothing outside
  core can recompute the key. Every core replica ranks a session's endpoints
  identically, so the placement needs no shared state.
- **The session** is derived once per request (`handlers/sessionroute`): the
  body session (the `session_id` in Claude Code's `metadata.user_id`, else
  `prompt_cache_key`), then the session headers (`Session-Id` and the other
  usage-metadata spellings, then `X-Claude-Code-Session-Id`), then
  `X-Tokamak-Launch-Id` as a routing-only fallback. The raw id is never
  logged or used as a metric label, and nothing new is sent upstream. Usage
  attribution does **not** use it: the usage row's `client_session_id` is
  unchanged, and a launch id never becomes one.
- **Bounded load** is a correctness guard: an endpoint may hold at most
  `ceil(1.25 × (in-flight + 1) / healthy endpoints)` of this core process's
  in-flight forwards to the provider. A very busy session spills to its
  next-ranked endpoint instead of overloading its replica. Round-robin
  forwards count toward the same in-flight numbers.
- Removing or marking an endpoint unhealthy moves only the sessions it owned.
- **Secret:** derived from `MODEL_PROVIDER_SECRET` (an HMAC of it, never that
  secret itself), which every replica already shares, so there is no separate
  routing secret to configure. Rotating `MODEL_PROVIDER_SECRET` re-places
  every session once: prefix caches and pool affinity go cold, nothing fails.
  Core warns at boot while it is still the built-in default.

## Model discovery and sync

**Every LLM provider is probed at `GET {base_url}/models`.** There is no
per-kind endpoint switch; the response is decoded as an OpenAI-shaped
`{object, data[]}` and each entry's whole raw JSON object is kept so the catalog
and pricing extractors can read vendor-specific fields.

The decoder (`chat.ModelsResponse.UnmarshalJSON`) also accepts TypeSafe's
listing, `{"models":[{"name","description","release_date"}]}`: `name` becomes
the id and `release_date` the creation time. That list names only the aliases
(`jev-latest`, `jev-preview`) and carries no pricing or limits, so
`ApplyProviderKindDefaults` fills a `jev` row before sync or preview reads it —
the published list price ($42 per billion input tokens = 42 micro-USD per 1K,
output free, as an explicit zero line), the documented 64k context budget and
text-only modalities. Anything the upstream does state wins. A versioned id
such as `jev-1.13.0` is accepted by the upstream's `model` field but is not
listed; add it as a provider model by hand if a pinned version is wanted.

Non-`llm` providers are never probed. `POST /v1/admin/providers/:id/sync`
returns "provider category does not support model sync".

### Sync modes

`TOKAMAK_CORE_CATALOG_SYNC_MODE` sets what every sync writes: the
provider registration, `POST /v1/admin/providers/:id/sync`, the periodic cron,
the bootstrap provider and the native refresh on a messages miss. It is read
once at startup, so switching needs a restart; the console's settings show it
read-only, not editable. An unknown value runs as `legacy` and is logged. Every
inbox sync transaction runs at READ COMMITTED with a 5 s `lock_timeout` and a
30 s `statement_timeout`; one that runs out of either is rolled back
(`ErrCatalogBusy`) and the next sync retries. The
platform status page shows it as "Discovery inbox sync".

| Mode | What sync writes |
|---|---|
| `legacy` (default) | Models and provider models, as in the [sync algorithm](#sync-algorithm) below. A model this sync creates is `live` (it is active and served). It records no discovered rows and no `synced` cost versions, and writes a price only on a `synced` row, which after the [offerings backfill](#offerings-backfill) means none: upstream price changes are not picked up until inbox mode. |
| `inbox` | The Discovery inbox (`provider_discovered_models`), synced costs and the missed-sync state of offerings, plus one kind of offering: an **inactive** one, unpriced, when a discovered model's normalized key exactly matches an existing model's public id and the provider has no offering of that key (step 2 below). It never creates a model, publishes, activates or prices anything, so adding a provider serves nothing new. |

An inbox-mode sync of one provider:

Its **listing time** is when the fetch of the provider's model list
started, not when the response arrived: every caller reads
`ProviderService.ListingStart()` before `ListModels` and passes it to
`SyncProviderModelsWithOptions` / `SyncProviderModelsWithSelection`
(`listedAt`; a zero time is refused). A listing the provider produced
before a newer one but delivered after it (a slow response, another
replica) therefore keeps the older time, and the stale-sighting checks
below reject it instead of letting it clear the newer miss or pause.

1. Upserts a discovered row per listed model (`raw` capped at 64 KB, otherwise
   replaced by a `{"truncated": true, "bytes": N}` marker; a `\u0000` escape,
   which `jsonb` cannot store, is rewritten as `\ufffd` so one such payload
   cannot fail the batch), with the reported
   price and limits, and sets `last_seen_at` to this sync's listing time. The
   reported price goes into its own `jsonb` column, marshalled apart from the
   sanitized raw payload, so it is validated on its own: a price with U+0000
   in any line (a unit or currency holding a NUL) is dropped whole with a
   warning, never partly kept, and the row is still recorded with its id,
   raw payload and limits, as are the listing's other models. An
   existing row is updated only by a listing at least as recent as its
   `last_seen_at`, so a sync that listed earlier but writes later (another
   replica, a stalled request) never moves the time backwards or replaces a
   newer listing's payload and price. The native price feed is the
   reported price of a native provider's rows. A listed id longer than 255
   characters, or one holding a NUL byte or invalid UTF-8 (which PostgreSQL
   text cannot store), is skipped on its own with a warning, and a
   suggested model key longer than 128 characters is omitted (never
   truncated), so none of them fails the batch: the listing's other ids are
   still recorded.
2. Links a new, unignored row to the provider's existing offering with the
   same upstream id (`provider_original_model_id`), exactly. The link is
   conditional on the row still being unmapped and unignored, so an admin's
   map or ignore made meanwhile stands. A row whose id differs but normalizes
   to a model key the provider already offers is a replacement: it stays in
   "new" for an admin to map, because linking it would keep requests going
   to the old upstream id. The admin maps it onto the existing offering with
   `offering_id` on `POST /v1/admin/models/manage/models/:modelId/offerings`
   (answered 200): under the model's lock that offering of the model, on the
   row's provider, takes the row's upstream id, and keeps its id, public
   route, prices, cost history, order and state; its missed syncs restart
   at 0. In the same transaction the rows mapped to the offering, for the
   upstream id it no longer forwards, are unmapped
   (`provider_model_id = NULL`), so they show as new or gone and sync no
   longer reads their sightings or reported costs as the offering's.
   Without `offering_id` the map creates a new offering, which the
   old one's slot for the key refuses with 409. The console's map dialog
   offers both: a new offering, or the new upstream id of an existing
   offering of the model on the row's provider, sent as that offering's
   numeric `offering_id`. A chosen remap target that a refresh of the page
   no longer lists, or lists with another upstream id, is shown as
   unavailable and the dialog sends nothing until the operator chooses
   again, even if the offering comes back; it never falls back to creating
   an offering.
   Sync links a row to the
   offering with its upstream id in a transaction that first takes the lock
   that remap takes (the model's row lock, or the model-key lock for an
   offering with no model) and rereads the offering there: when a remap
   committed since sync read it, so the offering now forwards another
   upstream id, carries another key or belongs to another model, the row is
   left unmapped, and the remapped offering never gains a second row or the
   old id's reported costs. When the provider has no offering of the row's
   `NormalizeModelKey` and a model's public id equals it (aliases are not
   considered), sync creates an **inactive** offering of that model with no
   route position and no price, after rereading the model under its lock; a
   model renamed meanwhile gets none. Its display name and category, copied
   from the listing entry, are cut to their columns (255 and 128
   characters, on a character boundary) with NUL bytes and invalid UTF-8
   dropped; an empty name falls back to the model's display name, then the
   upstream id, and provider flags or a reasoning config holding a NUL are
   left out. So one long or malformed entry no longer aborts the sync, and
   its later steps still run. An administrator's map of a discovered row
   (`POST .../models/:modelId/offerings`) copies the same text with the same
   bounds, so a 256-character name maps instead of failing the insert; a
   remap copies only the upstream id. An admin activates it from the Models
   area, which writes its sell price.
3. Appends a `synced` cost version for a mapped row whose reported price
   differs (by canonical price hash) from the offering's newest synced
   version. A manual cost still applies; the change shows under "price
   changed" in the inbox. Sell prices never change. Under the model's lock
   the price is dropped when a discovered row shows the offering was listed
   after this sync's listing time: a newer, overlapping sync already recorded
   its own, more recent price. Sync clears the pricing caches right after
   each model group that appended a cost (or paused or resumed) commits, so
   a later group's error, which fails the sync, does not leave a committed
   cost behind stale caches.
4. Resets the count of every mapped offering it lists to 0 and resumes it if
   sync paused it. This includes a selected-subset sync, for the models it
   lists. A resume is skipped when the offering legacy routing would then
   select for the key (`RoutedOffering`, see step 5) is not billable while
   the one it selects before the resume is: for example, a cheaper
   prompt-only text offering would take the key from a complete sibling.
   The offering stays paused, and sync raises the same alert and error log
   as for a pause it skips (step 5). On a key with no billable selected
   offering before, the resume goes through. Billable is judged both times
   at the price admission charges (`AdmissionBillable`, see the guard
   below), and over the key's whole inference candidate set, every listed
   model's offerings of the key (see step 5): an unpriced selected offering
   is billed at the model-wide rate of
   its key, read by sync under the model locks over every active row
   serving the key, also on a disabled provider or of another model. So
   when an unpriced offering is selected and that rate is complete, a
   prompt-only offering listed again stays paused if resuming would make it
   the selected one. An admin pause (`paused_reason = admin`) is never resumed by sync;
   pausing an offering sync already paused turns its pause into an admin
   pause (keeping `paused_at`), so a later listing does not resume it. An
   admin resume also resets the count, so the next sync does not pause
   the offering straight back. Under the model's lock a stale listing does
   neither: when a discovered row shows the offering was listed after this
   sync's listing time (by the presence rule of step 5: a row of its stored
   upstream id (trimmed), or of its model key only when it stores none, as
   the row's upstream id or suggested key; the recheck reads exactly those
   rows; a newer
   same-key row of another upstream id does not cancel a miss), when the last miss applied to it was taken from a
   later listing (`provider_models.last_miss_listed_at`;
   the first miss included), or when a newer sync's miss paused it at a
   later listing time, the newer sync's decision stands. So an older listing
   that finishes after a newer one omitted the offering does not reset that
   miss, and the next miss pauses it.
5. Last, counts missed syncs, only when all of these hold:
   - the sync is **full** (no selection), its list fetch succeeded and it
     returned at least one model;
   - the provider is not a native (Claude price-feed) provider. A native
     list is the upstream inventory narrowed to the models the price feed
     prices, so a model dropped from the feed is not gone. Native inbox sync
     still records discovered rows, reported prices and synced costs;
   - no other sync of the provider that met the two conditions above
     claimed the miss count in the last *min gap*: half of
     `MODEL_SYNC_INTERVAL_MINUTES` (30 minutes by default), or 5 minutes
     (`MissedSyncMinGapFallback`) when the interval is unknown. The sync
     claims the provider with one conditional update of
     `providers.misses_counted_at` on the database clock; a sync that loses the claim (another replica's cron tick, a
     restart's startup sync, an admin sync next to the cron) still does
     everything else and stamps `providers.last_synced_at`, but counts no
     misses. So each provider gains at most one miss per min gap, and a run
     of syncs closer together than the gap counts none after the first.
     Every sync stamps `last_synced_at`, the "last synced" the admin shows,
     but only a qualifying sync touches `misses_counted_at`, so a
     selected-subset or native sync never postpones the next full sync's
     count.

   Each mapped offering missing from the list gets `missed_syncs + 1`, and so
   does an offering of the provider that no discovered row maps to (one the
   provider stopped listing before inbox mode began) when the list does not
   name it: its stored upstream id exactly, or, only for a row with no
   stored upstream id, its model key (`offeringListed`, the same rule legacy
   sync deactivates by, so another entry normalizing to a remapped
   offering's key does not keep it); at 2 it is paused with
   `paused_reason = missed_syncs`, and a mapped one shows under "gone" (the
   console's Keep paused action sends `paused: true` with a reason, which
   turns it into an admin pause that a later sighting does not resume). An
   eligible offering (active, not paused, on an active provider) is paused
   only when the offering legacy routing would select for its model key
   without it (`RoutedOffering`: `LegacySelect`, the policy
   `routingcost.LegacySelect` runs, over the key's other eligible offerings
   in id order, ranked by `provider_models.pricing`, normally the lowest
   priced line) exists and is billable, because admission refuses a request
   on an unbillable selected offering without trying a sibling. So with a
   complete offering missing, a cheaper prompt-only sibling and a dearer
   complete third one, routing would select the prompt-only one and the
   missing offering keeps serving. The key's other offerings are its whole
   inference candidate set, the same one the admin guard below reads
   (`KeyRouting`, `domain/model/key_routing.go`): the eligible rows of
   every listed model serving the key and of none, not only the missed
   offering's own model. So a missed 1-rate offering whose own model has a
   billable 9-rate sibling still keeps serving when another listed model
   serving the key offers a prompt-only 5-rate one, which routing would
   select; an offering of a draft or retired model is no candidate, and
   pausing it is not checked. Sync's model group locks, before anything
   else, the row of its model and of every other model with a row serving
   one of the group's keys, in ascending id (`LockKeyModels`, the admin
   writes' lock order below), then (for a group of offerings with no model)
   the key's offering rows, then the providers of every row serving the
   keys `FOR SHARE`; a model that starts serving a key between the read
   choosing the locks and the reread under them rolls the group back and
   runs it again, at most three times. Billable means the price admission
   charges (`AdmissionBillable`): its `provider_models.pricing` when it has
   any line, else the model-wide rate of its key over every active row
   serving the key, paused, on a disabled provider or of another model
   included (`ModelKeyRate`, read under the model's lock), carries every
   unit admission requires
   (`PricesRequiredUnits`) for the dialect the offering serves. That
   dialect is the offering's own (`DialectPrice`): its id rules, then its
   own price or, when it has none, the rate of the rows of the key with its
   upstream id (`provider_original_model_id`); the key's combined rate only
   prices the units, so another upstream's per-second tariff under the key
   never makes a text offering a transcription one. A voice
   model id is a transcription model (`*whisper*`, `*transcribe*`, so
   `gpt-realtime-whisper`, which Realtime admission probes for audio
   seconds, too) or a Realtime model (the other voice ids, speech
   included); a category naming
   images ("Image Generation") or an image id (`dall-e-*`, `gpt-image-*`) is
   an image model; a model whose price bills audio by the second
   (`per_1k_audio_input_seconds`, `PricesAudioSeconds`, the rule the voice
   listing uses too) is a transcription model whatever its id, as the
   transcription endpoint admits it (a Deepgram `nova-3`); anything else is a
   text model, so a missing unit never moves a model out of the dialect that
   requires it. A text price needs an
   input-token rate (prompt or cache) and a completion-token rate; an image
   price `per_image` or `per_request`; a transcription price
   `per_1k_audio_input_seconds`; a Realtime price prompt, completion, audio
   input and audio output rates; a web-tools price `per_web_search` or
   `per_request`. An offering is judged for that one dialect: a model that
   also answers another request shape is refused there by admission unless
   its price carries that shape's units too. So a `per_request` or
   `per_image` price is not billable for a text model, and a `per_request`
   price is billable for an image model. A price that also carries a unit
   this build cannot price (`KnownPriceUnit`, the one set the billing
   ceiling reads too) is not billable at all, whatever it carries beside
   it: the ceiling refuses the whole price rather than price that unit at
   zero. Requests resolve by model key, so an offering of
   the same model under another key is never selected for it, and an
   unpriced or partly priced one has no usable rate. A missed offering
   sync does not pause keeps serving, and sync logs an error with the model
   and offering ids instead. A missed offering that is still unpaused but
   inactive, or on an inactive provider, gets the missed-sync pause at 2
   without this check and without an alert: routing selects among eligible
   offerings only, so pausing one that is not eligible cannot change what it
   selects, and a later resume of it is checked as in step 4. An already
   paused offering keeps its existing pause and reason. An admin pause
   or deactivation of an eligible
   offering of a live model is refused with 409 by the same per-key rule.
   Misses are written model by model, each in its
   own transaction, after every other write of the sync; each applied miss
   records this sync's listing time in `last_miss_listed_at`, which is never
   moved backwards. Under the model's lock a planned miss is dropped when a
   discovered row shows the offering was listed after this sync's listing
   time (a newer, overlapping sync saw it and reset its count). That recheck
   reads only the provider's discovered rows mapped to the model's offerings
   in the sync, carrying their upstream ids or suggesting their model keys,
   and only the columns it compares, not every row of the provider. Steps 3 to 5 apply to an offering only while,
   under the model's lock, it still carries the upstream id and model key
   the sync planned from: one an admin remapped meanwhile gets none of this
   sync's reported cost, reset, resume or miss, all of which were evidence
   about the upstream id it no longer forwards. A sync that fails
   partway keeps the misses it already committed (the claim keeps a retry
   inside the gap from counting them again). The plan reads the
   provider's discovered rows and its offerings in two statements, so it
   takes a mapped row as an offering's listing evidence (its listing,
   reported price or absence) only while the row's upstream id is the one
   that offering's read shows: an admin remap committed between the two
   reads leaves the older read mapping the old id's row to an offering the
   newer read shows forwarding the new id, and the old id's price must not
   become the new id's synced cost. Such an offering is planned by the
   miss rule on its own upstream id and key, and each planned item carries
   that upstream id into the locked recheck above. Once a model's transaction that
   paused or resumed an offering commits, sync advances the local
   resolution-cache version and clears the pricing caches, so a resolution
   cached between the in-transaction write and the commit is not reused.

Inbox mode never publishes or activates anything: it never creates a model,
an active offering or a sell price, never writes `provider_models.pricing` or
`active`, and ignores `auto_enable_new_models`. The one offering it creates is
the **inactive**, unpriced one of step 2, when a discovered model's normalized
key exactly matches an existing model's public id and the provider has no
offering of that key; an admin must activate it, which prices it. Each model's
writes take the same model row locks the catalog admin service takes (its
own and those of every model serving one of its keys, ascending), so a sync
and an admin change to any model sharing a key serialize, and the pause and
resume checks see the admin's latest change.

Sell prices (per model, with per-offering overrides) and costs (per offering:
`manual`, `synced` or `legacy`) are append-only versions. In this build
charging still reads `provider_models.pricing`, which every catalog price
write keeps equal to the offering's resolved sell price, and provider
selection does not yet read the admin's offering order (`route_position`); it
is recorded.

The versions are stored by `modelrepo.OfferingPriceRepository`. Writes to one
version key (a model's default, one offering's override, one offering's cost
of one source) are serialized: each append or close runs at READ COMMITTED
(a caller's transaction at another level is refused,
`ErrPriceVersionIsolation`, before anything is written) and, with a 5 s
`lock_timeout`, locks the version's parent rows `FOR KEY SHARE` (the model,
then the offering) and then the key's transaction-scoped advisory lock. Under
those locks it reads every version of the key, refuses a start before any
earlier version starts or ends, and closes the one open version it read **by
id**. A version another writer closed meanwhile, or a unique violation or
serialization failure, is `ErrPriceVersionConflict`: a 409, nothing written,
and the caller retries after a fresh read. Both tables carry a
`CHECK` (`superseded_at IS NULL OR superseded_at >=
effective_from`) as the backstop for any other writer; the
[offerings backfill](#offerings-backfill) writes through the repository
too. The catalog admin's
transaction (`infra/catalog.UnitOfWork`) is READ COMMITTED with a 5 s
`lock_timeout` and a 30 s `statement_timeout`; a write that runs out of
either answers 409 "the catalog is busy with another change; retry", not a
hang.

A sell-price write (`POST /v1/admin/models/manage/models/:modelId/prices`) may
send `expected_open_version_id`: the id of the open sell version it read for
its target (the model default without `offering_id`, that offering's override
with it), or `0` when none was open. Under the model lock the service compares
it with the target's open version and refuses a mismatch with 409, writing
nothing; absent or `null` skips the check. Removing an override
(`DELETE /v1/admin/models/manage/offerings/:offeringId/sell-override`)
**requires** `expected_open_version_id`, the override the confirmation was
opened on, checked by the same rule (`requireOpenSellVersion`) under the
same lock: a confirmation opened on an older override never closes one
published after it (which would mirror the default over its billing
price), and a close of an override already closed is refused the same way.
The admin console's sell-price editor always sends it: the version it
opened on, pinned with the draft when the editor opens (`SellPriceTarget`:
the open default version once the sell-price history has loaded, or the
offering's own override, `0` when it has none), so a history refresh that
lands while the editor is open moves neither. On that 409, or on the
repository's `ErrPriceVersionConflict` 409 (a concurrent writer of the same
key won past the check; both told apart from the write's other 409s by their
error codes, `isStaleSellVersionError`), the editor drops its preview, blocks saving
and previewing, and asks the operator to reload the current price and preview
again. The reload reads only the editor's own scope, directly rather than
through the page's state (the model default's open version from the
sell-price history, or the offering's override and upstream id from the
model), and refills the draft in place; the next save is conditional on
that version. Both reads come straight from the database on whichever core
replica answers: the admin model views (list, detail, offering) resolve
price versions from the repository, as inference does (the offering price
resolver keeps no cache), so a replica that did not take the
write never hands back the version that just failed. When the read fails the editor stays open with the error and
the reload button; when the scope is gone (the model is not found, or no
longer has the offering) it says the offering (or model) is no longer
available and offers only Close. The editor closes only on a successful
save or the operator's Close or Cancel, and the default editor is not
offered while the page's last history read failed. An override save
also sends `expected_upstream_model_id`, the upstream id the offering
forwarded to when the editor opened, so a draft made for one upstream model
is refused (`ErrStaleUpstreamCode`, 409) once the offering was remapped, and
the editor says the offering was remapped and asks for a reload, which
refills the draft for the upstream id the offering forwards to now. The model page's offering confirmations (pause, resume, keep
paused, activate, deactivate) send the upstream id the offering had when
the dialog opened as `expected_upstream_model_id` too; on that 409 the page
is reloaded and the dialog stays open, saying nothing changed. The
remove-override dialog reloads the page and says nothing was removed. That check covers the
target's own version only, not which offerings inherit a default (closing
an override, or mapping an offering onto the model, makes it inherit without
changing the default's version), so `scripts/ops/sync-model-pricing.py`
never writes a model default: it writes one override per offering it
prices, each conditional on no override being open
(`expected_open_version_id` 0), and never replaces an open override,
whoever wrote it (an administrator, the backfill or an earlier run): it
infers no provenance from a version's reason, lists such an offering as
"skipped (open override)" and leaves it to the console, and reports an
override opened after its read (the stale-version 409) as "changed
concurrently". It prices an offering with no model through
`PUT /v1/admin/models/manage/offerings/:offeringId/price` with the legacy
price its listing showed as `expected_price` (see
[Offerings with no model](#offerings-with-no-model)).

The script prices an offering as the upstream model it forwards to, not the
public name it is routed under: the provider-model listing
(`GET /v1/admin/models/provider-models`) carries `upstream_model_key`, the
key of the offering's `provider_original_model_id` under its provider's kind
(`NormalizeModelKey`, the key legacy sync would give that upstream model),
and the tariff and, with `--with-limits`, the token limits are resolved from
it. It equals `model_public_id` until the offering is remapped to another
upstream id (`MapDiscovered`), so an offering of model A remapped to
upstream model B is priced as B. Each of the script's writes, the override,
the token-limit edit (`PATCH .../offerings/:offeringId`) and the unlinked
offering's price, sends `expected_upstream_model_id`, the
`provider_original_model_id` the listing showed; under the locks the remap
takes too (`lockModel`, `lockOffering`), the service refuses a mismatch with
409 and writes nothing (`requireUpstream`, its own error code), and the
script skips that 409 as changed concurrently. Absent, nothing is checked;
on a model default (no `offering_id`) it is a 400. A sell-price write or an
override close is also refused with 409, after its mirror and under the same
lock, when for a model key whose mirrored price it changed the offering
legacy routing selected before the write was billable (see billable, above)
and the one it selects after (`RoutedOffering`, ranked by the mirrored
`provider_models.pricing`) is missing or not billable, even if a billable
sibling remains: for example, giving the cheaper of two complete offerings
of a text model a lower prompt-only override, which keeps it selected and
leaves its completions unpriced.

One rule (`keepRoutedBillable`) covers every admin write to a live model's
offerings that can change which offering routing selects or whether it is
billable. Under the model lock, for each model key the write affects, the
service reads what routing selects before the write and after it (and its
mirror), in the same transaction, and refuses with 409 only when the
selected offering was billable before and is missing or unbillable after.
Billable here is at the price admission charges (`AdmissionBillable`): the
offering's own `provider_models.pricing` when it has any line, else the
model-wide rate of its key (`ModelKeyRate`, the one definition
`LookupCatalog` and the price preview use): per unit, the highest amount
across every active row serving the key, whatever its model, whether its
provider is active and whether it is paused. So a prompt-only override on
an offering of a disabled provider that alone supplies the completion rate
of an unpriced selected offering is refused, and so is deactivating it,
while pausing it (the row stays active, its price still in the rate) is not.
What routing selects is judged over the key's whole inference candidate set,
not only the edited model's offerings: legacy sync can attach one normalized
upstream key to several models when providers report different canonical
slugs, and inference resolves a request on the key across all of them
(`FindActiveByModelKey`). The candidates are the eligible rows (active, not
paused, on an active provider) of every listed model serving the key, plus
rows with no model; a draft or retired model's offerings are not candidates.
This set has one definition (`KeyRouting`, `domain/model/key_routing.go`),
which the guard, the go-live checklist and inbox sync's automatic pause and
resume all read. So pausing the cheapest billable offering of one model is
refused when the
next-cheapest candidate is another live model's offering with only a prompt
rate, even though a billable, more expensive sibling remains on the first.
An offering with no model (`model_catalog_id` NULL) is routed like a listed
model's, so it is guarded too: pausing or deactivating it is refused when
it is its key's selected billable offering and routing would then select a
missing or unbillable one, and resuming or activating it when it would take
the key from a billable one (`PATCH .../offerings/:offeringId`); such an
offering has no sell price, so an activation mirrors nothing.
A draft or retired model's offerings are no candidates, but an active one
still counts in its key's model-wide rate, which admission charges a live
model's unpriced offering of the key. So a write to a non-live model's
offering is guarded by the same rule: deactivating such an
offering, or a price whose mirror changes its legacy price, is refused when
the key's routed offering is billable now only through that rate and would
not be afterwards. Pausing it keeps the row in the rate and is allowed.
The before side takes the model's own rows from the before read and every
other model's rows from the after read, so a price another model commits
meanwhile moves both sides alike and is not counted as this write's.

Lock order. Every catalog admin write first locks (`SELECT ... FOR UPDATE`)
the row of its model and of every other model with an offering serving a
key of its offerings, all in ascending model id (`LockKeyModels`), so two
writes to models sharing a key serialize instead of deadlocking. A write to
an offering with no model takes the locks of every model serving its key,
ascending, and only then the key's offering rows (`LockByModelKey`). Inbox
sync's model groups take the same locks the same way (the group's model and
every model serving one of its keys, ascending, then the key's offering
rows for a group with no model), so no transaction takes a model lock after
an offering-row or provider lock, and none takes them out of id order: no
cycle is possible. (Earlier, sync took one model lock and the
model-less offering path only the key lock.) The models serving the keys are
read again under the locks (READ COMMITTED: the reread sees what committed
meanwhile); a model that started serving one of them in between is refused
with 409 to retry rather than locked out of order (sync reruns the group
instead, at most three times). The providers' active
flags the guard reads (of every row serving the keys) are then locked
`FOR SHARE`, in provider-id order, so a concurrent provider disable either
commits before the read (and is seen) or waits for the transaction; a
provider update takes no model lock, so the two cannot deadlock. A legacy
provider-model write takes no model lock and is not serialized this way.

| Write | Keys it affects |
|---|---|
| Sell-price write, override close, price of an offering with no model | The keys of the offerings whose `provider_models.pricing` the write's own mirror changes, which are also every key whose model-wide rate it can move (that rate reads only the key's rows); a price another write commits meanwhile is not counted. |
| Pause, deactivation | The offering's key; decided before the write, with the offering left out. |
| Resume, activation (`PATCH /v1/admin/models/manage/offerings/:offeringId`) | The offering's key, e.g. resuming or activating a cheaper prompt-only text offering is refused. |
| Map as active (`POST /v1/admin/models/manage/models/:modelId/offerings` with `active: true`) | The model's public id, the new offering's key; on refusal the map is rolled back, so no offering remains and the row stays unmapped. A map as inactive changes no routing. |
| Remap (`offering_id` on that map) | The offering's key, which a remap keeps: the upstream id selects the dialect an offering is billed for (`ServedDialect`), so remapping the selected offering to, say, a transcription id can leave it unbillable. |
| Retirement (`lifecycle` to `retired`) | Every key the model's offerings carry. Retiring removes them from the candidates, so a key that another catalog's offering, or a row with no model, still serves must still route to a billable offering if it did before. Otherwise the retirement is refused with 409, naming that offering. A key nothing else serves is withdrawn along with the model, which is allowed. |
| Draft rename (`public_id` on a draft) | Every key the draft's offerings carried before the rename. They are no candidates, but an active one counts in its key's model-wide rate, which the rename takes it out of, so a route another catalog's offering, or a row with no model, still serves must stay billable if it was. Otherwise the rename is refused with 409, naming that offering. As for retirement, a key nothing else serves is withdrawn with the offerings. The new key only gains rows, so it is not judged. A provider carries one offering per key (`ux_provider_model_public_id`), so a draft that legacy sync linked two differently keyed offerings of one provider to cannot be renamed: the rename is refused with 409 naming both, and one must be deleted first. A key a soft-deleted offering of the same provider still holds is the unique violation itself, also answered 409. |
| Go-live | Under legacy admission, blocked unless, for every key the model's eligible offerings serve (its public id and any alternate key its offerings carry), the offering routing would select once the model is live, among the model's own offerings and every listed model's or model-less row of the key, is billable by this same rule (an unpriced one at the model-wide rate of its key, read over every row serving the key); the block names that offering, its key and the units its dialect needs. So a retired model whose billable 9-rate offering competes with another catalog's prompt-only 5-rate offering of the key is not relaunched. |

A key whose selected offering was not billable before the write, and a key
the write does not affect (another key of the same model), are not refused:
the write leaves their routing no worse. Inbox sync applies the
selected-offering rule to its automatic pauses and resumes (steps 4 and 5
above), over the same candidate set and reading its provider state the
same locked way.

The price preview re-rates usage rows by their routing decision and, for a
row with none, by the provider display name and model key it was recorded
under. When more than one live provider with that display name offers the
key, affected by the write or not, such a row cannot be attributed: it is
counted in `ambiguous_fallback_rows` and left out of every total, as is a row
whose provider serves the key through offerings at different prices. A
Realtime turn or speech request (`token_usage.source` `realtime` or
`speech`) stores each token column as text, audio and image tokens summed,
which settlement rated per class; the split is not stored, so the preview
cannot re-rate it at either price. Such rows are counted in `voice_rows` and
left out of `requests` and every total. A row the rater refuses at either
price (stored counts it cannot reconcile, such as more 1-hour cache writes
than cache writes in all) is counted in `unrateable_rows` and left out the
same way; it no longer fails the preview.

The preview rates each row as settlement rates it. A row recorded with
`usage_reported = false` (an upstream failure, with no token counts) is not
rated by settlement, so it is counted in `unreported_rows` and left out
rather than re-rated as a zero-token request that a `per_request` line
would charge; a row from before the column (`NULL`) is re-rated. Each
row's billing dialect is recovered from its `token_usage.source`
(`offeringprice.UsageDialect`: `proxy` and `passthrough` are text
dialects, `image` the Images API, `transcription` and
`realtime_transcribe` a transcription, `web_search` and `web_fetch` a web
tool call), and the row is rated through `billingceiling.Dialect.RatedUsage`,
the rule settlement rates through: an Images, transcription or web tool row
is rated on its whole-unit lines only, its stored token counts (kept for
analytics) zeroed, so raising a token rate projects no change for it. A
row whose source names no dialect cannot tell which counts settlement
charged; it is counted in `unknown_dialect_rows` and left out. The admin
console lists every one of these counts as excluded requests, and a preview
that re-rated no request shows "No re-rateable usage" instead of $0 totals.

The preview's `charged_usd` is settled charges only: the
`estimated_cost_usd` of re-rated rows the settle transaction sealed
(`token_usage.settled_at` set, which the seal trigger allows only when it
equals the settlement's customer charge), `settled_requests` of them. Every
other re-rated row's `estimated_cost_usd` is an analytics estimate that may
never be charged (billing bypassed or not enabled, a shadow or free
settlement, a settlement still pending), summed apart in
`unsettled_estimate_usd`; the console labels it "Unsettled estimates (not
charged)". `current_usd` and `proposed_usd` are re-ratings, not charges.

The "price changed" view lists a mapped row whose newest synced cost is not
acknowledged and prices differently from a baseline: the offering's open
manual cost, else its open legacy cost (a backfilled offering's), else the
acknowledged synced version, else the synced version before the newest. The
row's `effective_cost` is that manual or legacy cost (the open synced one only
when the offering has neither), labeled by its `source`. A cost decision may
send the `seen_synced_cost_id` and `seen_effective_cost_id` the row showed;
if either is no longer the row's, it is refused with 409 and nothing is
written. Accepting the synced cost (`accept: true`, which closes the manual
cost) is refused with 409 until prices come from offerings
(`refuseBeforeCutover`), so the console shows "Use the synced cost"
disabled; keeping the current cost (`accept: false`) only marks the change
as seen and works in every mode.

Ignoring a row (`POST /v1/admin/models/manage/discovery/:discoveredId/ignore`)
is idempotent: one conditional update (`ignored_at IS NULL`) decides, so a
second or concurrent ignore of the same row changes nothing, keeps the first
ignore's timestamp, writes no second audit entry and answers 200 with the
row; a missing row is 404.

Metrics: `tokamak_catalog_offering_paused_total{reason}`,
`tokamak_catalog_offering_resumed_total`,
`tokamak_catalog_last_offering_at_risk{provider}`,
`tokamak_catalog_last_offering_gone_total` and
`tokamak_catalog_inbox_rows{view}` (`new`, `price_changed`, `gone`),
refreshed after each inbox-mode sync. Alert on the gauge
`tokamak_catalog_last_offering_at_risk > 0`: per provider (public id), the
offerings its latest miss-counting sync found gone and left running, or
listed again and left paused, because routing would otherwise select a
missing or unbillable offering for their model key; it drops to 0 once the
next such sync no longer finds them so (listed again, priced, or another
offering selected and billable). The counter `..._gone_total` goes up once per such sync and
offering, so it measures duration, not incidents. Counters and gauges are
per core process.

To switch a running stack to inbox mode, after the offerings backfill has run
once:

1. Set `TOKAMAK_CORE_CATALOG_SYNC_MODE=inbox` for core and restart every
   replica. From then on no sync creates a model, publishes or activates
   anything; the only offerings sync still creates are the inactive,
   unpriced exact matches of step 2 (a discovered key equal to an existing
   model's public id that the provider has no offering of). The first
   sync of each provider links its existing offerings to their discovered
   rows, and they count missed syncs from then on.
2. Run `cmd/backfill_model_offerings -reconcile` (once legacy sync no longer
   runs, so no sync creates served rows) to give the rows legacy sync added since the backfill
   their position and versions, and to set every model's lifecycle from
   `active`.
3. To go back, set `legacy` and restart. Discovered rows, costs and pauses
   stay; legacy sync ignores them, and a sync pause is then lifted only by an
   admin. Legacy removal detection judges an active offering by its stored
   upstream id (by its model key only when it has none; see step 6 of the
   [sync algorithm](#sync-algorithm)), so an explicit mapping
   to a model whose public id differs from the normalized upstream key is not
   deactivated while the provider still lists that id.

### Sync algorithm

This is legacy mode. `ProviderService.SyncProviderModelsWithSelection`:

1. Snapshot the canonical keys of **all** upstream models, before any selection
   filtering. Filtering first would read "operator synced a subset" as
   "everything else was deleted".
2. Apply the operator's selection. A selection entry matches the upstream id,
   the model public id, or the catalog public id, case-insensitively. A non-nil
   but empty selection selects nothing.
3. `BatchUpsertCatalogs` — batch-fetch by public id, then per model: skip if
   `status == "updated"`, else update, else create. Returns which catalogs were
   newly created. An update rebuilds the row from the upstream entry but keeps
   the row's id, `created_at`, `active`, `lifecycle` and `public_id` (it
   never writes those three, so a retirement or a draft's rename committed
   after the sync read the row stands; only the rename writes `public_id`),
   and a `context_length` the upstream
   does not report (`carryOverCatalog`). A provider whose `/v1/models` lists
   ids only, such as Jan Router's, would otherwise clear the window on every
   sync.
4. Fetch the provider's existing `provider_models` once. Models already present
   are **skipped** by non-native sync, which never updates an existing provider
   model. Native sync refreshes their token limits, catalog link and display
   name, and writes the price only of a row still `synced` (see
   [Manual prices](#manual-prices)); after the
   [offerings backfill](#offerings-backfill) no row is.
5. New rows are enabled only when `auto_enable_new_models` **and** the catalog
   was created by this same sync. Both conditions are required.
6. `deactivateRemovedProviderModels` — an active provider model whose
   stored upstream id is absent from the step-1 snapshot (or, for a row with
   no stored upstream id, whose key is) is deactivated, even when another
   listed entry normalizes to its key: step 4 skips that existing key, so
   nothing would replace the id its requests are forwarded to. Each row is
   deactivated by its own conditional update: that row, still active, still
   under the key and the upstream id the sync read. An administrator's remap
   to a listed id committed after that read leaves it running.
7. Stamp `providers.last_synced_at`, and only that column: the provider
   struct was read before the listing, so the sync never saves it back,
   which would overwrite an operator's edit committed meanwhile, such as
   turning auto-enable off.

`auto_enable_new_models` defaults to **false** for
`POST /v1/admin/providers` (registration), for
`POST /v1/admin/providers/:id/sync` and for the `REMOTE_LLM_*` bootstrap
provider. The default applies when a provider is created: an existing
provider keeps its stored setting, and boot does not rewrite it. After
upgrading, an operator who wants an existing provider (including the
bootstrap one) to stop enabling newly listed models sets
`"auto_enable_new_models": "false"` in that provider's metadata with
`PATCH /v1/admin/providers/:id`. That request replaces the metadata object
wholesale, so send the provider's other metadata keys with it.

### Manual prices

Each provider model has a `pricing_source`: `synced` (the default) or `manual`.
Four writers set `provider_models.pricing`:

- **Native sync**, legacy mode, only on a row still `synced`. It refreshes the
  token limits, catalog link and display name of every existing row, but the
  `pricing_source = 'synced'` condition is part of the price write, so a row
  marked `manual` after sync read it keeps its price.
- **Legacy sync** (a provider without native discovery), when the listing
  carries a price, by the same conditional price write: only on a row still
  `synced` at write time. It refreshes the rest of the existing row as
  before but never writes `pricing_source` from its read. A listing without
  price lines writes no price, so it cannot restore the rate it read over a
  newer synced one.
- **The catalog admin API** (`/v1/admin/models/manage`, the console's Models
  area), through its mirror: a sell-price write sets `pricing` to the resolved
  sell price and `pricing_source` to `manual` on the offerings it affects
  only. An override write or close, a map and an activation affect the
  offering they name, which is priced even if it had no `pricing`. A model
  default affects the offerings that inherit it (no override) and already
  have a `pricing`; one with none stays unpriced, so a default never makes a
  request that was unbillable billable. To price such an offering, write an
  override on it, even one equal to the default. The price preview
  (`POST /v1/admin/models/manage/models/:modelId/prices/preview`) marks
  affected exactly the offerings the write would reprice by this same rule.
  Its current price is what admission charges today: `pricing` in this
  build, the resolved sell price once prices come from offerings. An
  offering with no `pricing` is charged, in this build, the model-wide rate
  of its key (the highest amount per unit across the key's active rows), so
  the preview re-rates its traffic at that rate before and after the write
  and shows a change only when the write moves that rate. That holds for
  every unpriced row serving a key the write edits, also one of another
  model or of none: raising the dearest offering's rate, even on a disabled
  provider, shows the usage impact on every unpriced offering billed at it.
  While charging reads `pricing` (this build), going live is refused unless,
  for every model key the model's eligible offerings serve, the offering
  legacy routing selects (`RoutedOffering`) among the key's whole
  candidate set once the model is live (its own offerings and every listed
  model's or model-less row of the key) is billable at the price
  admission charges it: its own `pricing`, or when it has none the
  model-wide rate of its key, so an unpriced offering billed at a complete
  rate supplied by an offering on a disabled provider goes live (see
  billable, above: the message names that
  offering, its key and the units its dialect needs, e.g. a text price
  needs an input-token and a completion-token rate). A billable sibling
  does not help when a cheaper unbillable offering is selected. Every
  eligible offering without such a price is returned as a go-live warning,
  since its requests are not charged. The checklist reads the providers'
  active flags of every row serving the keys `FOR SHARE` after the model
  locks, as the guard does, so a
  concurrent provider disable is either seen (no eligible offering left
  blocks the go-live) or waits for it. Creating a model,
  renaming a draft, mapping an offering and going live are refused with 409
  when the public id is already another model's, an alias, or the model key
  (`provider_models.model_public_id`) of an offering of another model or of
  none: legacy sync can key an offering by its upstream id while linking it
  to a model with another public id, and inference resolves an exact key
  across every offering carrying it. Renaming a draft re-keys its offerings
  with a key-only update (`model_public_id` alone, by id), so token limits a
  legacy provider-model PATCH (which takes no model lock) commits meanwhile
  are kept. A draft created from a discovered row (`discovered_model_id`)
  copies the listing text bounded to `model_catalogs`' columns: the display
  name to `varchar(255)` and the family to `varchar(128)`, cut on a rune
  boundary, NUL bytes and invalid UTF-8 dropped from the text columns; a
  name with nothing storable left is the public id. A model attribute edit writes exactly
  the attributes sent, so `"requires_feature_flag": ""`, `"family": ""` or a
  `false` capability clears it. Deactivating, pausing, resuming and
  token-limit edits write only their own columns, never `pricing`, so a
  native-sync price committed after the admin's read stays. Activating an
  offering of a model writes its resolved sell price, as above; activating
  an offering with no model keeps its price.
  An offering with no model is priced by its own guarded route, which makes
  the same per-offering write (`mirrorOffering`; see
  [offerings with no model](#offerings-with-no-model)).
- **The [offerings backfill](#offerings-backfill)**, which marks every row of
  a key it processes `manual`.

`PATCH /v1/admin/models/provider-models/:providerModelPublicId` no longer
writes a price. A `pricing` that differs from the row's (by canonical price
hash), or `"revert_pricing_to_synced": true` on a row that is not `synced`, is
refused with 409 and nothing is saved; a value equal to the row's is accepted
and ignored, because the console's edit dialog sends both on every save. No
endpoint sets a row back to `synced`. Responses carry `pricing_source` and
`offering_id`. A row with no model is priced through the Models area's
guarded route instead (see [offerings with no model](#offerings-with-no-model)).

That PATCH writes only the columns it still edits (`model_display_name`,
`category`, `category_order_number`, `model_order_number`, `token_limits`),
never the whole row, so a price, activation or pause written by the Models
area after it read the row is kept; the response is the row re-read after the
write. `PATCH /v1/admin/models/catalogs/*modelPublicId` likewise writes
only the fields it was sent plus `status`, never `active` or `lifecycle`.

### Offerings backfill

`cmd/backfill_model_offerings` is a one-shot command that turns the
existing catalog into models, ordered offerings (`route_position`) and cost
and sell-price versions, without changing what any request is routed to or
charged. It works per model key, one transaction per key; a rerun writes
nothing, and `-reconcile` picks up rows added since. Completion is the
command's own mark, `provider_models.offerings_backfilled_at`, stamped on every row of a key it processes, never
`route_position`: the catalog admin writes positions too (a reorder positions
every offering of a model, a map places the new one after its siblings), so a
model reordered before the backfill ran is still backfilled, and a mapped row
added after it still needs `-reconcile`. A row that already has a position
keeps it; the others are ranked with the legacy selection and placed after
the key's highest position, which on an unordered key ranks every row from 1.
Each key's transaction
first locks `FOR UPDATE`, in id order, every model its rows are linked to
and the model with the key's public id, then the key's rows: the order the
catalog admin takes (model row, then offerings). The reverse order
deadlocked with an admin sell-price edit, because a sell version the
backfill inserts needs the model row (its foreign key). A row that changed
model between the two locks (an admin remap committed meanwhile) rolls the
key back and retries it, at most five times, so nothing is written under a
model it does not hold. `-dry-run` runs every key in one transaction, which
keeps each key's locks until it rolls back, so per-key ordering would not
order its locks across keys (holding a model of one key while waiting on a
lower-id model of a later key deadlocked with an admin edit). It therefore
locks every model in id order before the first key, blocking model edits
until it finishes, and takes a model created since with `NOWAIT`, failing
the dry run rather than waiting while it holds offering rows. Lifecycle follows
`active`: an active model is `live`, an inactive live one `retired`, and an
inactive draft stays `draft`. The schema already marks every model
that was served (`active` true or NULL) `live`, by the same rule, so before
the backfill runs a served model can be paused or retired.

Every priced row gets a cost version, and keeps its own price as a sell
override wherever that differs from the model default, so no charge changes.
The cost is `manual` only for a price an administrator set before offerings existed (the
row already has an open manual cost, or, not yet backfilled, its
`pricing_source` is `manual` and it has no open legacy cost), else `legacy`
(`costSource`). An unbackfilled row with an open legacy cost got its manual
mark from a catalog admin sell edit, whose mirror before cutover keeps that
legacy cost equal to the price; a manual cost would outrank it and stop
following later sell edits.
Cost and sell versions are written through the price repository
(`OfferingPriceRepository`, the backfill's `prices.go`), after the key's
locks above, by the rules every writer of those tables follows; a version
that would start before any version of its key starts or ends is refused and
the key's transaction commits nothing. `-reconcile` never replaces an open
manual cost that differs from the row's price: nothing on the version proves
the backfill wrote it (an administrator's cost can carry any reason and no
creator), so that offering's cost is refused with a `refused:` line telling
the operator to set it through the manage API, and the key's other offerings
go on.
A model with no default sell price gets the price of its first-ranked
offering that is priced and routable: active, not paused, and on an active
provider (the catalog admin's eligibility rule, `EligibleOfferings`). An
offering inference cannot route to never sets the tariff that offerings
mapped later inherit. A model with priced offerings but no routable one gets
no default, and the run's summary counts it (`no_routable_priced_models`)
with a `note:` line; the seeded `tokamak-1-preview`, whose provider the baseline
creates inactive, is one.

A key's rows with no model are linked to the model whose public id is the
key, created when none exists. A model's public id holds at most 64
characters, while a routing name (`model_public_id`) holds up to 128. For a
longer key, no model can match and creating one would fail. So the rows
stay unlinked with no sell price, and a `note:` line names the key. The rest
of that key (positions, costs) and every later key are still processed.
Inference still routes and charges such rows, so they stay priceable: see
[offerings with no model](#offerings-with-no-model).

Every row of a processed key ends up `pricing_source = 'manual'`. In legacy
mode native sync therefore never writes a price again, and legacy mode appends
no `synced` cost versions either: an upstream price change neither reaches
charges nor appears in the Discovery inbox until
`TOKAMAK_CORE_CATALOG_SYNC_MODE=inbox`. After the backfill, re-price through
the Models area or switch to inbox mode.

### Offerings with no model

An offering with no model (`model_catalog_id` NULL), such as a routing name
longer than a model id that the backfill leaves unlinked, has no sell price
versions (`model_sell_prices` needs a model), yet inference routes it like a
listed model's offering and charges its `provider_models.pricing`. The
legacy provider-model PATCH no longer writes prices, so its price is written
by `PUT /v1/admin/models/manage/offerings/:offeringId/price`
(`SetUnlinkedOfferingPrice`), guarded as a sell-price write:

- It **requires** `expected_price`, the price the caller read (`lines` empty
  when it had none). Under `lockOffering`'s locks (every model serving the
  key, ascending, then the key's offering rows `FOR UPDATE`) a price whose
  canonical hash differs is the stale-version 409, with the same error code
  as a sell-price write's, and nothing is written.
- The price is written by `mirrorOffering`, the per-offering write a sell
  price's mirror makes: `pricing` and `pricing_source = 'manual'`, and before
  cutover a legacy cost equal to it.
- `keepRoutedBillable` refuses, with 409, a price that leaves the key's
  routed offering unbillable when it was billable (for example a prompt-only
  price on the key's only route).
- An offering of a model is refused with 409: its price is the model's
  sell price or an override.

The legacy provider-model responses carry `offering_id`, the numeric id this
route takes, and the console's Model Pricing page (**Models → Pricing**)
offers, on rows with no model and to an administrator the Models area admits
(see [Console access](#console-access)), the price editor and Activate /
Deactivate, which sends `active` with a reason and the row's
`provider_original_model_id` as `expected_upstream_model_id` to
`PATCH /v1/admin/models/manage/offerings/:offeringId`. The server's guard
(`keepRoutedBillable`) only preserves a billable route the key already had:
it refuses a deactivation (or activation) that would take that route away,
but it does not check that the activated offering's own price is complete,
so an administrator sets a complete price before activating. A remap since
the list was read is refused with 409 (`ErrStaleUpstreamCode`); the dialog
says nothing changed and the list is read again. The price editor sends the
same `expected_upstream_model_id`. The write has no price
preview: the preview re-rates a model's offerings. A stale editor's reload
closes it only once the list was fetched again and still holds that
offering with no model; otherwise the editor stays open and says so.

### Console access

The console's Models area and the controls above are shown when the
operator's permission projection (`GET /v1/me/permissions`) holds
`admin.models.manage`. When it does not, the console asks the manage API
itself (`GET /v1/admin/models/manage/models`): a 200 shows the area, a 403
shows "The model management permission is required", and any other failure
shows the error with a retry. The server stays the authority: every manage
call checks the permission again.

### Price source (`PRICE_SOURCE`)

`TOKAMAK_CORE_PRICE_SOURCE` sets where inference reads a price from.
It is read once at startup (`domain/pricesource`), so switching needs a
restart, and the console's settings show it read-only.

| Mode | Routing | Hold | Charge | `provider_cost_usd` |
|---|---|---|---|---|
| `legacy` (default) | `routingcost.Select`: the lowest price line (`LegacySelect`) | the serving row's `provider_models.pricing`, else the model-wide rate of its key | the hold's snapshot | the serving row's `provider_models.pricing` |
| `shadow` | as `legacy` | as `legacy` | as `legacy` | as `legacy` |
| `offerings` | the admins' order (`route_position`, lowest first, a missing position last) over the priced candidates (an open sell version billing the dialect and an open cost version, decision D-6a1); equal or missing positions keep the legacy winner (`LegacySelect` over the rows' legacy prices, in id order) | the highest ceiling over every offering the router may pick, each rated with its own sell price and its own token limits, whatever the serving price (a free serving offering included) | the serving offering's sell price: its override, else the model default | the serving offering's cost version: manual, else synced, else legacy |

**Shadow** resolves every candidate's offering versions beside the legacy
price, read from the database for each request, and counts each comparison in
`tokamak_price_source_shadow_total{stage, result}` with the absolute USD
difference in `tokamak_price_source_shadow_diff_usd_total{stage}`:

- `route`: whether the route order would serve the request from the same
  offering and forward it to the same upstream id (the served row's cached
  one against the fresh read's). Shadow runs the very selector `offerings`
  runs (`RouteOrderSelect`) over the same rows, so a `match` is a
  prediction;
- `hold`: the admission ceiling at the legacy price against the one
  `offerings` would admit: the sell price and token limits of the offering
  it would serve, raised to the dearest of the candidates it may pick (both
  computed by the gate with the same request shape).
  It is compared for every request carrying shadow prices, before charge
  eligibility is decided: billing off, an organization's own key and exempt
  requests are compared too;
- `settle`: the observed usage rated at the admitted snapshot against the
  served offering's own sell version (the offering that produced the usage,
  never the one `offerings` would have routed to; unpriced when `offerings`
  would not route to it). A bypassed request (billing off, an organization's own
  key, an exempt or unenrolled organization) has no admitted snapshot; it is
  rated at the legacy snapshot the hold comparison computed, and charged
  nothing either way;
- `cost`: `provider_cost_usd` at the legacy price against the cost version,
  for passthrough rows. Realtime is not compared (it stays on the legacy
  price in every mode, D-6a2): each realtime admission counts
  `realtime_legacy` at stage `hold` instead, which is outside the exit
  criterion.

`result` is `match`, `differs`, `offering_unpriced` (no version to compute
from), `legacy_unpriced`, `error` (the offering side could not be read or
rated), `unavailable` (no comparison: the legacy side has no figure, an
unratable snapshot, a fallback served the request at a snapshot shadow did
not price, the usage was not reported, neither side prices the request, or,
at `settle` and `cost`, the fresh read found the served offering remapped to
another upstream, bound to another model or key, or gone since this replica
cached it, so the versions it read are not those of the upstream that
produced the usage; the hold is still compared at the fresh route)
or `realtime_legacy` (a realtime admission, priced on the legacy path in
every mode and never compared).
Two unpriced sides are `unavailable`, never `match`. Nothing shadow computes
is admitted, charged or written.

Shadow also applies the candidate rule of `offerings` (below) to its route
prediction: an offering `offerings` would skip is counted in
`tokamak_price_source_unpriced_candidates_total{mode="shadow"}`, a legacy
pick it would skip counts the route as `differs`, and its offering side is
treated as unpriced at the hold and the settlement. A shadow price read that
fails never blocks a request or a realtime re-attachment: it is counted
(`route`, `error`) and the legacy price serves.

**Offerings.** An offering is a routing candidate only while it has an open
sell version that prices every unit its dialect requires and an open cost
version, judged on every request from its resolved versions, like a pause
(decision D-6a1, `pricesource.Candidate`). An offering that is not is
skipped, logged and counted in
`tokamak_price_source_unpriced_candidates_total{mode="offerings"}`, and its
priced siblings serve; however it got there (a provider activated, a
category changed, a historical synced cost accepted, a version closed) no
request is charged from a price it does not have. The selected row is a
per-request copy whose `pricing` is its sell price. A key with no priced
candidate is served as an unpriced model is: the route order's pick with no
sell price and no hold. Such an offering is **not priced**: it never borrows
its key's model-wide rate, so a credit-authorized request on it is refused
422, and an uncharged one is served. The hold covers the dearest offering the router may pick
(`billingceiling.Input.HoldFloor`, each candidate rated at its own price and
limits), while the snapshot keeps the serving offering's lines, zero
included, so the settlement rates and captures at the serving sell price. A
free serving offering with a priced sibling therefore holds the sibling's
ceiling and settles at zero. The snapshot's `pricing_version` stays the
`pv1-` content hash of those lines (the AZ-29 breaker key; an unchanged
price keeps its hash across the cutover), and it gains `price_ref`
(`offering_id`, `sell_version_id`, `sell_override`, `cost_version_id`) and,
when the hold was raised, `serving_amount`. Both are omitted in `legacy` and
`shadow`, so those snapshots are byte for byte what they were, and a reader
that does not know the fields ignores them. A request whose offering is not
known yet reads the admission catalog (`pricing.DBSource.LookupCatalog`)
over the key's sell prices, and the analytics estimate reads the sell prices
too. An image or transcription's `provider_cost_usd` is its reported image
count or billed seconds at the cost version (the token figures are not a
price dimension there), and an unbilled transcription's estimate is its
seconds at the sell price. Which units are rated follows the producer's
dialect, never the response: a text request whose provider answer carries a
top-level `data` array is still rated on its tokens. Under `shadow` and
`offerings` every request reads its candidates' open sell and cost versions
from the database in one statement (one snapshot, one round trip), with no
process-local cache, so a version another core replica published or closed
prices the very next request on every replica; `legacy` makes
no such read. Under `offerings` the same statement returns each candidate's
routing identity (upstream id, route position, active, paused, its
provider's state, its model link), and selection and forwarding use that,
not the replica's cached row: a remap and a reprice another replica
committed are forwarded and charged together, and an offering that is gone,
paused, on an inactive provider or moved to another model is not a
candidate. Under `shadow` the route it predicts and its hold
candidates are judged on that same identity (on copies: the row legacy
serves is forwarded as cached), so its route count predicts what
`offerings` would forward. Each id list is bound as one
array parameter, so a catalog of any size is read in one statement.
`GET /v1/models` makes one such read for every key it lists. A `provider_models.pricing` lookup (the DBSource) started
before a cache invalidation never refills its cache. **Realtime stays on legacy pricing in every mode in this release**
(decision D-6a2; its cutover is a follow-up PR). Realtime sessions and calls
(WebSocket and WebRTC, their sideband, takeover and re-attachment), their
input transcription, and `POST /v1/audio/speech` (read on a realtime
session) are selected as `legacy` selects (`routingcost.Select`, the cheapest
`provider_models.pricing`, not the route order), admitted and settled at the
selected offering's `provider_models.pricing`, and record that same price as
`provider_cost_usd`; no offering price is read for them. Under `offerings`
that column is the rollback projection: every sell write, go-live, mapping
or activation writes each affected offering's current sell price (its
override, else the model default) to it in the same transaction, so
realtime charges the sell price `offerings` would charge for the offering
it picks, as of the last such write; its cost to serve is that sell price,
not the offering's cost version. Under `shadow` each realtime admission is
counted `realtime_legacy` (stage `hold`) and nothing is compared. A realtime
call keeps the offering and provider it was created on (`provider_model_id`,
`provider_id` on the call record): hangup reads that provider by id with no
price lookup, and re-attachment re-reads that offering by id at its own
`provider_models.pricing` (an offering that no longer serves is hung up). A
call recorded before those ids were kept is hung up through its key's
provider picked by the legacy selection, again with no price read, in every
mode. The catalog
admin accepts separate cost edits (`CostEditsAllowed`), and sell writes stop
appending a legacy cost equal to the sell price. An offering price that
cannot be read is a retryable error, never a fallback to the legacy price.

**Preflight (an operator check).** Boot refuses `offerings` unless
`CATALOG_SYNC_MODE=inbox`: legacy sync creates and prices offerings in
`provider_models` directly. That combination is validated from the
configuration alone before the database is opened or `AUTO_MIGRATE` runs, and
the wiring the mode needs before any boot-time writer runs, so a refused
boot creates no schema and changes nothing. Boot also refuses `offerings`, with a configuration
error naming each offering, while any routable offering (eligible, on an
active provider, of a listed model or of none) lacks a model, an open sell
version (override or model default), an open cost version, or a sell price
that carries every unit its dialect requires (`AdmissionBillable` on the
sell price alone). This catalog preflight runs after every boot-time writer
(the readiness check, the provider bootstrap) and reads the providers, the
offerings and their versions in one READ ONLY, REPEATABLE READ transaction.
The [offerings backfill](#offerings-backfill) gives every priced row its
versions; an offering with no model must be linked first. `shadow` runs the
same preflight and only logs what `offerings` would refuse. Under
`offerings` the legacy readiness check, which judges
`provider_models.pricing`, is skipped.

**Not an invariant every writer keeps (decision D-6a1).** After boot, the
guarantee that no request is charged from a price an offering lacks is the
request-time candidate rule above, not the catalog: a writer may leave a
routable offering unpriced and it is simply not routed. The catalog admin
guards that already refuse such a change stay (`pricesource.Problems`, the
preflight's rule: a sell price or override write, activation, map, remap,
resume, retirement or manual cost revert that would leave an offering
routable without those prices answers 409 and is rolled back; reverting the
only open cost keeps it; go-live blocks an offering with no cost version or
an unbillable sell price; inbox sync resumes a paused offering only if it
passes the rule), and no new writer guard is added. An admin pause or
deactivation and inbox sync's missed-sync pause must leave the key an
eligible offering and, when the key had one priced from its versions,
another priced one: an unpriced sibling is no replacement, since it is not
routed (409, or sync's last-offering alert). Provider activation, a
category change and accepting a historical synced cost are not guarded.

**What still reads `provider_models.pricing`.** The catalog admin's mirror
keeps writing it in every mode (a compatibility projection), so `legacy` and
the previous release charge current prices after a rollback. Under
`offerings` a model default write projects onto every inheriting offering
(one priced only by its versions included, and the price preview names the
same set), and going live projects every priced offering's current sell
price before the model becomes routable. Under `offerings` the routed
guards, inbox sync's pause and resume, the organization-key list price
(BYOK's default internal price, chosen among inference's candidates: an
inactive provider's offering never sets it) and the pricing
`GET /v1/models` shows (through the selector; with `X-PROVIDER-DATA: true`,
each row at its own sell version, in the same response shape) all read the
resolved versions instead. `cmd/backfill_token_usage_cost` is legacy-only and refuses
to run under `offerings`. Legacy sync's conditional price write on `synced`
rows cannot run under `offerings` (inbox sync is required). The column is
dropped by a later release
([contract plan](../plans/model-offerings-price-contract.md)).

**Rollout and rollback.** `legacy` → `shadow` on staging under `AUTHORITY`
with representative traffic (every routed model, chat, messages, images,
transcription and realtime) for 7 days, reading every stage and result:

- `settle` and `cost`: no `differs` that a price change does not explain,
  and no `offering_unpriced`, `legacy_unpriced`, `error` or `unavailable`
  (a cost comparison that fails is a missing or unratable cost version);
- `hold`: `hold = max over the candidates' sell ceilings`, so a hold above
  the legacy one where the key has a dearer priced sibling is expected; any
  other `differs`, and every `offering_unpriced`, `legacy_unpriced`,
  `error` or `unavailable`, is unexplained and is resolved first;
- `route`: every `differs` reviewed;
- `tokamak_price_source_unpriced_candidates_total{mode="shadow"}` zero, or
  each skipped offering priced or deliberately left out;
- the preflight log clean.

Then set `CATALOG_SYNC_MODE=inbox` → `offerings` on staging → the same on
production. Rollback is `PRICE_SOURCE=legacy` and a restart.

### Preview

`POST /v1/admin/providers/preview-models` and
`POST /v1/admin/providers/:providerPublicId/models/preview` run the same
extraction as a sync and persist **nothing**. Each row reports
`already_synced`, the existing `active` state and the existing provider-model
public id where applicable, so the operator sees exactly what a sync would do.

The first form builds a transient in-memory provider from the request body
(including the API key), so a provider can be validated before it is created.

## API dialects

Three inbound dialects, all frozen (see [api.md](./api.md)), all forwarded to
the selected provider byte-for-byte through `handlers/passthrough` +
`infra/inference.ForwardPassthrough` — none of them binds the body into a
struct, translates it into another dialect, or converts it into a different
outbound shape:

| Inbound | Handler | Upstream path |
|---|---|---|
| `POST /v1/chat/completions` | `handlers/chat` | `{base}/chat/completions` |
| `POST /v1/messages` | `handlers/messages` | `{base}/messages` |
| `POST /v1/responses` | `handlers/responses` | `{base}/responses` |

A fourth, non-frozen dialect is forwarded the same way:

| Inbound | Handler | Upstream path |
|---|---|---|
| `POST /v1/systemone` | `handlers/systemone` | `{base}/systemone` |

It admits only a provider of kind `jev`: the handler resolves the model like
the others (a bare `jev-latest` is retried as `jev/jev-latest`), then refuses
with 400 when the selected provider is any other kind, before anything is
spent. Errors core itself produces use the upstream's own envelope,
`{"detail":{"error_type","message"}}`. Usage is read from the answer's
top-level `usage.input_tokens` / `usage.output_tokens`, which the scanner
below already understands as the Anthropic pair; there is no streaming.

The traffic guard and the passthrough capacity reservation both count it like
the other generation routes, through one dispatch
(`trafficlimit.TokenReservationForDialect`) that selects the dialect's own TPM
estimator, `SystemOneTokenReservation`: the body declares no
`max_tokens`, but every answer echoes only its question's option keys and
level descriptions, so the reservation is the body's bytes plus twice the
`questions` bytes plus 64 per question. A body without a non-empty `questions`
object is unbounded and refused `422 traffic_token_bound_required` under a
token policy, exactly as an unbounded chat body is.

**Anthropic Messages is not translated to OpenAI**, and never was: `/v1/messages`
sends the caller's Anthropic-shaped JSON to whichever provider was selected,
unmodified except for the provider's own model id. There is no more
`sanitizeRequestForProvider` stripping `thinking` / `cache_control` / citations
for a non-Anthropic upstream, and no more rewriting of Anthropic computer-use
tools into plain function tools — whatever the caller declared reaches the
provider as declared, and a provider that doesn't understand a block answers
however it answers.

**OpenAI Responses is forwarded, not emulated.** `/v1/responses` no longer
converts down to chat completions and back; it goes to whichever provider
serves the requested model, speaking the Responses dialect natively. See
[Byte-for-byte forwarding](#byte-for-byte-forwarding).

No inline `system` / `developer` role folding happens any more either — the
Anthropic Messages body goes out exactly as the caller sent it.

### Rate limits

All three dialects are faithful forwarders now: on an upstream 429 the caller
receives the provider's own error, with no silent retry against a different
provider. (The Claude Pool still rotates across its **own** pooled credentials
on a 401/403/429 before anything is produced, inside the same byte-for-byte
forward — see `domain/claudepool` — but that is a credential-source decision,
not a provider fallback, and it never changes which provider or model answers
the request.)

## Model visibility

Two independent paths, which the code explicitly requires to agree.

**Listing** (`GET /v1/models`): `providers.active = true` AND
`provider_models.active = true` AND, when the row has a catalog, the catalog is
active and not deleted (`ListActiveProviderByIDs`). Catalog-level
`experimental` is **not** consulted. `GET /v1/models/providers` lists active
providers. The merged list (no `X-PROVIDER-DATA`), which coding agents pick
from, and the default chat model (`GetFirstActiveModelID`) also leave out
voice-only models (`domainmodel.IsVoiceModel`; either signal is enough: a
`per_1k_audio_output_tokens` or `per_1k_audio_input_seconds` price line, or
an upstream or public id starting `gpt-realtime`, `gpt-live-`, `whisper-` or
`tts-`, or containing `transcribe`, `-tts` or `-realtime`, checked on every
row).
Routing by id is unaffected, an organization's own-key models are filtered
by the same id rule, and the provider-data rows keep them for admin forms.

**Routing** (`SelectProviderModelForModelPublicID`):

1. `FindActiveByModelKey(modelPublicID)` — filters on `provider_models.active` and drops rows whose catalog is inactive or deleted (`dropUnlistedCatalogs`, the listing's own check).
2. `filterServableProviderModels` — drops any candidate whose parent provider is
   missing, soft-deleted, or inactive.
3. `selectBestProvider` — lowest price wins; a candidate that *has* pricing
   beats one that does not; then prefer kind `jan`; then first.

Step 2 exists because the baseline seeds a deliberately **inactive**
"Tokamak (in-house)" provider carrying an active `provider_models` row for
`tokamak-1-preview`, purely as an admin-editable pricing source. It has no
`base_url` and no endpoints. Because it was the only priced candidate it won
every selection, producing "provider has no endpoints configured" while
`/v1/models` advertised the live provider.

Variants:

| Function | Relaxes |
|---|---|
| `…ForProviderOriginalModelID` | Matches the upstream's own id instead of the canonical key |
| `…IncludingInactive` | Relaxes the **provider model** active check only — the provider must still be active. Used only by the model router's policy catalog check (`jevclassifier.Catalog`), so a policy may name a paused model; no inference route calls it. It picks with the legacy selection and reads no offering price in every `PRICE_SOURCE` mode, so a model whose offerings are all inactive is known as in `legacy` |

Every inference route (chat, messages, responses, System One, and the model
gate in front of them) resolves **active** provider models only, for every
principal, and skips rows whose catalog is inactive or deleted (the same
catalog check `/v1/models` applies). API keys used to get the `IncludingInactive` variant (plan §5.6), so
an inactive model stayed callable by id with a key; that is gone, and an
inactive model now answers 404 like an unknown one.

That predicate (`inferenceEligible`: an active, unpaused row whose catalog
is listed, `ModelCatalog.Listed`, or that has none; `SetLifecycle` keeps a
catalog active exactly while it is live) is also what the billing boot
readiness check counts (`ProviderModelService.FindInferenceEligible`, then
active providers only). A draft's offering mapped as active before the
draft has a price is hidden from inference, so it neither fails a
billing-enabled boot with no published model as a missing catalog nor has
its staged activation cleared by `AUTHORITY` ([billing.md](billing.md)).
The check judges each counted row by the predicate admission and the
go-live guard use (`AdmissionBillable`): the price admission charges it
(`AdmissionPricing`: its own `provider_models.pricing`, or, when that has
no line, the model-wide rate of its key, `ModelKeyRate`, read with
`FindByModelKey` over every active row serving the key, paused ones
included) must carry every unit the offering's dialect requires
(`ServedDialect`, `PricesRequiredUnits`). A `gpt-image-*` offering priced
`per_image` only is therefore priced at boot, as Images admission accepts
it, a transcription offering priced per audio second only (`nova-3`, whose
id names no voice model) is priced as the transcription endpoint admits it,
and a text offering needs an input-token and a completion rate; a
text-token test alone used to deactivate the image offering, or refuse
boot when it was the only priced one. So when a priced offering is paused and its unpriced sibling is
left eligible, as the routed guard allows, the sibling counts as priced:
boot neither refuses as a missing catalog nor deactivates it.

The key rate is the one left after the deactivations the check would make,
judged in two phases (`CheckReadiness`). First every counted row with a
price of its own is judged on that tariff alone; one admission cannot price
(an incomplete or invalid tariff, such as a unit this build cannot price) is
unpriced and no longer contributes to its key's rate. Then every counted
empty-price row is judged against the key's rows that remain. An empty-price
row is never a donor, so the verdicts do not depend on row order: a
prompt-only and a completion-only row whose lines would together price an
unpriced sibling are both unpriced, and so is the sibling. The missing-catalog
refusal therefore sees every row unpriced before anything is deactivated,
rather than a later boot finding a catalog this one emptied.

`experimental` and `requires_feature_flag` gating exists **only** on
`GET /v1/models/catalogs/*modelPublicId`. It does not apply to `/v1/models` or
to any inference route.

### Model aliases

A model may carry **one** client-visible alias (`model_aliases`; one alias per model, one model per alias). The alias is a rename at
the edge; `model_public_id` stays the identity everywhere else.

| Surface | Behaviour |
|---|---|
| `GET /v1/models` | The alias is listed **in place of** the model id. Display name, owner, order and metadata are the model's own. |
| `GET /v1/models` with `X-PROVIDER-DATA: true` | Keeps the canonical `id` and carries the alias in `alias`. This shape feeds admin forms (usage-limit policies pick a model from it), and limits match the canonical id. |
| Request resolution (chat, responses, messages, systemone) | Exact `model_public_id` first; the alias table is consulted only when nothing carries the requested spelling, so a real id is never shadowed. Matching is case-insensitive on the trimmed string. The provider receives `provider_original_model_id` either way. |
| `GET /v1/models/catalogs/*modelPublicId` | Accepts the alias on a miss of the exact id. |
| Recording | `token_usage.model`, the credit gate `ModelKey`, the limit reservation, access policies and the archive all use the resolved `model_public_id` (`passthrough.CanonicalModelKey`). An aliased request never creates an unpriced usage line. |
| Sync | Never touches the table; a provider resync cannot remove an alias. |

Why: Claude Code sizes its context window from the model id string alone —
`anthropic/claude-opus-5-5[1m]` is a 1M-window session, `anthropic/claude-opus-5-5`
is 200k on any non-Anthropic base URL — and `NormalizeModelKey` strips the
brackets, so the catalog could never list the tagged spelling. Publishing
`anthropic/claude-opus-5-5[1m]` as the alias makes a `/model` pick inside Claude
Code keep the 1M window; Claude Code strips the marker on the wire, and any
other client that sends it literally resolves through the alias.

Aliases are stored normalised (trimmed, lowercase) and must match
`^[a-z0-9][a-z0-9._:/-]*(\[[a-z0-9]+\])?$` — a model-id shape plus at most one
trailing bracketed tag. `tokamak/auto` is refused (400): it is the auto-routing
virtual model, which the router answers before any alias is consulted and which
the listing appends as its own row. An alias equal to any existing
`model_public_id`, or already used by another model, is rejected (409).

A provider sync can still add a model whose id equals an existing alias. The
exact id then wins resolution (any `provider_models` row with that id, active
or not, whatever its provider's state), so the alias is **shadowed**: `/v1/models` leaves
it out and lists its target under the target's own id (never two rows with one
id), core logs a warning once per process, and `GET /v1/admin/models/aliases` returns the row with
`shadowed: true`. The admin console marks it "shadowed by a model id". Change
or clear the alias to fix it.

### Bare model ids

A requested id without a vendor namespace (`gpt-6-astra`) that neither a
model nor an alias carries resolves to the one catalog id holding it under a
single namespace (`openai/gpt-6-astra`). This is the third step, after the
exact id and the alias, on every inference route that resolves through the
provider handler (chat, responses, messages, systemone, images and the model
gate). Like an alias it returns the target's own rows, so recording uses the
resolved `model_public_id` and the provider receives
`provider_original_model_id`. `GET /v1/models` is unchanged. The bare
lookup returns the rows in id order, like the exact-id lookup
(`modelKeyOrder`). Routing breaks a tie between equally priced rows by that
order, and the catalog checks (the routed guard, go-live, inbox sync) judge
the tie the same way (`RoutedOffering`). Without the order, a bare id could
select a different offering than the one the checks judged.
`FindByModelKey`, which the model-wide rate (`ModelKeyRate`) and the
analytics estimator (`pricing.DBSource`) read, keeps main's unordered query:
the estimator prices at the first priced row in the database's order, so
ordering it would change estimates, and the model-wide rate does not depend
on the order. Only the routing lookups order by id.

Before offerings neither lookup had an `ORDER BY`: a tie went to the row
PostgreSQL returned first, its storage order, which an `UPDATE` of the row
(a sync's price refresh) can change, so main had no stable winner to
preserve. Id order makes the winner fixed and the one the checks judge.
A tie between offerings with the same tariff charges the same whichever
wins; one between different tariffs (equal lowest line, different other
lines) decides the charge. [`scripts/catalog-inventory.sql`](../../scripts/catalog-inventory.sql) section 10 lists
those per model id with the offering that wins now (the lowest id);
before deploying, make the intended offering win by repricing, pausing or
deactivating the other, so no settled charge changes on the deploy.
A tariff tie-break was not added: it would be a second
selection rule that still could not reproduce main's storage-order pick.

The router's policy catalog check does not take this step. A routing policy
stores the ids it was saved with, so it accepts catalog ids only: a bare id
it stored could become ambiguous after a later sync.

| Request | Catalog | Result |
|---|---|---|
| `gpt-6-astra` | `openai/gpt-6-astra` | Served as `openai/gpt-6-astra` |
| `gpt-oss` | `openai/gpt-oss` and `groq/gpt-oss`, both servable | 404: two vendors, never guessed |
| `gpt-6-astra` | `openai/gpt-6-astra`, and `azure/gpt-6-astra` under a disabled or deleted provider | Served as `openai/gpt-6-astra` |
| `tokamak-1-preview` | `tokamak-1-preview` and `acme/tokamak-1-preview` | The exact id wins |
| `acme/gpt-6-astra` | `openai/gpt-6-astra` | 404: a namespaced id is never retried under another |
| `deep` | `hf/org/deep` | 404: only one namespace segment counts |

Vendors are counted among rows that could serve: active rows whose catalog
is listed and whose provider is active and not deleted. A duplicate nothing
can serve therefore never makes a served model ambiguous. A bare id whose one vendor has no live provider answers like that
id would ("model has no active provider").

Families a dialect already pins keep their vendor: a bare `claude-…` id
counts only `anthropic/claude-…` (the Messages retry) and a bare `jev-…` id
only `jev/jev-…` (the System One retry), on every route. Another vendor's
`acme/claude-x` therefore never answers `claude-x`. When Anthropic's row is
missing, the bare step misses and the Messages handler discovers Anthropic's
models instead, and BYOK looks up `anthropic/claude-x`. A gate test pins the
two lists together (`handlers/modelgate/bare_id_families_test.go`).

Case: the exact step matches the stored spelling, while the alias step and
this one are case-insensitive. `GPT-6-Astra` is served; `OpenAI/GPT-6-Astra`
is not, because a namespaced id only ever takes the exact and alias steps.
A case variant of a catalog id that has no namespace (`Tokamak-1-Preview`
when `tokamak-1-preview` exists) misses the exact step and is not resolved by
this one either, even when `acme/tokamak-1-preview` exists: it answers 404.

Cost: the step never scans `provider_models` by pattern. Core keeps an
in-memory index of every catalog id, keyed by its lowercase name after the
namespace, so a bare id no vendor carries costs no query. A known one is
read by its indexed `model_public_id`. The index is rebuilt after a catalog
write in the same process, or after the resolution cache's 30 s TTL, which
also bounds how long another replica's write takes to reach it. A stale
index is never served, because its miss would be cached under the new
version. Concurrent rebuilds share one read, keyed by the catalog version
their callers saw, so a request that began after a catalog write never joins
a read that began before it, and an older read finishing late never replaces
a newer index. The read runs detached from the request that started it and
has its own 5 s timeout. A waiting request can still give up on its own
context, and a failed rebuild is retried by the next lookup.

Why: the Codex app fetches its picker from the provider's `/models` in Codex's
own `{"models":[…]}` format, cannot parse Tokamak's OpenAI-shaped list, and
falls back to Codex's built-in OpenAI models, whose bare ids it then sends.
See `tokamak-cli/docs/codex-app.md`.

### Resolution cache and the model gate

Resolving a public id (the exact lookup, the alias on a miss, the namespaced
id for a bare one through its own id index, the servable provider filter) is
cached per process for **30 s**
(`domainmodel.ResolutionCache`, `ResolutionCacheTTL`). What is cached is the
servable candidate list, or which kind of miss it was ("no such model", "no
active provider"). `routingcost.Select` still runs per request, so the
request's own units still rank the candidates. A failed lookup is never
cached. The key is the trimmed lookup string plus whether inactive provider
models are allowed (only the router's policy catalog check allows them). The Messages and System One
retries under `anthropic/` and `jev/` are their own keys. The cache holds at
most 4096 entries, and lookup strings over 512 bytes are never stored.

Any repository write to `providers`, `provider_models`, `model_catalogs` or `model_aliases` bumps
a process-wide catalog version (`domainmodel.NoteCatalogWrite`), so the writing
replica drops every entry at once. **Other replicas keep theirs until the TTL
runs out.** A model, alias or provider an admin adds, enables or disables can
therefore take up to 30 s to appear or disappear elsewhere. The admin console
says so on the Providers and Provider Models pages. Nothing is shared across
replicas: no pub/sub, and Redis is not used.

`handlers/modelgate` runs this resolution for chat, messages, responses and
systemone **before** traffic-guard (`routes/v1/v1_route.go`,
`generationGuards`). Each request keeps its answer in a per-request memo, so
the dialect handler reuses it instead of resolving again. When nothing can
serve the model, the gate marks the request. That means no platform candidate,
and on the BYOK dialects an organization with no stored key
(`orgcredential.Service.OrgHasNoKeys`). Traffic-guard then skips its capacity
transaction for that request, and the handler answers its usual 404 with the
body unchanged. The gate leaves every request it cannot decide cheaply to the
old path: an unreadable or oversized body, no `model`, `tokamak/auto`, a failed
lookup, a `claude-*` id the Messages handler may still discover, an
organization that holds keys, or a principal without an organization.
`passthrough.Forward` refuses a marked request (503
`traffic_capacity_unavailable`), so a marked request can never reach an
upstream.

Consequences:

- An unknown-model 404 no longer counts toward RPM windows and writes no lease
  rows. After the first miss it costs no database round trip.
- It now comes **before** traffic-guard's 422, 429 and 503. A body past 32 MiB
  still gets 413, because its model is never read.
- `tokamak_inference_reject_total{stage="model",code="model_not_found"}`
  still counts every one of these requests.
- Clients can send unknown-model requests without a core rate limit. The
  gateway's per-key 404 budget only observes by default (below).

#### Unknown-model replay

A repeat is cheaper still. When the gate marks a request and its handler
answers the 404, the gate records that answer (`handlers/modelgate/replay.go`):
the status, the `Content-Type` and the body. The record is keyed by route,
organization and model. The next request from the same organization that names
the same model on the same route gets the recorded answer from the gate. That
answer comes before the route's user load, before the body is validated
(`json.Valid`) and before it is parsed: only the top-level `model` is read,
with `peekModel`. In `BenchmarkUnknownModelFlood` this cut core's cost of a
repeated 404 from about 5.5 ms to 0.14 ms for a 49 KiB body, and from about
70 µs to 19 µs for a small one.

- Only an authenticated principal with an organization is replayed. An
  anonymous caller cannot reach the record.
- One organization's record never answers another organization's request,
  because bring-your-own-key makes availability org-specific.
- Before every replay the gate checks again, through its caches, that the
  model does not resolve and that the organization has no key of its own. A
  failed or positive answer drops the record and takes the full path.
  Records also end on a catalog-version bump and after
  `UNKNOWN_MODEL_REJECT_TTL` (default `30s`; `0` turns the replay off). A
  model therefore becomes servable on the replay path exactly when it does on
  the full path.
- The replayed bytes are the handler's own. A handler response that set any
  header besides `Content-Type` is not recorded.
- At most 2048 records are kept, each with a body of at most 2 KiB, for model
  ids of at most 256 bytes.

The replay has two documented differences from the full path. Both are
refusals, and neither forwards anything:

- The user load is skipped. A principal that the gateway authenticated but
  whose core user row is missing or disabled gets the 404 instead of the
  route's 401.
- A body whose top level and `model` are readable but which is malformed
  elsewhere gets the recorded 404 instead of the handler's 400. A body whose
  top level cannot be read, or whose `model` is escaped or is not a string,
  always takes the full path.

Every unknown-model 404 is also counted on
`tokamak_inference_unknown_model_total{endpoint,path}`. `path` is `handler`
for the full path or `replayed` for the gate's answer. Every such 404 is also
logged as `[inference] unknown model requested`, at most once per credential
per minute. The line names the model (truncated to 128 bytes), the
organization, the user, the principal type and the API key's row id, and how
many lines were suppressed since the last one. It never carries the body or
key material.

The gateway adds a per-key budget for inference 404s
(`GATEWAY_NOTFOUND_LIMIT_MODE`, default `observe`, and
`GATEWAY_RL_KEY_NOTFOUND_RPM`, default 120). It is checked before a request is
forwarded and charged only when core answered 404. In observe mode it counts
`tokamak_gateway_ratelimit_events_total{dimension="key_not_found",outcome="would_block"}`
and changes no response. `enforce` answers the gateway's own 429, which is not
in the route's dialect, so turning it on for the frozen routes needs its own
review. The gateway also publishes
`tokamak_gateway_request_outcome_duration_seconds{class,outcome}` beside the
unchanged `tokamak_gateway_request_duration_seconds{class}`, so latency panels
can exclude `not_found` and other refusals.

The golden tests are `routes/v1/unknown_model_golden_test.go`, which pins the
four dialects' 404 bodies, zero capacity transactions and the new order, and
`routes/v1/unknown_model_replay_test.go`, which pins a byte-identical replay
with no user load.

## Auto routing: `tokamak/auto`

`tokamak/auto` is a virtual model (`domain/modelrouter`): a request naming it is
served by a real catalog model chosen **per request**, and from the moment of
the choice it *is* a request for that model. The chosen catalog id replaces the
requested one before the dialect handler resolves it
(`handlers/modelroute.Resolve`, called by chat, messages — including
`count_tokens` — and responses), so admission, usage limits (a model-scoped
limit on the chosen model applies), pricing, the Claude Pool, the byte-for-byte
forward and the usage row are exactly those of a request that had named it.
`token_usage.model` is the chosen model; nothing is recorded under
`tokamak/auto`.

**Policy.** `model_router_policies` holds one platform
default (`organization_id` NULL) and at most one row per organization. An
organization's row replaces the default entirely: it can narrow the candidates,
change the bar, or switch the virtual model off (`enabled = false`) for that
organization alone. With no enabled policy, `tokamak/auto` is resolved like any
other id and answers the same 404; it is also not listed. A policy is:

| Field | Meaning |
|---|---|
| `tiers` | 2–6 tiers, **cheapest first**: `{name, description, models[]}`. The description is what the classifier judges the request against; `models` (1–8 catalog ids) are candidates in preference order. The tier list is the candidate list, its ordering and the quality ceiling at once |
| `classifier_model` | A catalog model served by a provider of kind `jev` (default `jev/jev-latest`) |
| `min_confidence` | Below it, the classified tier is escalated one step (default 0.5) |
| `classifier_timeout_ms` | 100–10000 (default 1500); past it the fallback tier serves |
| `fallback_tier` | Serves requests the classifier could not judge; empty = the strongest tier |
| `tasks` | 0 or 2–12 kinds of work `{name, description}` the classifier names alongside the tier; `defaults.tasks` offers the evaluated ten (chat, coding, frontend, debugging, architecture, security, math, writing, research, other). Empty asks no task question |
| `tiers[].strengths` | Per candidate, the kinds of work it goes first for within its tier: `{"anthropic/claude-fable-5": ["coding", "frontend"], "openai/gpt-6-astra": ["math", "research"]}` |
| `task_min_confidence` | Below it the classified kind is recorded but does not reorder (default 0.5) |
| `prefer_native_api` | Order a tier's candidates so a request tries the family of the API it speaks first (default off) |
| `escalate_on_correction` | A follow-up the classifier judges a correction of the previous answer starts one tier above the tier that gave it (default off, `defaults` offers on) |
| `sticky_min_context_tokens` | From this request estimate on, a new turn of a session stays on the previous turn's model rather than moving to the same or a cheaper tier (0–2000000; 0 = off, the default; `defaults` offers 20000) |

Saving validates the shape and the catalog: the classifier must be a `jev`
model, every candidate a catalog model that is **not** one (Jev does not
generate text).

**Classification.** One TypeSafe System One call (`infra/jevclassifier`, through
the same `ForwardPassthrough` as every dialect — the provider's stored
credential, capacity reservation and 429 cooldown) asks one Choice question over
the tier names with the tier descriptions as criteria. The `state` is
`{request, earlier_requests}`: the latest **human-authored** turn and up to two
before it, read from `messages[]` (chat, Anthropic) or `input` (responses).
Tool results, assistant turns, system prompts and images are left out, as are
the blocks coding agents inject into user turns (`<system-reminder>`,
`<environment_context>`, `<user_instructions>`, local-command echoes); a turn
that is nothing but those is not a human turn. The request is cut to 4000
characters (head and tail), each earlier turn to 600. The earlier turns are what
keep a bare follow-up ("yes, do it") on the tier of the conversation it
continues — without them it was classified as the cheapest tier at 0.95
confidence in the evaluation.

**What leaves the deployment.** Enabling a policy sends that extracted text —
the latest human turn and up to two before it, nothing else from the body — to
the classifier's provider (TypeSafe, api.typesafe.ai) on every classification.
TypeSafe states that Jev is not trained on customer requests and offers zero
data retention to enterprise customers (docs.typesafe.ai/models#data-handling);
whether that is enough is a per-deployment decision to make before switching a
policy on.

A failed classification (error, timeout, a non-200 answer) routes to the
fallback tier and skips the classifier **for that policy** for 30 seconds, so an
outage costs one timeout per policy rather than one per request, and an
organization whose own timeout is too short backs off alone. A request whose
caller went away does not count as a failure. Previews always call the
classifier. `count_tokens` never does: it reuses a classification of the same
turns when there is one and otherwise takes the fallback tier
(`classifier_skipped`), because it generates nothing to justify the call.

**Continuations.** A Responses request with `previous_response_id` continues a
conversation the provider holds, and its own text ("yes, do it") says little
about it. The response route (`response_routes.model_public_id`) remembers which catalog model produced each response id, so the
follow-up stays on that model (`continuation`) while the policy still lists it
and it passes every check. Otherwise it is classified as usual but restricted
to candidates on the provider that holds the conversation (`other_provider`
rejections); only when that provider serves no candidate is it routed without
the pin (`continuation_unpinned`). The Conversations API's `conversation` id is
not tracked.

The classification is cached per process on (caller scope, policy scope,
owning organization, revision and classifier model, extracted state), so every
tool-loop request of one human turn reuses the first answer and stays on one
model; the classifier is stable but not bit-identical across calls. The caller
scope is the requester's organization (or, with none, its user and API key):
under the platform default policy, two organizations sending the same text are
two classifications, never one shared answer. User, team, key within an
organization and session are not in the key, since none changes the answer;
access policies and the context window are applied per request after
classification. An entry lives 15 minutes from its last use, capped at one
hour from the call, so a long agent turn is not reclassified halfway through
and an answer from a classifier version `jev-latest` has moved past does not
live forever. Identical concurrent misses on one replica share one classifier
call (`coalesced` in the record, with `cached`): it runs detached from every
caller, so a client that disconnects stops waiting without cancelling it for
the others, and it is bounded by the policy's `classifier_timeout` plus 100 ms,
after which every waiter takes the fallback tier and the backoff starts. A
failed call is handed only to the requests waiting on it and is never cached.
The call is not metered as its own usage row: its input tokens
(about 500–700, at 42 µUSD per 1K) and latency are recorded on the decision of
the request that made it — a cached or coalesced decision records neither, so a
sum counts each call once. The classification runs before admission, so a caller refused
for credit or limits has still cost one classification; the traffic guard,
which runs first, bounds that.

**Dialects.** Tokamak forwards each dialect byte-for-byte and has no per-model
dialect catalog, so a candidate is checked for being servable, not for speaking
the request's dialect. A policy's candidates must be models the organization's
clients can reach on the dialects they use — for Claude Code (`/v1/messages`),
models a Messages-speaking provider serves. A request routed to a model that
cannot answer that dialect fails exactly as a request naming that model
directly would.

**Kinds of work and strengths.** A policy with `tasks` asks a second Choice in
the same System One call — "what kind of work does the `request` mainly ask
for? Judge the work the user wants done, not the subject they mention" — over
the task descriptions (one call, about 300 more input tokens; on the task
evaluation it named the kind correctly on 45 of 46
prompts and changed 1 of 46 tier answers, one already at 0.28 confidence).
When its confidence reaches
`task_min_confidence`, each tier walked tries its candidates **strong at that
kind first**, in their listed order, then the rest; below the floor, or when
the call failed, the tier's own order serves. `prefer_native_api` then breaks
ties by the request's API: `anthropic/*` models first for Messages (Claude
Code), `openai/*` first for Responses, nothing for Chat Completions (every
family's second API). The catalog id's vendor prefix is the signal, because one
router provider commonly serves every family on every API. The decision records
`task`, `task_confidence`, `task_applied` and `picked_by` (`strength` or
`native_api` when a preference moved another model ahead of the tier's first
servable candidate; absent when the order decided). Strengths are the
administrator's claim; the routing report's kind-of-work × model table
(`task_models`) is the evidence to set them from.

**Follow-ups: corrections and stickiness.** On a request with earlier human
turns the same call also asks a Noul — "is the `request` a complaint,
correction or retry because an earlier answer was wrong, incomplete or did not
work?" — when the policy uses either follow-up setting below
(`escalate_on_correction`, or `sticky_min_context_tokens`, because a
correction must not stick); a policy with neither asks nothing new and routes
exactly as before (about 90 more input tokens; on eval5 it flagged 18/18 labelled follow-ups correctly paired with the
other two questions, flagged none of 46 new requests, left every kind-of-work
answer unchanged and changed 2 of 46 tier answers, both to the labelled tier).
At probability 0.5 or more the decision records `correction`. The router keeps
a **per-session memory** of routes (in process, 16384 sessions globally,
1024 per authenticated organization, 2 hours; organization-less requests instead
receive a separate 1024-entry bucket per authenticated user/API-key pair): the
session is the client's own id — the one the usage row records as
`client_session_id` (`X-Session-Id` and the other session headers, Claude
Code's `metadata.user_id` and, when the body has none, its `X-Claude-Code-Session-Id` header, Codex's `prompt_cache_key`) — else a hash of the
conversation's first human turn when it has at least 24 characters (a "hi"
opens too many conversations to name one), always scoped to organization,
user and API key. The memory holds the latest routed turn and the one before, so every
tool-loop request of a turn sees the same previous turn. With
`escalate_on_correction`, a correction starts at the tier above the one the
previous answer came from (the strongest stays the strongest) unless the
classifier already chose higher (`correction_escalated`). With
`sticky_min_context_tokens`, a turn whose estimate reaches it and whose tier is
the same as the previous turn's or cheaper stays on the previous model when it
still passes every check, because moving would forfeit that model's prompt
cache — a stronger tier still wins, and a correction never sticks. `sticky` is
set only where that changed the model the walk chose.
`count_tokens` calls and previews are no turn of any session; the preview takes
`previous_model` and `context_tokens` instead. A replica remembers only the
sessions it served, so a session spread over replicas loses the memory for a
turn, never correctness.

**Candidate walk.** From the chosen tier upward (stronger), then downward, the
first candidate that passes every check serves — within each tier in the order
the preferences above give:

| Rejection | When |
|---|---|
| `unavailable` | The id does not resolve to an active provider model on an active provider |
| `not_generative` | It resolves to a `jev` provider |
| `access_policy` | An enabled **block**-mode access policy on the subject's platform, org, team, user or API-key attach point refuses it (an observe-mode refusal dispatches and sets `access_policy_observed`) |
| `context_window` | The request estimate (body bytes / 4) exceeds the model's `token_limits.context_length` |
| `other_provider` | A continuation's conversation is held by another provider |

A candidate refused only for its window is kept as a last resort
(`context_window_ignored`), because bytes/4 overstates real tokens. No
candidate at all answers **403** when every candidate was refused by an access
policy and **503** otherwise; so does a failure to load the access policies —
the router fails closed rather than dispatch a model it cannot show is
permitted. Access policies are read by this walk only; direct model requests
still do not consult them.

Each core process caches a subject's access policies and an organization's
effective routing policy for 15 seconds, so a change reaches every replica
within 15 s. A routing policy saved through the admin API applies at once on the
replica that saved it. Candidate checks resolve through the 30 s resolution cache ([Resolution cache and the model gate](#resolution-cache-and-the-model-gate)), so a provider or provider model switched on or off elsewhere reaches them within 30 s.

| Reason | Tier used |
|---|---|
| `classified` | The classifier's choice, at or above the floor |
| `low_confidence_escalated` | One tier above the classifier's choice |
| `classifier_failed` | The fallback tier (error, timeout, an option that is not a tier) |
| `no_request_text` | The fallback tier (no human text in the body) |
| `classifier_skipped` | The fallback tier (`count_tokens` with no earlier classification of its turns) |
| `continuation` | The model that produced the previous response (Responses `previous_response_id`) |
| `correction_escalated` | One tier above the tier that gave the corrected answer (`escalate_on_correction`) |

**Record.** The decision is `token_usage.routing_decision.model_route`:
`requested`, `model`, `tier`, `classified_tier`, `reason`, `confidence`,
`probabilities`, `classifier`, `classifier_version` (the versioned model that
answered, e.g. `jev-1.13.0`), `classifier_latency_ms`,
`classifier_input_tokens`, `classifier_error`, `cached`, `coalesced`, `policy_scope`,
`policy_version`, `tier_rank` (the tier's position, 0 = cheapest), `task`,
`task_confidence`, `task_applied`, `picked_by`, `correction`,
`correction_probability`, `previous_model`, `previous_tier`,
`previous_tier_rank`, `sticky`, the
`rejected` candidates (at most 16), and `baseline_model` — what the request
would have run on had every request gone to the strongest tier: the model
itself when it did, otherwise that tier's first candidate that passes the
checks a pick applies (servable, permitted, fits the context window) — one the
request never reached is checked for it. Both writers of the usage row price
the request's own tokens at the baseline and add `baseline_cost_usd` (a decimal
string, `tokenusage/route_baseline.go`) when the baseline has a catalog price:
the analytics recorder when the served cost is a catalog price too (never a `byok_internal` row: an organization key's internal price would report its discount as a saving), and the
billing settlement when the row's charge is a capture's full rated figure — not
for a shadow observation, a release or a capture capped at its ceiling
(`billingsettle/route_baseline.go`). The `/v1/usage/*/requests` rows carry a
`model_route` summary (`requested`, `tier`, `classified_tier`, `reason`,
`confidence`, `cached`, `baseline_model`, `baseline_cost_usd`, `task`,
`picked_by`, `correction`, `previous_model`, `previous_tier`, `sticky`) and accept
`routed=true`, `route_tier` and `route_reason` filters; the response carries
`X-Tokamak-Routed-Model: <chosen id>`; the provider's body is unchanged.

**Routing report.** `GET <analytics surface>/routing` (every surface: `me`,
team, org member, org admin, platform; 92-day windows, `granularity=hour|day`)
reads the routing records of the scope and window in one `GROUPING SETS` scan
(`tokenusagerepo/routing_insights.go`, domain `routinginsights`):

| Section | What it says |
|---|---|
| `totals` | Routed requests and their share of `all_requests`, spend, **savings** (`baseline_cost_usd − baseline_spend_usd` over the `baseline_requests` whose both prices are known), error and truncation (`finish_reason` length/max_tokens) rates, escalations, fallbacks |
| `totals.classifier` | Calls (first decisions; a cached one made none), input tokens, p50/p95 latency, cost at the classifier's catalog price (null when unpriced), fallback / reused / escalated shares |
| `by_tier`, `by_model` | The same metrics per tier (ordered by `rank`, cheapest first) and per served model (top 25 by requests, the rest in `model_remainder`), with p50/p95 latency, TTFT and mean confidence |
| `series` | Requests, spend and baseline per bucket per tier |
| `reasons`, `confidence` | The decision reasons, and ten confidence buckets |
| `rejections` | Candidates passed over, by model, tier and reason (top 50) |
| `policies` | Each policy revision seen in the window, with first/last use — change markers for the series |
| `by_task`, `task_models` | The same metrics per classified kind of work (`""` = none), and per kind × served model with the share taken of the kind's own requests (top 120 pairs) |
| `picked_by` | How often a strength or the API preference, rather than the tier's order, chose the model |
| `totals.sessions` | Follow-up turns the correction question was asked on (first requests only: a cached tool-loop repeat is the same turn, and a turn whose human text exactly matches one already classified reuses that answer and is not counted either), corrections and their rate, how many had a remembered previous route, corrections escalated (each turn once, like the corrections), and requests kept on their model (`sticky`, with its share) |
| `by_previous_tier`, `by_previous_model` | Follow-ups and corrections charged to the route that answered the turn before — a high rate after a cheap tier is the sign it is sent work it cannot do |
| `recent_corrections` | The 20 latest corrected follow-ups (previous route → the one that served the correction, kind, probability, request id); only on surfaces with a `/requests` listing (`me`, org admin), `null` on the team, org-member and platform surfaces |

Apart from `recent_corrections` it is aggregates only, so the platform surface serves it too (one
organization's totals with `organization_id`); the rows behind a figure are the
`/requests` listing's, where the surface has one. Savings are a list-price
estimate: the same tokens at the baseline model, not what that model would
have produced. The customer app shows it as **Analytics › Auto routing**
(Advanced); the console shows the platform aggregate on **Models › Auto
router** and in **Usage analytics**.

Not in scope: learned or cost-model selection (the tier list is the only
selection input), USD budget ceilings (usage limits already cap spend), and a
shared session memory — each replica remembers its own sessions, so below
`sticky_min_context_tokens`, or on another replica, a new human message may land
on a different model and start a new provider-side prompt cache.

## Public endpoints

### `GET /v1/models`

`FindAllActiveProviders` → `ListActiveProviderByIDs`. A row is listed only when
the provider model is active, its provider is active and not deleted, and its
catalog (when it has one) is active and not deleted. The catalog check matters
because `PATCH /v1/admin/models/catalogs/*modelPublicId` with `active: false`
does not cascade to the catalog's provider models; only `bulk-toggle` does.
Two shapes, selected by the `X-PROVIDER-DATA` header:

| Header | Shape |
|---|---|
| `X-PROVIDER-DATA: true` | One row per provider model, plus `provider_id`, `provider_vendor`, `provider_name` |
| anything else | One row per merged canonical model |

Row: `id` is the canonical `vendor/model` key, `object: "model"`, `created` is
the provider model's creation time, `owned_by` is the provider display name,
plus `model_display_name`, `category`, `category_order_number`,
`model_order_number`. Rows with order number `0` sort last.

Both shapes also carry what a caller needs to choose and budget a model, when
the catalog knows it (each key is omitted otherwise, so the OpenAI shape is
unchanged for a bare row):

| Key | What |
|---|---|
| `pricing` | Decimal strings, never floats, derived by integer arithmetic from the catalog's micro-USD price lines. Per-token: `prompt`, `completion`, `input_cache_read`, `input_cache_write`; per-unit: `request`, `image`, `web_search`, `internal_reasoning`; `currency`; and `per_million_tokens` with the same token prices in USD per million, the unit the admin console prices in. |
| `context_length`, `max_completion_tokens` | From the provider model's token limits. |
| `max_input_tokens` | The same value as `context_length`, under the name Anthropic's model list and Claude Desktop's gateway discovery read: Cowork offers a model's 1M context only when it is at least 1,000,000. |
| `capabilities` | `thinking_mode`, `auto_mode`, `reasoning_efforts` from the provider model; `vision`, `tools`, `reasoning` from the catalog's Capabilities checkboxes (`supports_images`, `supports_tools`, `supports_reasoning`). Each is omitted when false; the block is present only when at least one is set. |
| `architecture` | `input_modalities`, `output_modalities` in OpenRouter's shape. Input is the catalog's declared list as written, extended by any modality Vision, Audio or Video Support implies; with no declared list, it is `text` followed by the modalities those flags imply. `text` is never added to a declared list, so an audio-only model stays audio-only. Omitted when the catalog declares nothing, so an unfilled catalog reads as unknown rather than text-only. Coding clients that configure per-model modalities (OpenCode's `modalities.input`) refuse image input without `image` here. |

A caller arriving from another gateway can read `pricing.prompt` the way it
did there; a human compares `per_million_tokens`; both come from the same
integers accounting charges.

An empty catalog returns **200 with an empty list, not 404** — OpenAI-compatible
clients treat 404 as a hard failure.

When the caller's organization has an enabled [auto-routing](#auto-routing-tokamakauto)
policy, both shapes end with a `tokamak/auto` row (`display_name`
"Tokamak Auto", `owned_by` "Tokamak"; the provider-data shape names provider
`tokamak`). Its `context_length` (and `max_input_tokens`) and `max_completion_tokens` are the
**smallest** among the policy's candidates, since any of them may serve the next
request; it carries no `pricing`.

### `GET /v1/models/catalogs/*modelPublicId`

Wildcard param so ids containing `/` work. Answers only for a catalog
`/v1/models` would list: 404 when the catalog is inactive or deleted, or when no
active provider model under an active provider serves it. Also 404 when the
catalog is `experimental` and the caller lacks the `experimental_models` feature
flag, or when `requires_feature_flag` is set and the caller lacks that flag.

When the catalog row has no `context_length`, the response carries the
**smallest** `token_limits.context_length` among those serving provider models,
the window `/v1/models` lists. tokamak-cli reads this endpoint first, so
without the fallback a NULL catalog window meant its 200k built-in for a 1M
model. The admin `GET /v1/admin/models/catalogs/*modelPublicId` returns the
stored value only, inactive catalogs included, so the console edits what is saved.

### `GET /v1/models/providers`

All active providers. Returns a **bare JSON array**, not the
`{object, data}` wrapper the swagger annotation claims. Each entry includes
`base_url`, `endpoints` and the **full `metadata` map** — so `provider_tier`
and the capability hints are visible to any authenticated caller.

## Admin endpoints

See [api.md](./api.md) for the full path list. Behavioural notes:

| Endpoint | Notes |
|---|---|
| `GET /v1/admin/models/catalogs` | Paginated `{data, total, limit}`; filters `status`, `is_moderated`, `active`, the `supports_*` booleans, `family` |
| `POST /v1/admin/models/catalogs/bulk-toggle` | Enables/disables **provider models** by catalog. Empty `catalog_ids` means all catalogs; `except_models` is capped at 1000 |
| `PATCH /v1/admin/models/catalogs/*modelPublicId` | Sets status `updated`; display-name changes cascade to provider models |
| `GET /v1/admin/models/provider-models` | Filters `provider_id`, `model_key`, `active`, `supports_images`, `search` |
| `POST /v1/admin/models/provider-models/bulk-toggle` | `{enable, provider_id?, except_models[]}` |
| `GET /v1/admin/models/aliases` | `{data[], total}` — every published alias; `shadowed` is true when a synced model now uses the alias as its id |
| `PUT /v1/admin/models/aliases/*modelPublicId` | `{alias}`; publishes or replaces the model's one alias. 400 bad shape, 404 unknown model, 409 collision |
| `DELETE /v1/admin/models/aliases/*modelPublicId` | 204; 404 when the model has no alias |
| `GET /v1/admin/providers` | Adds `model_count` and `model_active_count`; `?search=` is free-text |
| `POST /v1/admin/providers` | Rejects a duplicate vendor unless the existing provider's kind is `custom`. `selected_model_ids: []` skips sync entirely |
| `DELETE /v1/admin/providers/:providerPublicId` | 204 |
| `GET /v1/admin/models/router` | `{defaults, platform, organizations[]}` — every [auto-routing](#auto-routing-tokamakauto) policy plus the defaults a new one starts from (the three-tier template the evaluation used) |
| `PUT /v1/admin/models/router/platform` | Creates or replaces the platform default; 400 names the invalid field or the model that is not in the catalog |
| `PUT` / `DELETE /v1/admin/models/router/organizations/:organizationId` | One organization's override; 404 for an unknown organization, and for a DELETE with no override |
| `POST /v1/admin/models/router/preview` | `{prompt, earlier_prompts?, organization_id?, policy?, dialect?, previous_model?, context_tokens?}` → the decision, classifier call included, without forwarding, caching or session memory. `dialect` (`chat`, `messages`, `responses`) is what `prefer_native_api` orders by; `previous_model` and `context_tokens` stand in for a session's previous turn and size. `policy` previews a draft after the same checks a save makes |

## Byte-for-byte forwarding

Translating a request into Tokamak's own shape and back out was pure loss: it
dropped fields Tokamak did not model, and it cost a full parse/serialise round
trip on every token. There is no translating path left. Every request on the
three frozen dialects has its body forwarded to the selected provider
**byte-for-byte**, with only the two edits `RewriteBody` documents (the
provider's own model id, and `stream_options.include_usage` on a streaming
Chat Completions body).

Implementation: `handlers/passthrough/passthrough.go` (the decision + metering)
and `infra/inference/passthrough.go` + `passthrough_usage.go` (the forward + the
usage scanner).

### The body is parsed once

The model gate, traffic-guard, the dialect handler and `passthrough.Forward`
all read facts from the same captured body. Each fact is now read once per
request and shared through the gin context, keyed to the
captured buffer itself (a different buffer is always read afresh):

- the JSON-object check (`IsJSONObjectRequest`) and the body shape (model,
  stream, output bounds, `n`, and the client session usage metadata records;
  `ModelOfRequest`), used by the gate, the handler and `Forward`;
- the token-reservation parse (`trafficlimit.ReservationPlan`): traffic-guard
  plans on the captured body and `Forward` prices the body it sends from that
  plan. The model and `stream_options` rewrite touches none of the fields the
  plan reads, so the figure is exactly what a fresh estimate of the rewritten
  body gives; the byte length and multimodal markers are re-checked on the
  body sent.

The body sent upstream and every figure derived from it are unchanged; tests
pin each shared value against the function it replaced.

### No opt-in flag

There is no provider-level opt-in: no column, no config field, no metadata key
and no per-provider switch. Every provider is
forwarded to this way, on all three dialects, unconditionally — the three
handlers (`handlers/chat`, `handlers/messages`, `handlers/responses`) all call
`passthrough.Forward` directly rather than deciding whether to.

### What is forwarded

**Body**: the raw captured bytes, unmodified apart from the upstream `model`
substitution and, on a metered Chat Completions stream,
`stream_options.include_usage`. When the organization's guardrail policy masks
or cloaks a match, whole JSON string values are replaced and every other byte is
kept ([guardrails](./guardrails.md#on-the-request-path)). `Content-Length` is
recomputed to describe what is actually sent, not whatever the caller declared.

**URL**: `strings.TrimRight(selectedURL, "/") + "/" + strings.TrimLeft(path, "/")`,
where `path` is the dialect suffix only (`/messages`, `/chat/completions`,
`/responses`, `/systemone`) and the `/v1` comes from `base_url`.

**Headers stripped from the caller's request:**

| Group | Headers |
|---|---|
| Hop-by-hop | `Connection`, `Keep-Alive`, `Proxy-Authenticate`, `Proxy-Authorization`, `Te`, `Trailer`, `Transfer-Encoding`, `Upgrade` |
| Caller credentials | `Authorization`, `X-Api-Key`, `Cookie`, `X-Auth-Method` |
| Caller identity (set by core's auth middleware) | `X-Principal-Id`, `X-User-ID`, `X-User-Subject`, `X-User-Username`, `X-User-Email`, `X-Scopes`, and every `X-Tokamak-Authz-*` header |
| Tokamak client metadata (read by core for attribution, by no upstream) | `X-Tokamak-Launch-Id`, `X-Tokamak-Run-Id`, `X-Tokamak-Workload-Class`, `X-Client-Name`, `X-Tokamak-Tag`, `Tokamak-Tag`, `X-Tokamak-Capture` |
| Recomputed | `Content-Length` |

**Everything else is forwarded verbatim** — including `anthropic-version`,
`anthropic-beta`, `Accept`, `Content-Type` and unknown custom headers. Three
are kept on purpose. `X-Claude-Code-Session-Id` is kept because the upstream
relay uses it for
session affinity. The `anthropic-*` family is part of the Messages API.
`x-codex-turn-metadata` (Codex's installation id, git remote and commit) is
kept because the relay reads it, can scrub its identity fields, and forwards
it upstream. Stripping it here would change what the relay sends upstream. Its
privacy lever is Codex's own analytics setting or the relay's scrubbing.

**Headers added**: the provider credential, keyed per provider kind (or the
Claude Pool's chosen credential on an eligible Anthropic request — see
`domain/claudepool`). `Anthropic-Version: 2023-06-01` is added only if the
caller did not already send one.

**Response**: upstream headers are mirrored minus hop-by-hop, so SSE framing,
content type and rate-limit headers survive. The body is copied through a
`flushWriter` that flushes after every write, so SSE chunks are not buffered.

Every successful SSE response gets `X-Accel-Buffering: no`, compressed or
not, and even if the upstream sent its own value: that header was meant for
the upstream's proxy, not Tokamak's edge.

An SSE response sent as plain text (no `Content-Encoding`) also gets a
`: keep-alive` comment whenever the upstream has been silent for
`STREAM_KEEPALIVE_INTERVAL` (15s). The comment goes straight to the client,
only between events, and never reaches the usage scanner or the first-byte
time (`passthrough_keepalive.go`). A compressed stream gets none, because
plain text written into it would corrupt the client's decoder.

Timeouts:

- `STREAM_TIMEOUT` (3600s) bounds the whole exchange, including the drain
  after a client hangs up.
- `STREAM_IDLE_TIMEOUT` (300s) is armed when the request is sent. It ends an
  exchange whose upstream sent nothing for that long: no headers (a
  non-streaming answer included), then no body byte. Before headers the
  forward fails; after headers the row records `upstream_error`.

**Early commit** (`passthrough_commit.go`). Some upstreams send no response
headers until their first token, so there is nothing to keep alive. For a
streaming request (`PassthroughRequest.Stream`) on chat, messages or
responses, core waits `STREAM_EARLY_COMMIT_AFTER` (30s) for the upstream's
headers:

- **An upstream that answers inside the window** is relayed exactly as above,
  with its real status and headers. That includes every fast 429, 401 and
  400.
- **Past the window, core commits the stream itself.** It sends a `200`
  `text/event-stream` with Tokamak's own headers, one keep-alive at once, and
  more every interval.
- **When the upstream answers after the commit:**
  - an event stream is relayed as usual (decoded, if the provider
    compressed it);
  - an error status ends the stream with one error event in the dialect's
    own mid-stream error shape (`streamErrorEvent`), and the forward still
    returns the upstream's real status for the usage row;
  - a whole non-streaming answer (a provider that ignored `stream: true`) is
    re-sent as the stream the dialect would have produced
    (`synthesizeStream`, with the delta events clients render text from), so
    the client receives what the row charges for.
    If the body isn't that dialect's answer, the stream ends with an error
    event and the row keeps no usage evidence, so nothing is charged for an
    answer the client never got.
  - an encoding core cannot decode (it promised the client a plain stream)
    stops the upstream at once and ends the stream with an error event, not
    charged.
- **If no upstream status is ever obtained** (transport failure, idle timeout),
  the forward returns `CommittedStreamError`. `passthrough.Forward` records it
  like any failed forward (a 502 row, the reservation handed back), but
  renders nothing, because the client already has its answer.
- **The upstream's own response headers can't reach the client after a
  commit.** This covers its rate-limit headers and its request id. They stay
  on `usage.ResponseHeader` for the credential source. The usage row's
  `upstream_request_id` is the gateway id the client did see
  (`PassthroughUsage.EarlyCommitted`), so Insights still joins it to Claude
  Code's `api_request` event.

All three stream settings are read on every forward, so an admin edit applies
without a restart.

### The streaming usage scanner

`usageScanner` (`infra/inference/passthrough_usage.go`) sits on the tee side of
an `io.TeeReader`, so it sees exactly the bytes the client receives and cannot
alter them.

`Write` **never returns an error and never short-writes** — a short write would
make `io.Copy` abort and truncate the client's response.

Buffering is capped at 1 MiB:

| Mode | Strategy |
|---|---|
| Non-SSE | Keep the head; past the cap set `truncated`, and `Usage()` then returns empty rather than mis-parse a partial document |
| SSE (`Content-Type` contains `text/event-stream`) | Keep a sliding **tail**, compacted only past 2 MiB — eager trimming would be O(n²) in memmove |

Parsing: non-SSE unmarshals the whole buffer; SSE splits the tail on newlines,
keeps `data:` lines, skips blanks and `[DONE]`, and silently ignores unmarshal
failures (a truncated first line is expected once the tail window slides).

Fields read, all as `*int` so absent is distinguishable from zero:

| Dialect | Fields |
|---|---|
| Anthropic | `usage.input_tokens`, `usage.output_tokens`, `usage.cache_read_input_tokens`, `usage.cache_creation_input_tokens` and its TTL split `usage.cache_creation.ephemeral_5m_input_tokens` / `ephemeral_1h_input_tokens` (their sum stands in when the flat figure is absent), plus the nested `message.usage.*` from the `message_start` event |
| OpenAI Chat Completions | `usage.prompt_tokens`, `usage.completion_tokens`, `usage.prompt_tokens_details.cached_tokens` |
| OpenAI Responses | `response.usage.input_tokens`, `output_tokens`, `input_tokens_details.cached_tokens` |

`mergeWireUsage` keeps the **larger** of each counter across events, which is
how Anthropic's split stream reassembles — `input_tokens` arrives in
`message_start`, the final `output_tokens` in `message_delta`. `model` is
captured for observability and never used to rewrite anything.

`Found` is set only when a counter was actually seen. When a provider reports
nothing, `Forward` skips recording rather than writing a zero-token row that
would look measured.

### Fail-closed when the raw body was not captured

Forwarding needs the untouched request bytes, which only exist if the route ran
`middlewares.CaptureRawBody` before binding. The generating routes do:
`/v1/chat/completions`, `/v1/messages`, `/v1/responses`, and the id-addressed
`/v1/responses/:response_id` sub-resources (which pass `AllowEmptyBody: true`,
since a GET or DELETE has no body to require). `/v1/messages/count_tokens`
still forwards, and still needs the capture, even though it is never billed.

If the raw body is unavailable (and the route does not allow an empty one),
`Forward` returns `handled=false, err=nil`:

```go
raw, ok := middlewares.RawBody(c)
if !ok && !adm.AllowEmptyBody {
    log.Warn().
        Str("provider", provider.DisplayName).
        Str("path", path).
        Msg("[passthrough] no raw body captured; nothing to forward")
    return false, nil
}
```

There is no other path to fall back to any more: `handled=false` means the
caller (`handlers/chat`, `handlers/messages` or `handlers/responses`) renders
its own 500 and nothing was written to the response. "Fail-closed" here means
*closed against forwarding*: sending a body that was not captured would forward
an empty request upstream, which is worse than refusing the request outright.

`ok` is false in three cases: the route never called `CaptureRawBody`, the read
errored, or the body exceeded `MaxRawBodyBytes = 32 MiB`. An oversize body is
deliberately not rejected either — binding is left to produce the endpoint's own
error shape.

### Upstream failure

Once forwarding has started and `ForwardPassthrough` returns an error, `Forward`
returns `handled=true` with a `ForwardError` and writes nothing. Each caller
renders its own envelope with **HTTP 502**. `ForwardError.ClientMessage()` is
the fixed string `"upstream request failed"` — deliberately generic, because
`client.Do` failures surface as a `*url.Error` whose text embeds the provider's
internal scheme, host, IP and port. The real cause is logged server-side only.

### What is still recorded

Byte-for-byte forwarding does not mean unmetered. Usage-limit reservations
(spend caps) are taken and discharged the same as any other producer — see
`admitForward` in `handlers/passthrough/passthrough.go` — and request archives
(`handlers/passthrough/archive.go`) capture the forwarded request bytes and
the first `ArchiveCaptureBytes` of the provider's response for chat, messages
and responses alike, when archival is enabled. Token usage is recorded with
`Source = "proxy"` (or `"passthrough"` on a route without its own billing
classification) and `RoutingTarget` set to the provider's own model id. See
[usage-metering.md](./usage-metering.md).

## Vestigial

Verified dead. Do not build on these.

- **`exposed_models` / `exposed_model_targets` are DB-only.** Created by the
  baseline schema and referenced by no non-test Go file. The weighted public-model-exposure layer is not
  implemented; `/v1/models` reads `provider_models` directly.
- **The `models` table is orphaned.** `domain/model.go` and `dbschema/model.go`
  define the entity and both converters; nothing calls them and there is no
  repository.
- **Embeddings are metadata-only.** `ProviderCategoryEmbedding`,
  `MetadataKeyEmbeddingModel`, `MetadataKeyEmbeddingDim`,
  `FindActiveEmbeddingProvider`, `ModelCatalog.SupportsEmbeddings` and the
  `supports_embeddings` admin filter all survive, but there is no
  `/v1/embeddings` route and no embeddings client.

## Related

- Endpoint list and auth shapes: [api.md](./api.md)
- Pricing, cost and metering: [usage-metering.md](./usage-metering.md)
- Image generation providers: [media.md](./media.md)
- Self-hosted inference as a provider: [remote-llm-provider.md](./remote-llm-provider.md)
