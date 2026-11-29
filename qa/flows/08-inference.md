# Inference through the gateway

The product's core path: a key calls a model and is billed for it. Every
expectation is about the contract — status, shape, token accounting, stream
framing — never about what the model wrote, so a run is deterministic while
still calling a real model. Each request asks `E2E_INFERENCE_MODEL` (a cheap
model the environment names) for at most 16 tokens.

## Seed

- An owner (or admin) inference key, `E2E_API_KEY`.
- Optionally a key of an existing agent in the same organization,
  `E2E_AGENT_API_KEY`; without it scenario 6 reports skipped.
- `E2E_INFERENCE_MODEL`; without it every scenario reports skipped.

### 1. A chat completion is answered and accounted

**Steps:**
1. `POST /v1/chat/completions` with one user message and `max_tokens: 16`.

**Expected results:**
- 200, JSON, with `x-request-id` and `x-tokamak-execution-id` headers.
- `object: chat.completion`, a non-empty `id`, and a served `model` that is not
  the placeholder `model` (what a retired upstream stub answers with).
- The first choice is the assistant's, has text and a `finish_reason`.
- `usage.prompt_tokens` and `usage.completion_tokens` are both above zero.

### 2. A streamed chat completion is framed as server-sent events

**Steps:**
1. The same request with `stream: true` and `stream_options.include_usage`.

**Expected results:**
- 200, `text/event-stream`, more than one event, the last one `[DONE]`.
- Every other event is a `chat.completion.chunk`; none carries an `error`.
- The deltas join into non-empty text; a usage chunk reports completion tokens.

### 3. The Anthropic Messages API answers, plain and streamed

**Steps:**
1. `POST /v1/messages` with `anthropic-version: 2023-06-01`.
2. The same with `stream: true`.

**Expected results:**
- 200, `type: message`, `role: assistant`, a `text` block with text, a
  `stop_reason`, input and output tokens above zero.
- The stream opens with `message_start`, closes with `message_stop`, carries a
  `content_block_delta` and no `error` event.

### 4. The Responses API answers with a completed response

**Steps:**
1. `POST /v1/responses` with `input` and `max_output_tokens: 16`.

**Expected results:**
- 200, `object: response`, `status: completed`, `error` null, an
  `output_text` part with text, output tokens above zero.

### 5. The key also authenticates as `x-api-key`

**Steps:**
1. Scenario 1 with the key in `x-api-key` and no `Authorization` header.

**Expected results:**
- The same completion as scenario 1.

### 6. An agent key calls models as the agent and reaches no account route

**Steps:**
1. With `E2E_AGENT_API_KEY`, `GET /v1/me/identity`.
2. Scenario 1 as the agent.
3. `GET /v1/me/organizations`, `/auth/api-keys`, `/v1/admin/active-org/members`.

**Expected results:**
- The identity is `auth_method: api_key` with a `service_account_id` (`sa_…`)
  and is never a platform administrator.
- The completion satisfies scenario 1.
- Every account route answers 403.

### 7. Refusals are typed

**Steps:**
1. `POST /v1/chat/completions` with no credential; with a key that does not
   exist; with no `model`; with a model nobody serves.

**Expected results:**
- 401, 401, 400 and 404 respectively, each a JSON body naming an `error`.
