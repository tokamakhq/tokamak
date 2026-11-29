# Media and Images

File ingest and serving, and the Images API passthrough.

Paths are relative to `services/core/internal/`. Everything here is core-owned —
the gateway classifies media/files as authenticated upload traffic and images as
inference traffic. Core enforces media ownership after gateway authentication.

## Media objects

`domain/media/` — `model.go`, `service.go` and typed ingest errors in `errors.go`.

### The entity

`media.MediaObject`:

| Field | Type | JSON |
|---|---|---|
| `ID` | string | `id` |
| `OrganizationID`, `OwnerID` | int64 | `organization_id`, `owner_id` |
| `StorageProvider` | string | `storage_provider` |
| `StorageKey` | string | `storage_key` |
| `MimeType` | string | `mime` |
| `Bytes` | int64 | `bytes` |
| `Sha256` | string | `sha256` |
| `CreatedBy` | string | `created_by` |
| `RetentionUntil` | time.Time | `retention_until` |
| `CreatedAt`, `UpdatedAt` | time.Time | — |

Table `media_objects` (`infra/database/dbschema/media_object.go`), repository
`infra/database/repository/mediarepo/`.

**There are no statuses.** No state machine, no soft delete. (Statuses exist
only on documents — see below.)

### IDs, ownership and deduplication

IDs are `jan_` plus a lowercase ULID generated with `crypto/rand`, safe for
concurrent creation. An ID is an identifier, never an access credential.

Every upload, read, metadata lookup and deduplication lookup is scoped to the
verified principal ID and its organization. The JSON/form `user_id` is ignored;
`CreatedBy` records the verified principal instead. A different user in the same
organization cannot read the object; neither can the same user acting in another
organization. Scope uses the authenticated session organization or the API key's
bound organization. Caller-supplied organization/team/project IDs never select
media scope; an authenticated principal without an organization is refused.

The supported gateway/auth path relies on the core-to-auth organization mirror
preserving core `organizations.id`: auth's `repository/postgres/org_sync.go`
and `infrastructure/database/backfill.go` insert that supplied ID unchanged.
Session validation reads the stored active organization; API-key validation
prefers the key's bound organization (legacy unbound keys fall back to the owner's
active organization). Gateway delegation and core verification preserve that
numeric ID. This is a current source invariant, not proof that historical or
custom identity stores are aligned; operators must verify that alignment before
rollout. Numeric scope IDs are never substitutes for the opaque billing subject.

For owners, auth resolves a personal API key to its user and an agent key to its
service account's backing user (`principal_user_id`), not the creator or key ID.
Core's `RequireAuth` resolves that delegated ID against core `users`, explicitly
provisions missing supported delegated users at the same ID, and writes the
resolved core user ID into `AuthorizedRequest` before media runs. Existing rows
are accepted by numeric ID; this is not a cross-store identity comparison.
There is **no automated identity-alignment preflight**: operators must check
historical/custom stores for mismatched IDs before rollout. A foreign key proves
that a row exists, not that the two stores associate it with the same identity.

Migration `000141_media_owner_scope` adds the scope columns and replaces the
global hash uniqueness index with a scoped lookup index. Existing rows remain
unscoped and inaccessible: historical `created_by` values were caller-controlled
and cannot justify a backfill. Operators may recover old objects only through
a separately reviewed provenance-based procedure. Concurrent identical uploads
may create separate objects; dedup is an optimization, not authorization.

### MIME, size and retention

MIME is sniffed from bytes with `mimetype.Detect`. Filename/detected extensions
still choose the object suffix. All content types can be stored, but downloads
use attachment, nosniff and sandbox headers, with `Cache-Control: private, no-store`.

`MEDIA_MAX_BYTES` (default 50 MB) bounds file data; handlers also bound JSON and
multipart bodies before decoding. Empty files are rejected. Remote responses
are limited after HTTP decompression and governed by `MEDIA_REMOTE_FETCH_TIMEOUT`.

`MEDIA_RETENTION_DAYS` defaults to 30 and must be between 1 and 106751 days
(inclusive, the largest whole-day interval representable by Go's `time.Duration`).
Core refuses to start with zero, negative or overflowing values rather than
accepting uploads that immediately expire or silently changing the requested
retention policy.

Reads require `retention_until > now()`. Deduplication selects the same owner's
and organization's matching hash with the latest retention deadline and reuses
it only when **more than one hour** remains. This leaves a useful window for
immediate use and retries rather than returning a nearly expired ID. A dedup hit
keeps its original deadline; it does not promise a fresh full retention period.
With an hour or less remaining, ingest uploads a new object with a new ID/storage
key and the full `MEDIA_RETENTION_DAYS` (default 30) measured after upload. The
old copy's deadline and read access are unchanged. The non-unique scoped index
from `000141` permits these copies without a schema change. There is still no
storage reaper: expiry prevents serving but does not physically delete bytes.

### URLs and compatibility

Returned URLs point to the authenticated `/v1/media/public/:mediaId` compatibility
alias under `MEDIA_PUBLIC_URL` (relative to the current origin if unset).
Despite its historical name, this alias requires the same owner and organization
as other reads, in both gateway and core. Core registers it in the protected
media group, after authentication populates the principal and `AuthorizedRequest`;
it is not part of the public/root route group. `MEDIA_PROXY_DOWNLOAD=false`
returns this owner-protected URL rather than bytes on the normal read endpoint.

Raw public S3 URLs are no longer emitted, even when `MEDIA_S3_URL_ENABLED` is set.
`MEDIA_S3_PUBLIC_ENDPOINT` and `MEDIA_S3_PRESIGN_TTL` do not grant read access.
There is no anonymous sharing or signing/presigning implementation in media.
Workflows requiring third-party access must not rely on guessed IDs or public
buckets; explicit, expiring sharing requires a separate reviewed feature.

**Deployment requirement:** keep media buckets/local directories private and
purge old public CDN caches. Application authorization cannot revoke previously
published object URLs or external one-year caches. Deploy migration and all core
replicas together; old binaries do not enforce the new scope. The migration's
down file is intentionally a no-op, so rollback cannot silently discard ownership.
Use a forward fix, not an old media-serving binary, after deployment.

## Media endpoints

`handlers/media/` — `handler.go`, `route.go`.

| Method | Path | Handler | Auth |
|---|---|---|---|
| POST | `/v1/media` | `Ingest` | auth-only |
| POST | `/v1/media/upload` | `DirectUpload` | auth-only |
| GET | `/v1/media/:mediaId` | `Proxy` | auth-only |
| GET | `/v1/media/:mediaId/metadata` | `GetMetadata` | auth-only |
| POST | `/v1/files` | `DirectUpload` — **same function** | auth-only |
| GET | `/v1/files/:mediaId` | `Proxy` — **same function** | auth-only |
| GET | `/v1/media/public/:mediaId` | `PublicServe` | authenticated owner + organization |

### `POST /v1/media` — JSON, pull model

```json
{
  "source": {
    "type": "data_url" | "remote_url",
    "data_url": "data:image/png;base64,...",
    "url": "https://..."
  },
  "filename": "x.png",
  "user_id": "..."
}
```

Type aliases: `data_url` / `datauri` / `dataurl`, and `remote_url` /
`remoteuri` / `remote`. A data URL must contain `;base64` or it is rejected.

The `remote_url` form uses an injected infrastructure fetcher. Only HTTP(S)
URLs without credentials/fragments are accepted. A connection-time address guard
blocks loopback, private, link-local and reserved destinations (including mapped
IPv6/NAT64/6to4 private addresses). DNS resolution cannot bypass the dial guard;
environment proxies and redirects are disabled. Non-2xx responses are refused.

### `POST /v1/media/upload` and `POST /v1/files` — multipart, push model

Form file field `file` is required. Any `user_id` form field is ignored. The
handler reads at most the configured file limit plus one byte, re-encodes it as
a data URL, and calls the scoped ingest path. Multipart temporary files are cleaned.

`/v1/files` is an OpenAI-compatibility alias and an **incomplete** one: there is
no `GET /v1/files` list, no `DELETE /v1/files/:id`, no
`GET /v1/files/:id/content`, the POST does not accept OpenAI's `purpose` field,
and it does not return an OpenAI `File` object.

### Response

```json
{"id": "jan_...", "mime": "image/png", "bytes": 12345, "deduped": false, "url": "https://..."}
```

### Ingest failures and diagnostics

The shared ingest path behind all three POST endpoints distinguishes caller
refusals from operational failures:

| Status | Meaning |
|---|---|
| 400 | Invalid source/data URL, empty or oversized content, prohibited remote destination or redirect |
| 500 | Deduplication lookup, storage upload or metadata persistence failed; remote fetching is unconfigured or failed unexpectedly |
| 502 | Remote dependency failed to connect/respond/read, or returned a non-2xx status other than a refused redirect |

The existing early request-body/form validation errors stay 400; the explicit
multipart file-size refusal stays 413. Missing owner/organization scope remains
403, before ingest runs. These statuses do not change the successful response.

Shared ingest failures retain the generic top-level `error` string and add the
standard diagnostic envelope:

```json
{"error":"failed to ingest media","message":"failed to ingest media","code":"<error UUID>","request_id":"<request ID>"}
```

`code` is a unique failure UUID (preserved from a typed dependency error when
available), not an HTTP status or stable error category. `request_id` matches
core's request-ID middleware/header. A structured diagnostic records that pair,
a fixed operation (`validate`, `lookup`, `upload`, `create` or `remote_fetch`) and
error category. Caller refusals log at warning level; operational failures log
at error level. Submitted URLs, data URLs, filenames, bodies and raw dependency
messages/causes are excluded from both these diagnostics and the response.
Earlier handler validation and read errors retain their bare `{"error": ...}`
shape.

### Reads

`GET /v1/media/:mediaId` branches on `MEDIA_PROXY_DOWNLOAD` (default true):
true streams the bytes, false returns `{"url": "..."}` instead.

`GET /v1/media/:mediaId/metadata` returns `{id, url, content_type, size}`.

`GET /v1/media/public/:mediaId` serves raw bytes only to the authenticated owner
in the correct organization, with `Cache-Control: private, no-store`.

`/v1/files/:mediaId` is byte-identical to `/v1/media/:mediaId` — same handler,
same policy, same middleware.

## Storage backends

`infra/storage/` — three files. Two implement `media.Storage`
(`Upload`, `Download`); the third belongs to the archive subsystem.

| File | Role |
|---|---|
| `s3_storage.go` | `S3Storage` — media backend |
| `local_storage.go` | `LocalStorage` — media backend |
| `archive_s3_storage.go` | Request/response archives, **not** media |

**`S3Storage`** uses AWS SDK v2 and works against any S3-compatible endpoint
(custom `EndpointResolverWithOptions` plus `UsePathStyle`). OTEL-instrumented
via `otelaws.AppendMiddlewares`. `Health()` is a `HeadBucket`. No presigner.

**`LocalStorage`** is a plain filesystem: `os.MkdirAll(basePath, 0755)` at
construction, `filepath.Join(basePath, filepath.FromSlash(key))` per object.
`Download` infers the content type from the extension (jpg/jpeg, png, gif, webp,
bmp, tiff/tif, pdf, else `application/octet-stream`). `Health()` writes and
removes `.health_check`. It has no `..` traversal guard — safe only because keys
are always server-generated.

### Selection

```go
if cfg.IsMediaLocalStorage() { return storage.NewLocalStorage(...) }
return storage.NewS3Storage(...)
```

`IsMediaLocalStorage()` is `strings.ToLower(strings.TrimSpace(MediaStorageBackend)) == "local"`.
**The default is S3**; anything that is not exactly `local` falls through to it.

Both backends **fail soft at construction and hard at first use**. Missing
config logs a warning, sets `disabled = true`, and returns a non-nil object
whose every operation returns a sentinel:

- `"media storage backend is not configured; set MEDIA_S3_* to enable uploads"`
- `"local storage is not configured; set MEDIA_LOCAL_STORAGE_PATH to enable"`

`Health()` returns nil while disabled, so the service boots and reports healthy
with completely broken media.

### Object keys

One construction site, `domain/media/service.go`:

```go
key := fmt.Sprintf("files/%s.%s", id, ext)
```

A flat `files/` prefix — no date, user or org sharding, and no configurable
prefix.

`StorageProvider` is hardcoded to the literal `"s3"` **even when the local
backend is active**, so the persisted column misreports on local deployments.

Environment variables are listed in [env.md](./generated-environment.md#core).
`MEDIA_LOCAL_STORAGE_BASE_URL` is stored on `LocalStorage.baseURL` and logged,
but never used to build a URL. Returned URLs always use the authenticated media
handler, never the raw storage endpoint.

## Images API

`handlers/image/` — `route.go`, `handler.go`, `multipart.go`.

| Method | Path | Handler |
|---|---|---|
| POST | `/v1/images/generations` | `Generate` |
| POST | `/v1/images/edits` | `Edit` |

Both are `auth-only` with `RequireAuth`, inference key class at the gateway.
There is no `/v1/images/variations`: OpenAI serves variations for dall-e-2
only, the catalog carries no such model, and the gateway's `NoRoute` 404 is
the truthful answer.

### A passthrough dialect

The Images API is forwarded byte-for-byte to the catalog provider of the
requested model, exactly as `/v1/chat/completions`, `/v1/messages` and
`/v1/responses` are (`passthrough.Forward`):

1. `model` is read from the body (the JSON object for generations; OpenAI's
   `multipart/form-data` form for edits, recognised by its boundary line) and
   resolved with `SelectProviderModelForModelPublicID`. Aliases resolve; an
   unknown or inactive model is 404 `model_not_found`, and the model gate
   (`handlers/modelgate`) answers it without a traffic-guard transaction.
2. The body goes out unchanged except for `model`, which becomes the
   provider's own id (`provider_original_model_id`, e.g. `gpt-image-2` for
   `openai/gpt-image-2`). For the multipart form the `model` field's value is
   spliced in place (`rewriteMultipartModel`); the boundary, the image parts,
   the mask and every other byte are the caller's.
3. The provider's answer is relayed unchanged: its `data[]` (gpt-image models
   return `b64_json`), its `usage` block, its error shapes. Nothing is uploaded
   to media storage and no token count is invented.

Tokamak owns no image product: there is no image-only provider kind, no
default-image provider flag and no `IMAGE_*` setting. A second image model is one catalog row.

### What the handler reads from the body

Only what bounds the cost: `model`, `n` (1 when absent; a value outside
1–128 is 400) and `quality`. `trafficlimit.ParseImageRequest` reads both
shapes; the image parts of an edit count no text.

### Admission and metering

- **Price unit.** `passthrough.Admission.Images` makes the credit gate price
  `billingceiling.DialectImages`: the catalog's `per_image` / `per_request`
  lines for the declared count, no output-token bound. A model with neither
  line is unboundable, which an organization in ENFORCING/ENFORCED mode sees
  as `422 not_safely_billable` and a DISABLED/SHADOW one as nothing.
- **`n` over the cap.** `TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST` (default 10)
  is the most one request may ask for. The body is the customer's, so a
  larger `n` is not clamped: it is unboundable, with the same consequences.
- **Settlement.** The usage scanner counts the top-level `data[]` of the
  provider's JSON answer (`PassthroughUsage.Images`) and the settlement rates
  that count; a response carrying images is evidence whether or not the
  upstream sent a `usage` block. Token figures on the row are the provider's
  own (`usage.input_tokens` / `output_tokens`) or zero. The row's `source` is
  `image`, its `provider` the serving provider, its `model` the catalog id.
- **Traffic limits.** An image body has no `max_tokens`, so under a TPM policy
  it would be refused as unbounded. `trafficlimit.ImagesTokenReservation`
  bounds it instead: the text bytes plus `n × ImageOutputTokens(quality)`
  (OpenAI's largest published per-image output counts: low 408, medium 1584,
  high/auto 6240). Traffic-guard admits the multipart edits form on this
  estimator; every other non-JSON generation stays unbounded.
- **Guardrails, capture, archive.** The same hooks every forward gets. A JSON
  generation's `prompt` is screened as a user span. The multipart form is not
  JSON, so the handler shows guardrails a projection — `{"model","prompt"}`
  built from the form (`passthrough.Admission.Screen`, `multipartScreen`) —
  and splices a masked or cloaked prompt back into the form's `prompt` part;
  a block or a fail-closed refusal is written by the hook as for JSON.
- **Boundary.** The edits form is parsed, bounded and rewritten with the
  boundary the `Content-Type` header declares — the one the upstream parses
  with. The body's own first line is never consulted.

### Errors

The handler's own errors (no body, no model, unknown model, a count it cannot
read) are OpenAI's `{"error":{"message","type","code"}}`. Admission refusals
(credit gate, usage limits, traffic-guard) are written in the OpenAI dialect
too, unconditionally: the Images API is not a frozen route and its clients
are the OpenAI SDKs (`refusaldialect.ForPath`). Provider errors are relayed as
the provider sent them, once; there is no retry.

## Vestigial

- **`MEDIA_S3_PRESIGN_TTL`**, **`MEDIA_S3_URL_ENABLED`** and
  **`MEDIA_S3_PUBLIC_ENDPOINT`** do not enable public serving.
- **`MEDIA_LOCAL_STORAGE_BASE_URL`** is stored and logged, never used to build
  a URL (see Storage backends).

`handlers/media`, `handlers/image`, `domain/media` and `infra/storage` contain
no MCP image tools, visual rendering, or image provider client of Tokamak's own.

## Operational notes

1. Existing unscoped objects are quarantined; never infer ownership from the old user_id.
2. Public buckets/CDNs must be made private/purged by the operator before rollout.
3. Retention is enforced on reads, but physical deletion remains an operational task.
4. Remote ingestion cannot contact private endpoints or follow redirects.
5. Both storage backends still boot healthy while disabled and fail at first use.
6. Bounded uploads still buffer and base64-encode content; size concurrent uploads appropriately.
7. Shared ingest failures carry UUID/request diagnostics and distinguish 4xx refusals
   from 5xx operational faults; early validation and read errors retain their bare shape.
8. Inference passthrough does not follow upstream redirects, preventing server-side
   replay of provider credentials and prompts to another origin. Before early stream
   commitment, it preserves the upstream 3xx status, `Location` header and body rather
   than converting them to a 502. This deliberately preserves the passthrough response
   contract; it does not prevent a downstream client from following the redirect.
   After early stream commitment, the existing 200/SSE response cannot change status
   or headers; a late non-stream response uses the existing stream-synthesis path
   (an ordinary redirect body produces an SSE error). Resty provider model-listing
   clients (stored-key discovery and explicit-key previews) also stop at the initial
   response without following redirects. Model listing rejects 3xx as an upstream
   failure, not an empty catalog, so sync cannot deactivate models on a redirect.
   Ordinary successful listings and upstream 4xx/5xx handling are unchanged. Before rollout,
   operators must verify that every configured provider endpoint is its final
   official URL, not a redirecting alias.
   That deployed configuration check has not been performed as part of this source change.

## Related

- Endpoint list: [api.md](./api.md)
- `MEDIA_*`: [env.md](./env.md)
- Image models in the catalog and their `per_image` price: [models.md](./models.md)
