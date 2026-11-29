# Bring your own key: end-to-end walks

Two walks, one stack. Both run against `compose.byok-dev.yml`, which adds `byokstub`
(`tests/cmd/byokstub`) as a fake Anthropic and OpenAI and points core's
`TOKAMAK_BYOK_ENDPOINT_OVERRIDES` at it. No real provider account is involved.

```bash
make -C infra/docker/tokamak up-byok-dev
```

| Walk | What it proves | Run |
|---|---|---|
| `walk.sh` | The API contract: flag off → `byok_disabled`, discover, create, serve on `/v1/messages`, `/v1/chat/completions` and `/v1/responses`, a stored response retrieved and deleted through the key, a custom mapping and a model-not-found 404 switching only that mapping off, a budget that leaves key traffic out and then counts it (429), the internal price on the usage row, zero wallet calls, a repeated 403 denies one mapping, 401 auto-disables, fallback, rotation, `org_only` → 503, deletes (owner and console, also with BYOK off) erase the secret | `make -C tokamak-services test-e2e-byok` |
| `ui-walk.mjs` | The same zero-to-one path through the customer app and the console, in a fresh demo organization, and the capture of the customer-guide screenshots | see the file header |

`walk.sh` reads:

- `GW` (default `http://localhost:8080`)
- `ORG_ID`: an existing organization to walk in. Omitted, the walk creates a fresh one and archives it
  at the end, so it never changes a real organization.
- `STUB` (default `http://localhost:9877`)
- `DB_CONTAINER` and `DB_SCHEMA` (default `llm_api`) for the usage-row checks
- `FALLBACK_PROVIDER`: the public id of a platform provider whose base URL is byokstub and whose key
  contains `-platform` (for example `sk-proj-test-good-platform`). The fallback legs are skipped
  without it, because the fallback must land on Tokamak capacity that answers.

## Catalog prerequisites

The walk reads the platform catalog, so a fresh database needs these **priced** models first (a
provider-model row with no price lines, which a model sync creates by default, is not enough):
`anthropic/claude-sonnet-5` (list $2/M input, $10/M output, $0.2/M cache read, the figures
the walk asserts), `anthropic/claude-opus-5-5`, `anthropic/claude-haiku-4-5-20251001`,
`anthropic/claude-fable-5` and `openai/gpt-6-sol`. Register a platform provider pointed at byokstub
(`http://byokstub:9877/v1`, a key containing `-platform`, for example `sk-ant-test-good-platform-1`),
sync those models, price them through the model catalog admin API, and pass that provider's public id
as `FALLBACK_PROVIDER`. A provider vendor can be registered only once per stack, so a stack that
already has an `openai` provider needs another vendor (for example `groq`) for the OpenAI-shaped model.
On a stack with a non-default gateway or database container set `GW`, `STUB` and `DB_CONTAINER`.

## Stub keys

| Key contains | Answer |
|---|---|
| `-test-good` | 200 with fixed usage |
| `-test-revoked` | 401 |
| `-test-ratelimited` | 429 with `Retry-After: 5` |
| `-test-5xx` | 500 |
| `-test-slow` (with `-test-good`) | 200 after 2 s |

- `claude-fable-5` answers 403 for every organization key. A key containing `-platform` may use it,
  so Tokamak can serve the model the organization's key cannot.
- A model starting `retired-` answers 404 model-not-found (Anthropic `not_found_error`, OpenAI
  `model_not_found`), as a retired snapshot does.
- A Responses create with `store` on is kept per key, and `GET`/`DELETE /v1/responses/{id}` answer it
  only for the key that created it.
- `POST /_stub/revoke {"key": "…"}` makes a good key answer 401 from then on.
- `POST /_stub/reset` forgets every revocation.

## Screenshots

`ui-walk.mjs` writes JPEGs and a `captures.json` to `--out`. The BYOK guides currently
publish no screenshots; recapture into `tokamak-docs/public/images/guides/byok/` from the local fixture, following
`tokamak-docs/VISUALS.md`.

- Run it in a fresh organization; the default name is **Acme Robotics**. Before a rerun, archive the
  previous run's organization so the name stays unique.
- The console overview lists every organization on the deployment. The walk narrows that one
  response to the demo organization in the browser before it renders, and fails if any other row
  remains.
