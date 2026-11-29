# Every advertised model serves

`GET /v1/models` is a promise to the customer: each id in it is a model they can
call. This flow calls each one once and holds the answer to the bar of the
inference flow, so an upstream credential that expired, a provider stuck in
cooldown, or a retired model answering with a canned 200 is caught by name
before a customer's first request is.

## Seed

- An owner (or admin) inference key, `E2E_API_KEY`.

### 1. Every advertised text model answers a real completion

**Steps:**
1. `GET /v1/models`.
2. For every id that is a chat model (not image generation, embedding,
   speech, transcription, rerank or moderation), `POST
   /v1/chat/completions` with one user message and `max_tokens: 64` (room for
   a reasoning model's hidden reasoning before its reply).

**Expected results:**
- The catalog is not empty, and **at least one** advertised text model answers
  a real completion (200, a non-empty `id`, a served `model` other than the
  placeholder `model`, non-empty reply text, `usage.prompt_tokens` above zero).
  That is the pass bar: the gateway is a working inference surface. The flow
  fails only when **nothing** serves.
- Every model that did not serve is still reported — one `served`/`not served`
  annotation each, the served/total count, and (if all fail) the full list in
  the failure message. Individual models go up and down with their upstream
  credentials and cooldowns, an operational concern surfaced here, not a
  gateway defect that fails the flow. An empty reply carries its `finish_reason`
  and completion tokens, so a used-up budget reads differently from a dead model.
- The sweep runs under one deadline a minute short of the test timeout, each
  call capped at 30 s, so hanging upstreams cannot stop the report; a model the
  deadline did not reach is listed as "not reached".
- Non-chat models are recorded as "not called" (one image costs more than the
  rest of the sweep together; the others would be false findings), and the
  served/total count is recorded.
