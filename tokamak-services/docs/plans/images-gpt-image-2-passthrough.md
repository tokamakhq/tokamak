# Images API: forward to gpt-image-2, retire the z-image stack

> **Status:** implemented on branch `feat/images-gpt-image-2` (2026-10-03, supersedes the first attempt),
> one PR: core migration 000135, `handlers/image` rewritten over
> `passthrough.Forward`, the z-image stack and every `IMAGE_*` setting removed.
> Deviations from the plan below are noted inline in *italics*.

## Decision

`POST /v1/images/generations` becomes a byte-for-byte forward to the catalog
provider of the requested model, exactly as `/v1/chat/completions`,
`/v1/messages` and `/v1/responses` already are. Tokamak stops owning an image
product: no image-only provider kind, no default-image flags, no media upload
of the result, no fabricated token counts, no `IMAGE_*` feature switches. The
only image model in the catalog is `openai/gpt-image-2`, served by an
upstream relay provider, and nothing in core is
written for that one model: a second image model is one catalog row.

Why the current path has to go rather than be patched (observed 2026-10-03 on
`main` 4ef09294):

| Legacy behaviour | Where | Effect on `openai/gpt-image-2` |
|---|---|---|
| Provider chosen by a per-provider "default image" flag, never by `model` | `handlers/image/handler.go:524-553` | 404 unless an admin hand-creates an image-category provider |
| `model` sent upstream unchanged | `infra/inference/zimage_service.go:192-203` | The relay wants the bare id `gpt-image-2`; `openai/…` is model-not-found |
| Only prompt/size/n/response_format/model forwarded; `response_format` defaulted to `url` | `zimage_service.go:45-53,184-190` | gpt-image models reject `response_format`; `quality`, `background`, `output_format`, `moderation` dropped |
| Upstream 4xx typed as external and retried 3× | `zimage_service.go:384-395`, `handler.go:636-667` | every rejection costs three calls and surfaces as 500 |
| Usage invented as `len(prompt)/4` and `1000 × images` | `handler.go:901-921` | real `usage.input_tokens/output_tokens` discarded |
| Platform-wide `IMAGE_GENERATION_ENABLED=false` | `config/config.go:542` | the 400 customers see today |
| Result re-uploaded to media storage, `created_by` empty | `handler.go:836-881` | an unscoped public URL for every generation |

## Request path after the change

```
gateway (NoRoute fallback, inference class, 32 MiB body)
  → core /v1/images/generations
     RequireAuth → CaptureRawBody → modelgate (images added) → trafficguard
     → images handler
        model := shape.Model                          (parse-once, body untouched)
        pm, provider := resolver.SelectProviderModelForModelPublicID(model)
        passthrough.Forward(provider, "/images/generations", Admission{
            Classification: images producer, Source: "image",
            UpstreamModel: pm.ProviderOriginalModelID,      // "gpt-image-2"
            Images: shape.N (default 1), Dialect: images,
            Gate, Limits, Archive, …})
  → provider {base}/images/generations, body unchanged except `model`
  ← response relayed verbatim (b64_json + usage block from the provider)
```

One edit to the body, the one every dialect already has: `model` replaced by
the provider's own id. No default `response_format`, no size or quality
rewrite, no `n` clamp. A request whose `n` exceeds
`TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST` is **unboundable**, the same rule
passthrough applies to an over-cap `n` on chat: refused where the org's billing
mode refuses unbounded shapes, served where it bypasses.

### Code

Paths are `tokamak-services/services/core/internal/`.

1. **`handlers/passthrough`**
   - `Admission` gains `Images int64` and a dialect hint; `Forward` passes
     `Units.Images` to the gate when set and uses `billingceiling.DialectImages`.
   - `shapeOf` already reads `model` and `n`; make `n` available to the
     handler for the images estimate (today it is only used for `Choices`).
   - Settlement for a non-streaming images response: `Images = len(data)`,
     prompt/completion from the provider's `usage` block
     (`passthrough_usage.go` already decodes `input_tokens` / `output_tokens`;
     add `input_tokens_details.image_tokens` to the projection so analytics can
     show image-input tokens on edits).
   - `UsageKnown` for images is `len(data) > 0` (the evidence is the images),
     matching what `handlers/image/billing.go:343` does today.
2. **`handlers/image`** becomes a thin dialect handler like
   `handlers/responses`: `route.go` registers `/generations` and `/edits` with
   `CaptureRawBody`, `handler.go` resolves the model and calls
   `passthrough.Forward`. Delete `billing.go`, `billing_test.go`, the z-image
   retry loop, `convertToHTTPResponse`, `buildMediaURL`, `calculateUsage`,
   `resolveImageInput`/`downloadImage` (server-side fetch of caller URLs, an
   SSRF surface), and the `requests/image` + `responses/image` DTOs; the body
   is opaque bytes now.
3. **`/v1/images/edits`**: OpenAI defines it as `multipart/form-data`. Forward
   the multipart bytes unchanged with `model` rewritten in the form field
   (the relay converts multipart to JSON for its upstream itself). The
   handler reads `model` from the form without re-encoding the body. *Shipped
   in the same PR (`handlers/image/multipart.go`): the model part's value is
   spliced; boundary, headers and image parts are untouched.*
4. **`/v1/images/variations`**: remove the route. OpenAI serves variations for
   dall-e-2 only; gpt-image-2 has no variations endpoint. The gateway's NoRoute
   fallback gives a 404, which is the truthful answer.
5. **`handlers/modelgate`**: add `/v1/images/generations` and `/edits` to
   `DefaultDialects` so an unknown model is refused the same way as on chat
   and never reaches a forward.
6. **`domain/trafficlimit/tokens.go`**: an images body has no `max_tokens`, so
   every TPM-limited org gets `422 traffic_token_bound_required` today. Add a
   reservation plan for the images path: `n × tokensPerImage(quality)`.
   OpenAI publishes the per-image output-token figures for gpt-image models
   (1024² at low/medium/high); use those, defaulting to the high figure when
   `quality` is absent or `auto`. *Implemented with the largest published
   figures (1024×1536: low 408, medium 1584, high 6240) so every size is
   bounded; re-check when a new image model joins the catalog.*
7. **Delete the z-image stack**: `infra/inference/zimage_service.go`,
   `image_service.go`, the `ImageService` binding in
   `infra/infrastructure_provider.go:586-588` and `wire_gen.go`;
   `ProviderZImage` kind and `ProviderCategoryImage` (`domain/model/provider.go`,
   `provider_service.go` category defaults, `model_llmkey.go:269`,
   `infra/auth/apikey_cache.go`, `inferencemetrics/metrics.go`,
   `bootstrap/runtime/data_initializer.go:276`); `FindActiveImageProvider`,
   `FindDefaultImageGenerateProvider`, `FindDefaultImageEditProvider` and
   `MetadataKeyImageEditPath`.
8. **Config**: remove `IMAGE_GENERATION_ENABLED`, `IMAGE_GENERATION_TIMEOUT`,
   `IMAGE_DEFAULT_MODEL`, `IMAGE_DEFAULT_SIZE`, `IMAGE_MAX_N`,
   `IMAGE_DEFAULT_RESPONSE_FORMAT`, `IMAGE_DEFAULT_QUALITY`,
   `IMAGE_DEFAULT_STYLE`, `IMAGE_MEDIA_PRESIGN_TTL` from `config/config.go`,
   `domain/adminconfig/registry_overlay.go`, the `configenv` catalog
   (regenerate; drift check is in CI), `config/env.*.example`,
   `config/generated/core.env.example` and the three
   `config/deployment/*-core.json` lists. Keep
   `TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST`; it is the unboundable rule's cap.
   The forward timeout is the shared passthrough timeout.
9. **Migration** (`core`, next free number from `origin/main` at PR time, see
   the migration-order rule in the repository guide): drop
   `providers.default_provider_image_generate` and
   `providers.default_provider_image_edit`; delete `image_edit_path` from
   `providers.metadata`. Leave provider rows with `category = 'image'` for the
   operator to delete; nothing reads the category for routing after this.
10. **Admin console** (`tokamak-admin/src/components/admin/providers-management.tsx`):
    remove the Image category option, the Image Edit Path field and both
    "Default for Image …" checkboxes; drop the `IMAGE_GENERATION_ENABLED` key
    from `platform-settings-service.test.ts` (use another hot key).
    **Customer app**: `tokamak-web/src/stores/capabilities-store.ts`
    `imageGenerationEnabled` has no reader; remove it.
11. **Pricing**: `per_image` stays the billed unit (`billingceiling` requires
    `per_image` or `per_request` for `DialectImages`). The operator sets the
    `openai/gpt-image-2` line deliberately in the admin pricing UI;
    `scripts/ops/sync-model-pricing.py` keeps it as `None` because OpenRouter
    prices image output per token, and the script's `--image-tokens` note
    explains the conversion. Real token usage lands on `token_usage` for
    analytics; it is not what is charged.

### Catalog and rollout

1. On the Jan Router provider, add the provider model `openai/gpt-image-2`
   with `provider_original_model_id = gpt-image-2`, active, no alias. Callers
   keep sending `openai/gpt-image-2`; core rewrites it.
2. Set the `per_image` price. Until it exists, a band in ENFORCING/ENFORCED
   mode answers `422 not_safely_billable`; prod (billing DISABLED) serves and
   meters without a charge.
3. Stag first: one real generation with `response_format` absent, `n: 1`,
   `size: "1024x1024"`, then edits. Record the upstream `usage` block shape in
   `docs/reference/media.md` (whether the upstream returns
   `input_tokens_details.image_tokens`), which no source in the tree shows.
4. The relay: `disable-image-generation` is `false` everywhere we deploy, so
   its worker already serves `/v1/images/generations`.
   Nothing to change in the relay.

### Documentation

- Rewrite the "Image generation" section of
  `tokamak-services/docs/reference/media.md` (currently documents z-image as
  the only wired path) and the Images rows of `docs/reference/api.md`.
- New customer page `tokamak-docs/content/docs/images.mdx`: request,
  response, the `usage` block, the one-edit rule, the `n` cap, and that
  `response_format` is not accepted by gpt-image models (b64 only).
- `ARCHITECT.md` and `INDEX.md`: images are a passthrough dialect; remove the
  z-image mention. `docs/reference/generated-environment.md` regenerates.

### Tests

- `handlers/image`: fake forwarder; asserts the only body diff is `model`;
  404 on an unknown model; unboundable on `n` over the cap; settlement sees
  `Images = len(data)` and the provider's token counts; a provider 4xx is
  relayed once with no retry.
- `handlers/passthrough`: `Images` in `Admission` reaches the gate;
  `DialectImages` ceiling with a `per_image` line; refusal when the line is
  missing in ENFORCING.
- `domain/billingroute/conformance_test.go`: the images producers still
  resolve.
- `domain/trafficlimit`: images reservation plan by `n` and `quality`.
- `refusal_golden_test.go`: images now carry the OpenAI error envelope, not
  the flat shape (`refusaldialect/dialect.go:46-49` changes).
- Migration up/down test; `wire check`; catalog drift check.

### Validation

```
make -C tokamak-services fmt lint test
go test ./services/core/internal/handlers/image/... ./services/core/internal/handlers/passthrough/... ./services/core/internal/domain/trafficlimit/...
pnpm --filter @tokamak/admin exec tsc -b && pnpm --filter @tokamak/admin test
pnpm --filter @tokamak/web exec tsc -b && pnpm --filter @tokamak/web test
git diff --check
```

### Out of scope

Per-token image pricing (needs a unit the ceiling can bound before the call);
`/v1/images/variations`; mirroring generated images into Tokamak media
storage; BYOK for images (`orgcredential.Dialect` has no images value; add it
when an org asks).
