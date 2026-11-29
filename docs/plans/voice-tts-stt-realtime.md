# Voice: OpenAI Realtime (WebSocket, WebRTC) and transcription through Tokamak

> **Status: Delivered, 2026-11-02, before the open-source cut** (revision 7). All six APIs in
> [Supported APIs](#supported-apis) ship in one release inside core; the reference is
> [tokamak-services/docs/reference/voice.md](../../tokamak-services/docs/reference/voice.md) and
> the customer guides are `tokamak-docs/content/docs/developers/api-reference/{audio,realtime}.mdx`.
> Differences from revision 6, decided during implementation:
>
> - Transcription is priced with a new `per_1k_audio_input_seconds` unit (micro-USD per 1,000
>   seconds) rather than a token unit, because `gpt-transcribe` reports `usage.type=duration`.
> - The browser client secret is `tkrt_` + the gateway's own 60-second core-access delegation
>   token, verified by the gateway and consumed once from the realtime store in core; it is not an
>   OpenAI client secret, so no upstream secret reaches the browser.
> - A WebRTC call's sideband control channel attaches without waiting for a first event (OpenAI
>   sends no `session.created` on attach), and its lease/sweeper re-attaches it after a core
>   restart.
> - An organization with a guardrail policy is refused (403 `guardrail_policy_unsupported`)
>   instead of being relayed unscreened.
> - A `response.create` sent by a browser over the WebRTC data channel is admitted when core sees
>   its `response.created` on the control channel (it cannot be held before it starts); every
>   server-VAD turn is still started by core after admission.
> - `response_format=srt`/`vtt` are refused (no usage); `text` is served by asking for JSON.
> - A transcription's admission bound is the duration read from the file's container (every
>   format OpenAI accepts); a file whose duration cannot be read is unboundable. Silence under
>   Opus DTX or AAC compresses below any bitrate floor, so no size-derived bound is used.
> - A WebRTC call that changes replicas is handed over without cancelling the answer in flight;
>   each response and committed item is claimed in the store so only one replica meters it.
> - Realtime is **on by default** (`TOKAMAK_CORE_REALTIME_ENABLED=true`) rather than behind an
>   off-by-default flag: it ships as one PR, and nothing is served until an operator activates and
>   prices the voice models, so the catalog is the switch. Set the flag to `false` to turn the four
>   realtime routes off.
>
> CLIProxy remains the deferred option in [design D](#d-cliproxy-as-an-optional-websocket-upstream).
> The research record below is unchanged from revision 6.
>
> Items marked **(unconfirmed)** could not be checked against a primary source. **(live)** marks
> behaviour observed against `api.openai.com`, not only read in documentation.

## Summary

- **Scope: the OpenAI voice APIs that report usage and are not retiring.** Six APIs
  ([Supported APIs](#supported-apis)): realtime client secrets, realtime over WebSocket,
  transcription-only realtime sessions, realtime over WebRTC, and HTTP transcription with
  `gpt-transcribe`. Tokamak exposes them in OpenAI's exact paths, events, errors and auth,
  backed by an OpenAI platform API key (`openai` provider kind), and meters every call itself.
  Each was exercised live on 2026-11-02.
- **Not supported, on purpose:** `/v1/audio/speech` (every OpenAI TTS model shuts down
  2027-01-06; voice output comes from realtime), `/v1/audio/translations` and realtime translation
  (no upstream usage; the former also retires), `whisper-1` and `gpt-4o*-transcribe*` (retire
  2027-02-26), SIP, and the shut-down beta API. See [Not supported](#not-supported).
  *Later:* `/v1/audio/speech` is now served on the Realtime models; see
  [tts-speech-endpoint.md](tts-speech-endpoint.md).
- **One release.** Built as stacked PRs behind one feature flag and switched on together; the only
  forced split is the price-unit build, which must be on every replica before catalog lines are
  added ([Delivery](#delivery-one-release)). Target: before 2027-01-06, the day OpenAI's
  HTTP TTS shuts down.
- **Conform to OpenAI's wire format.** LiveKit Agents, Pipecat, the OpenAI Agents SDK and the
  official `openai` SDKs take a realtime `base_url`, and every gateway surveyed copies OpenAI's
  paths, so they work against Tokamak unchanged.
- **Core settles every turn.** Core terminates the WebSocket (or holds the WebRTC control
  channel), reads each `response.done` usage block and runs one reserve → settle cycle per turn.
  This is Bifrost's design; LiteLLM checks budget only at connect and new-api double-charges by
  also settling at session end.
- **WebRTC without UDP.** Media flows browser ↔ OpenAI. Core only forwards the SDP offer and holds
  one outbound control channel per call. The call survives a lost control channel and a
  reconnect works (live), so a pod restart is recoverable; two channels both receive every
  `response.done`, so one Redis lease decides which pod settles a call.
- **CLIProxy is deferred.** No CLIProxy has voice today. When one does, it can serve new
  WebSocket sessions only, as its own catalog model (`gpt-live-1-codex`), after a live test
  ([design D](#d-cliproxy-as-an-optional-websocket-upstream)).
- **No new provider kind.** Routing is by catalog model. The work is new endpoints, six price
  units, a WebSocket forwarder and a control-channel owner.

## Supported APIs

Every row reports usage and has no announced retirement. "Live" is the 2026-11-02 result against
`api.openai.com` ([details](#live-verification-2026-11-02)).

| API | Models in the catalog | Billed from | Live |
|---|---|---|---|
| `POST /v1/realtime/client_secrets` | any model below | not billed; mints a Tokamak `tkrt_` token, never an OpenAI `ek_` | yes |
| `GET /v1/realtime?model=` (WebSocket) | `gpt-realtime-2.1`, `gpt-realtime-2.1-mini` | `response.done.usage` per turn: text, audio, image, cached and reasoning tokens | yes |
| …input transcription inside that session | `gpt-transcribe`, `gpt-live-transcribe`, `gpt-realtime-whisper` | `…input_audio_transcription.completed.usage` per item, on the transcription model | config accepted; usage seen only with a retiring model (**to test**) |
| `GET /v1/realtime?intent=transcription` (WebSocket) | `gpt-live-transcribe`, `gpt-realtime-whisper` | per item, `{type: "duration", seconds}` | yes for `gpt-live-transcribe`; `gpt-realtime-whisper` **to test** |
| `POST /v1/realtime/calls` (WebRTC SDP) + `POST /v1/realtime/calls/{id}/hangup` | `gpt-realtime-2.1`, `gpt-realtime-2.1-mini` | `response.done` read by the core-held control channel `?call_id=`, including turns the browser starts | yes, including control-channel reconnect |
| `POST /v1/audio/transcriptions` (JSON formats, `stream`) | `gpt-transcribe` | `{type: "duration", seconds}`, whole seconds rounded up | yes |

`gpt-realtime-2` also worked live and is not on the retirement list; it is left out only because
the 2.1 family replaces it. CLIProxy adds one optional row, a WebSocket session on
`gpt-live-1-codex` ([design D](#d-cliproxy-as-an-optional-websocket-upstream)).

Rules that hold on every row:

- Request bodies and events are OpenAI's; Tokamak edits only what the existing raw-body rules
  allow (model id) plus the realtime controls in [design B](#b-realtime-over-websocket-get-v1realtime)
  (`create_response`, `max_output_tokens`, tools).
- Errors use OpenAI's shapes and codes (`insufficient_quota` for a credit refusal, as on chat).
- The client authenticates with a Tokamak key or `tkrt_` token; OpenAI's key and `ek_` tokens
  never leave core.
- The acceptance test is the official `openai` Python and Node SDKs, plus one LiveKit or Pipecat
  agent, pointed at Tokamak.

### Not supported

| API or model | Why |
|---|---|
| `POST /v1/audio/speech` (`tts-1`, `tts-1-hd`, `gpt-4o-mini-tts`) | All shut down 2027-01-06, two to three weeks after launch; OpenAI's replacement is realtime. Binary output carries no usage. Build it with a non-OpenAI TTS vendor ([Later](#later-not-in-this-plan)). |
| `POST /v1/audio/translations` (`whisper-1`) | Retires 2027-02-26 and reports no usage. |
| `GET /v1/realtime/translations` (`gpt-realtime-translate`) | Current model, but sends **no usage event at all** (live); billing would rest on core's own audio count. Revisit after reconciling that count against OpenAI's usage dashboard. |
| `whisper-1`, `gpt-4o-transcribe`, `gpt-4o-mini-transcribe`, `gpt-4o-transcribe-diarize` | Retire 2027-02-26. |
| `gpt-realtime`, `gpt-realtime-mini`, `gpt-4o-realtime` | Retire 2027-01-20. |
| `POST /v1/realtime/calls/{id}/accept\|reject\|refer` (SIP) | Needs a telephony carrier and inbound OpenAI webhooks, a separate product; not tested. |
| `POST /v1/realtime/sessions`, `OpenAI-Beta: realtime=v1` | Shut down upstream (404 / `beta_api_shape_disabled`). |
| `gpt-live-1` | Listed by `/v1/models` but refused by WebSocket and calls (live). |

## Problem

Customers ask for speech: duplex voice (a realtime model that listens and speaks over one
connection) and speech-to-text (STT). Tokamak serves none of these today.

What has to stay true whatever we build:

- every call is authenticated, admitted and **metered by Tokamak**, like chat and images;
- credit is reserved before the upstream is called and settled from upstream evidence;
- an upstream's credentials and ephemeral keys never reach the client.

## Findings

### CLIProxyAPI

Routes are in `internal/api/server_routes.go`; between v8.0.33 and v8.0.44 the route list,
`internal/client/codex/live/` and the speech handler are unchanged.

| Capability | Route | Backed by |
|---|---|---|
| Realtime, WebSocket | `GET /v1/realtime` | Codex OAuth (ChatGPT accounts) only. Dials `wss://api.openai.com/v1/realtime` (`sideband.go:30`) with the account's OAuth token; `gpt-realtime*` is rewritten to `gpt-live-1-codex` (`client_secret.go:369`). |
| Realtime, WebRTC | `POST /v1/realtime/calls`, `/v1/live` | Codex OAuth; SDP to `chatgpt.com/backend-api/codex/realtime/calls?intent=quicksilver` (`live.go:31`). |
| Client secrets, sessions | `POST /v1/realtime/client_secrets`, `/sessions` | CLIProxy's own ephemeral keys. |
| Transcription-only, translation, SIP | `/v1/realtime/transcription_sessions`, `/translations`, `/calls/:id/{accept,reject,refer}` | "Capability not supported" (`capabilities.go`). |
| TTS | `POST /v1/audio/speech`, `/v1/tts` | xAI Grok only (`grok-tts`); OpenAI voice names mapped to Grok voices; 1 MB / 60 000 characters. |
| STT | none | Only inside a realtime session. |

1. **No usage is recorded for realtime.** `relayWebsockets` / `copyWebsocket` (`sideband.go:635`)
   copy frames as raw bytes; nothing reads `response.done`. Because the frames pass through
   unchanged, core can still read `response.done` itself when it terminates the client socket in
   front of CLIProxy ([design D](#d-cliproxy-as-an-optional-websocket-upstream)).
2. **The WebSocket path may not work.** It sends a ChatGPT OAuth token to `api.openai.com`; a
   404/501 handshake is turned into "Direct Realtime WebSocket is not supported by the Codex OAuth
   upstream" (`websocket.go`, ~:170).
3. **The WebRTC path is unusable on our clusters.** CLIProxy terminates both peer connections
   (pion, `media.go`); the relay is off by default and needs `public-ip`, a UDP port range and
   ICE/TURN servers (`internal/config/config_types.go:358`).

### Tokamak

- **No routes.** No gateway policy for `/v1/audio` or `/v1/realtime` (unmatched paths fall to
  `enforceUnmatchedPolicy`, `gateway/internal/server/server.go:709`). Core answers a WebSocket
  upgrade on `GET /v1/responses` with 426 on purpose
  (`core/internal/handlers/responses/websocket_upgrade.go`).
- **Core's forwarder cannot carry a WebSocket.** `ForwardPassthrough`
  (`core/internal/infra/inference/passthrough.go:384`) is request/response only and strips
  `Upgrade` (hop-by-hop list `:169-178`). No gateway, core or contract `go.mod` has a WebSocket
  library yet.
- **Core's own server does not cut sessions.** `http_server.go:396-400` sets only
  `ReadHeaderTimeout` (30 s); core's writers embed `gin.ResponseWriter`, so `Hijack` is promoted.
  The only core time limit is `STREAM_IDLE_TIMEOUT` (300 s), which applies to passthrough forwards.
- **The gateway passes an upgrade through, with two defects.** `httputil.ReverseProxy`
  (`server.go:462`) hijacks via `http.NewResponseController`; every writer in the chain supports it
  (gin's writer; `bodyDeadlineWriter`, `bodylimit.go:119`; `credentialCacheWriter`,
  `credential_cache.go:40`). But:
  - `ReadTimeout` (10 min, `config.go:207`, not settable from env) survives the hijack, so
    **sessions die at 10 minutes**. It is the only gateway deadline that does: `WriteTimeout` is
    forced to 0 and `IdleTimeout` applies only between keep-alive requests;
  - `limitConcurrency` (`concurrency.go:98`, `defer release()` at `:118`) holds its slots for the
    **whole session**. Today an unmatched `/v1/realtime` is `classControl` and holds only the
    global slot; once a policy row makes it `classInference` it would also hold an inference slot.
  - `bodyDeadlineWriter` is not installed on a body-less GET (`bodylimit.go:45`), which matters: its
    timer calls `SetReadDeadline(now)`, and `ReverseProxy` never calls `WriteHeader` for a 101.
    Keep the WebSocket route body-less.
- **The Images API is the template**: v1 group middleware (`routes/v1/v1_route.go:137-215`)
  → `SelectProviderModelForModelPublicID` → `passthrough.Admission` (`:199`; it has no dialect
  field: `forwardGateRequest` picks `DialectImages` when `adm.Images > 0`, else
  `DialectPassthrough`, ~`:912-971`, so each new dialect is a new branch there) →
  `passthrough.Forward` (`handlers/passthrough/passthrough.go:368`) → `ForwardPassthrough` →
  `usageScanner` → `RecordUsage` (`:1561`) → `Gate.Settle` (`creditgate/settle.go:159`).
- **Pricing needs code, not a migration.** Price lines are JSONB with no unit CHECK, but
  `knownUnits` (`core/internal/domain/billingceiling/ceiling.go:413`) is a closed set and a replica
  refuses a catalog with a unit it does not know (`:942-950`). Units ship in a build first; catalog lines
  follow once every replica runs it (the cache-write rollout rule).
- **No new provider kind needed.** Kind-specific behaviour is essentially the auth header
  (`applyProviderAuth`, `passthrough.go:996`). CLIProxy is a `custom` provider from the
  `REMOTE_LLM_*` settings (`core/internal/config/provider_configs.go:33`).
- **Path gates need more than a list entry.** `trafficguard.IsGeneration` (`guard.go:45-50`) is
  POST-only, so `GET /v1/realtime` needs a method change too; `modelgate`'s list is
  `modelgate.go:103-108`.
- **A 25 MB STT upload is refused today.** An unmatched path is `classControl` with
  `MaxBodyDefault` 10 MiB (`gateway/internal/config/config.go:261`), so it returns 413. A
  `classInference` row raises it to 32 MiB (`:262`), enough for OpenAI's 25 MB limit.

### OpenAI deprecations (confirmed, [deprecations page](https://developers.openai.com/api/docs/deprecations))

| Shuts down | Models | Replacement |
|---|---|---|
| 2027-01-06 | `tts-1`, `tts-1-hd`, `gpt-4o-mini-tts` (all snapshots) | `gpt-realtime-2.1-mini` (realtime) |
| 2027-01-20 | `gpt-realtime`, `gpt-realtime-mini`, `gpt-4o-realtime` | `gpt-realtime-2.1`, `-2.1-mini` |
| 2027-02-26 | `whisper-1`, `gpt-4o*-transcribe*` | `gpt-transcribe`, `gpt-live-transcribe`; `/v1/audio/translations` moves to `/v1/realtime/translations` |

The beta realtime surface (`/v1/realtime/sessions`, `OpenAI-Beta: realtime=v1`) already shut down
on 2026-05-12. **(live)** `POST /v1/realtime/sessions` returns 404, and a WebSocket carrying
`OpenAI-Beta: realtime=v1` is refused with `beta_api_shape_disabled`.

## Live verification (2026-11-02)

Run with an OpenAI platform project key (`.secrets/open-api-key`, never committed) from this box;
scripts and audio are in `todos/voice-verify/` (ignored by Git). Total spend was a few cents.
`/v1/models` lists `gpt-realtime-2.1`, `-2.1-mini`, `gpt-realtime-2`, `gpt-transcribe`,
`gpt-live-transcribe`, `gpt-realtime-whisper`, `gpt-realtime-translate`, `gpt-live-1`,
`gpt-4o-mini-tts`, `tts-1`, `tts-1-hd` and `whisper-1`, among others.

**TTS** (`POST /v1/audio/speech`)

| Model, mode | Result | Usage |
|---|---|---|
| `tts-1`, default | 200 `audio/mpeg` | none |
| `tts-1`, `stream_format: "sse"` | **silently ignored**: 200 `audio/mpeg` | none |
| `gpt-4o-mini-tts`, default | 200 `audio/mpeg` | none (no usage header either) |
| `gpt-4o-mini-tts`, `stream_format: "sse"` | `speech.audio.delta` × n, then `speech.audio.done`, then `[DONE]` | `{input_tokens, output_tokens, total_tokens}`, no audio/text split |

**STT** (`POST /v1/audio/transcriptions`, 2.4 s clip)

| Model | Usage |
|---|---|
| `whisper-1` | `{type: "duration", seconds: 3}`: whole seconds, rounded **up** (2.37 s → 3) |
| `gpt-transcribe` (the 2027-02-26 replacement) | `{type: "duration", seconds: 3}`, plus `languages` |
| `gpt-4o-transcribe`, `-mini-transcribe`, `-transcribe-diarize` | `{type: "tokens", input_tokens, input_token_details{text_tokens, audio_tokens}, output_tokens, total_tokens}` |
| `gpt-live-transcribe`, `gpt-realtime-whisper` | refused: realtime-only models |
| any, `response_format: text` (also `srt`, `vtt`) | `text/plain` body, **no usage** |
| `stream=true` (`gpt-4o-*`, `gpt-transcribe`) | last event `transcript.text.done` carries the same usage; `whisper-1` ignores `stream` |
| `/v1/audio/translations`, `whisper-1` | `{text}` only, **no usage**; `gpt-transcribe` is refused there |

Error bodies also carry `usage: {type: "duration", seconds: 0}`; the scanner must ignore usage on a
non-2xx response.

**Realtime WebSocket** (`wss://api.openai.com/v1/realtime?model=`)

- Handshake: 101 echoes `sec-websocket-protocol: realtime`; **`permessage-deflate` is accepted
  whenever the client offers it**, so core must not offer it upstream.
- **Refusals come after the 101.** A bad key (`invalid_api_key`), unknown model, non-realtime
  model (`gpt-live-1`, `gpt-4o-mini-tts`), transcription model as session model, reused ephemeral
  token (`ephemeral_token_already_used`), model mismatch with the token, and the beta header all
  complete the upgrade and then send one `error` event.
- `session.created.expires_at` is 3600 s after connect (60-minute cap confirmed).
- **The default session uses `server_vad` with `create_response: true` and
  `interrupt_response: true`**, and `max_output_tokens: "inf"`: upstream starts a turn as soon as
  it hears silence, without any client `response.create`.
- `session.update` with a different `model` is accepted and **silently ignored** (the model stays).
- `response.done.response.usage` matches the documented shape and adds
  `output_token_details.reasoning_tokens`. Reasoning is a subset of `text_tokens`
  (46 text + 103 audio = 149 output; reasoning 14).
- Context is re-billed per turn: turn 2 reported 97 input tokens against 44 for turn 1, with 0
  cached on a short session.
- With input transcription on, `conversation.item.input_audio_transcription.completed.usage` is
  per item and uses the transcription model's shape (tokens for `gpt-4o-mini-transcribe`).
  It may arrive before or after that turn's `response.done`.
- `rate_limits.updated` arrives per turn.

**Other realtime sessions** (not in revision 2)

- `wss://…/v1/realtime?intent=transcription` opens a `type: "transcription"` session (default
  `server_vad`). `gpt-live-transcribe` reports `{type: "duration", seconds}` per item;
  `gpt-4o-mini-transcribe` reports tokens.
- `wss://…/v1/realtime/translations?model=gpt-realtime-translate` opens a `type: "translation"`
  session with its **own event set**: client `session.input_audio_buffer.append`,
  `session.update`, `session.close`; server `session.output_audio.delta`,
  `session.output_transcript.delta`, `session.closed`. **No usage event is ever sent**; it is
  priced per second of input, so core must count appended audio itself.

**Ephemeral client secrets** (`POST /v1/realtime/client_secrets`)

- Returns `{value: "ek_…", expires_at, session}`. TTL of 60 s and 7200 s are both accepted.
- The token is **single use** and **bound to the session's model**.
- From a browser, subprotocols `realtime` + `openai-insecure-api-key.<ek>` work and `realtime` is
  echoed. OpenAI also accepts a **platform key** in that slot, so the gateway rule "only `tkrt_`
  tokens in the subprotocol" is ours to enforce.

**WebRTC** (`POST /v1/realtime/calls`)

- With the platform key, both `application/sdp` (`?model=`) and multipart (`sdp` + `session`)
  return 201, the answer SDP as `text/plain`, and `Location: /v1/realtime/calls/rtc_…`. ICE
  completed from this box (outbound UDP).
- The control channel `wss://…/v1/realtime?call_id=` with the platform key receives the call's
  server events, **including `response.done` for turns the browser starts over its data
  channel**, and its `session.update` applies to the call (the browser saw `session.updated`).
- **A call created with an ephemeral key accepted a control channel on the platform key**, so the
  community `call_id_not_found` report did not reproduce. `call_id_not_found` (404 at the
  handshake) appears only after `POST /calls/{id}/hangup`, which returns 200.
- **The call survives a lost control channel.** After the control channel closed, the call stayed
  up (ICE `completed`), a second control channel connected and received the next
  `response.done`, and **two concurrent control channels both received the same
  `response.done`**. Reconnect makes a pod restart recoverable; the duplicate delivery means only
  one pod may settle a call.
- `gpt-live-1` is listed but refused by both WebSocket and calls ("not supported in realtime
  mode"); it is not usable with a platform key today.

## Prior art

| Gateway | TTS / STT | Realtime | Realtime metering | Mid-session budget |
|---|---|---|---|---|
| **Bifrost** (Go) | yes / yes | WS + WebRTC (pion), OpenAI, Azure, Nova Sonic, Gemini Live, xAI, ElevenLabs | terminate both sides, one log row per turn | **yes**, pre-hook per turn; `insufficient_quota` |
| **LiteLLM** | yes / yes, many vendors | WS inspected; WebRTC SDP-only | sums `response.done` usage | no: checked at connect only; WebRTC spend unmetered |
| **new-api** (Go) | yes / yes | WS | `response.done` per turn | per turn, but double-charges at close (open) |
| **Portkey** | yes / yes | WS | logs only in OSS | no |
| **agentgateway** | STT as raw passthrough | WS | `response.done` → metrics only | no |
| **Kong AI Gateway** | yes / yes | WS proxy | none (refuses token stats on audio) | no |
| **Envoy AI Gateway** | yes / yes | none (client-secret PRs closed) | n/a | n/a |
| **Higress, APISIX, TensorZero** | partial or none | path routing at most | none | no |
| **Cloudflare AI Gateway** | via providers | WS passthrough; auth subprotocol `cf-aig-authorization.<token>` | (unconfirmed) | (unconfirmed) |
| **Vercel AI Gateway** | yes / yes | WS, own normalized events | yes | session limits: 25 min max, 5 min idle, 30 s first message, 256 KB frames, per-team cap |
| **OpenRouter** | yes / yes (usage incl. `seconds`, `cost`) | none | n/a | n/a |
| **Azure OpenAI GA** | yes / yes | WS, WebRTC, SIP | n/a (upstream) | n/a |
| **Bedrock Nova Sonic** | n/a | AWS bidirectional stream (SigV4), not WS | cumulative totals; per-turn = diff | n/a |

Lessons that change the design:

1. **Per-turn settlement, kept strictly separate from session close.** new-api charges each turn
   and then settles the session total again; one reported wallet lost ~12 900 instead of 185.
   LiteLLM adds cost at session end, so one long session can overspend a budget.
2. **WebRTC SDP passthrough loses billing.** LiteLLM's WebRTC sends media straight to OpenAI and
   meters nothing. Either keep a server-side control channel per call or terminate media.
3. **Frames must stay parseable.** agentgateway cannot read compressed frames and strips
   `sec-websocket-extensions`; terminating the socket ourselves avoids the problem.
4. **Measure, never passthrough, STT.** agentgateway's raw STT passthrough has no metering at all.
5. **Count characters, not bytes,** for TTS (one-api charges CJK text by byte).

## Standards we adopt

### Wire format: OpenAI GA

- Paths: `POST /v1/realtime/client_secrets`, `GET /v1/realtime?model=` and
  `GET /v1/realtime?intent=transcription` (WebSocket upgrade), `POST /v1/realtime/calls`
  (`application/sdp` or multipart `sdp` + `session`; call id in `Location`),
  `POST /v1/realtime/calls/{id}/hangup`, `POST /v1/audio/transcriptions`. Core uses
  `GET /v1/realtime?call_id=` upstream as the control channel; clients never call it through
  Tokamak.
- Auth: `Authorization: Bearer` from servers. From browsers, subprotocols `realtime` +
  `openai-insecure-api-key.<tkrt_…>`, with **only** a Tokamak ephemeral token accepted in that
  slot. The 101 response echoes `realtime`. `OpenAI-Beta` is accepted from clients and **stripped**
  before dialling: OpenAI refuses a GA socket that carries it (live).
- GA event names only (`response.output_text.*`, `response.output_audio.*`,
  `response.output_audio_transcript.*`, `conversation.item.added|done`, `rate_limits.updated`,
  `error`).
- Usage sources:
  - realtime: `response.done.response.usage` with `input_token_details{text_tokens, audio_tokens,
    image_tokens, cached_tokens, cached_tokens_details{…}}` and
    `output_token_details{text_tokens, audio_tokens, reasoning_tokens}`; cached is a subset of
    input and reasoning a subset of output text, so neither is billed on top (live);
  - input transcription and transcription sessions:
    `conversation.item.input_audio_transcription.completed.usage`, `{type: "duration", seconds}`
    for the supported models, billed on the transcription model;
  - `/v1/audio/transcriptions`: `{type: "duration", seconds}` in JSON formats and in the final
    `transcript.text.done` of a stream; none in `text`/`srt`/`vtt` (live), so core asks upstream
    for JSON and renders the requested format.

### Price units

Six new units, named in Tokamak's style and mapped one-to-one to LiteLLM's fields (also used by
Bifrost) so catalog lines can be imported mechanically from `model_prices_and_context_window.json`:

| Tokamak unit (new) | LiteLLM field | Used by |
|---|---|---|
| `per_second_audio_input` | `input_cost_per_second` | `gpt-transcribe`, `gpt-live-transcribe`, `gpt-realtime-whisper` |
| `per_1k_audio_input_tokens` | `input_cost_per_audio_token` | realtime |
| `per_1k_audio_output_tokens` | `output_cost_per_audio_token` | realtime |
| `per_1k_audio_cache_read_tokens` | `cache_read_input_audio_token_cost` | realtime cached audio |
| `per_1k_image_input_tokens` | `input_cost_per_image_token` | realtime image input |
| `per_1k_image_cache_read_tokens` | `cache_read_input_image_token_cost` | realtime cached images |

Revision 4's `per_1k_characters` and `per_second_audio_output` are dropped with TTS. LiteLLM also
carries `cache_creation_input_audio_token_cost`; OpenAI does not report cache creation in realtime
usage, so it is not mapped. Text tokens in realtime reuse `per_1k_prompt_tokens`,
`per_1k_completion_tokens` and `per_1k_cache_read_tokens`; as in Bifrost, a model's realtime
lines take precedence over its chat lines.

LiteLLM's current lines, in USD per 1M tokens unless stated (to be checked against OpenAI's
pricing page before import; Tokamak stores micro-USD per 1K, so $4 per 1M is 4 000):

| Model | Text in / cached / out | Audio in / cached / out | Image in / cached |
|---|---|---|---|
| `gpt-realtime-2.1` | 4 / 0.40 / 24 | 32 / 0.40 / 64 | 5 / 0.50 |
| `gpt-realtime-2.1-mini` | 0.60 / 0.06 / 2.40 | 10 / 0.30 / 20 | 0.80 / 0.08 |

| Model | Rate |
|---|---|
| `gpt-transcribe` | $0.000075 per second ($0.0045/min) |
| `gpt-live-transcribe`, `gpt-realtime-whisper` | $0.000283 per second ($0.017/min) |

A CLIProxy model (`gpt-live-1-codex`) has no public price; its lines are an internal decision
([Decisions](#decisions)).

### Evidence order

- Transcription: upstream-reported duration → duration core measures from the upload → AT-39
  default. Upstream rounds up to whole seconds; a measured fallback rounds the same way so the
  two agree. Usage is read on 2xx only (error bodies carry `seconds: 0`).
- Realtime: `response.done` usage → core's local estimate if a turn ends without usage (abnormal
  close or lost control channel), flagged with a loss kind.

### Session limits (Vercel's set, OpenAI's ceiling)

Maximum session 15 min at launch (a typical edge cap; OpenAI allows 60), idle 5 min, first client
message within 30 s, 256 KB per frame, ping every 15 s with a 45 s pong timeout, per-org cap on
concurrent sessions, and a warning event before any forced close (Gemini's `GoAway` idea).

## Design

### A. Transcription: `POST /v1/audio/transcriptions`

```
client (multipart or base64 JSON, ≤ 25 MB) ─► gateway   classInference row (32 MiB; 10 MiB today → 413)
   ─► core v1 group  modelgate → trafficguard → capturehook → guardrailhook
   ─► handlers/audio.Transcribe   multipart Screen/RewriteBody as in image edits
        SelectProviderModelForModelPublicID(model)    gpt-transcribe
        reserve   bound from file size (duration ceiling), capped like ImagesCap
        rewrite   text/srt/vtt → request json upstream, render the requested format back
        forward   scanner reads usage {type: duration}, 2xx only; stream: transcript.text.done
        Settle    evidence order above
```

### B. Realtime over WebSocket: `GET /v1/realtime`

```
(browser) POST /v1/realtime/client_secrets
    core mints tkrt_…: 60 s default TTL (≤ 300 s), single use, bound to user, org, API key,
    model and session config, stored in Redis. No upstream secret is minted or returned.

client ══WS══► gateway ══WS══► core handlers/realtime ══WS══► upstream
```

**Gateway**

- Credential from `Authorization`, or from the `openai-insecure-api-key.` subprotocol (only
  `tkrt_` tokens accepted there); `hasCallerCredential` / `resolveIdentity` read it on this route.
- New route class `classRealtime`: its own concurrency pool, a per-org session cap.
- `http.NewResponseController(w).SetReadDeadline(time.Time{})` before proxying, so the 10-minute
  `ReadTimeout` does not cut the session.

**Core (`handlers/realtime`, new)**

1. Resolve the provider model. Check the org can afford at least one turn (credit and usage
   limits); refuse the upgrade otherwise.
2. Dial the upstream **before** upgrading the client, without `permessage-deflate` and without
   `OpenAI-Beta`, then **wait for the first upstream event**. OpenAI completes the 101 even for a
   bad key or model and reports the refusal as an `error` event (live), so only
   `session.created` lets core upgrade the client; an `error` becomes a plain HTTP refusal
   (401/400/402 mapped from its code), with no client socket opened. The upstream URL is the
   `openai` provider's base with the scheme switched: `wss://{base}/realtime?model=…` (and
   `?intent=transcription`), `Authorization: Bearer` with the
   provider key. CLIProxy's URL is in [design D](#d-cliproxy-as-an-optional-websocket-upstream).
   For `?intent=transcription` the same flow applies; there is no `response.create`, and each
   `…transcription.completed` settles on its own ticket, opened at `input_audio_buffer.committed`.
3. Upgrade the client (echo `realtime`) and relay with a tap:
   - **before the first client frame:** send core's own `session.update` setting a finite
     `max_output_tokens` (the default is `"inf"`) and, whatever VAD mode the client chooses,
     `turn_detection.create_response: false`. The default session is `server_vad` with
     `create_response: true` (live), which starts a turn upstream with no client event core could
     gate.
   - **client → upstream:** read the `type` of each text frame. On `session.update`, drop `model`
     (OpenAI ignores a change silently anyway), strip disallowed tools, cap `max_output_tokens`,
     and force `create_response: false` again. On `response.create`, **open a turn ticket**:
     `creditgate.Admit` reserving the turn's bound (input so far plus the output cap). If it
     fails, send `error` with code `insufficient_quota`, then close with 1008. Audio-append events
     pass through unparsed.
   - **server-VAD turns:** when upstream reports `input_audio_buffer.committed` and the client had
     asked for automatic responses, core opens the ticket and sends `response.create` itself. The
     client sees the same events it would have seen from OpenAI. `interrupt_response` stays the
     client's choice; a cancelled response still ends in `response.done` with usage.
   - **upstream → client:**
     - `response.done`: **settle that turn's ticket** from its usage; one `token_usage` row per
       turn, grouped by session id.
     - `…input_audio_transcription.completed`: a separate settle on the transcription model
       (tokens or duration). It can arrive before or after the turn's `response.done`, so it is
       keyed by `item_id`, not by turn.
     - Credit running low mid-response: send `response.cancel` upstream and a warning event to the
       client (none of the surveyed gateways do this; Bifrost lets the running turn finish).
4. On close from either side: wait up to 10 s for a final `response.done`, settle or release
   open tickets (estimate + loss kind if no usage came), release the session slot, write a
   session summary.

There is **no end-of-session settlement of turn usage**: each turn is reserved and settled
exactly once, which is the bug new-api has.

**Operations**

- **Restarts cut WebSocket sessions.** `srv.Shutdown` waits `httpShutdownGrace` (25 s,
  `http_server.go:424`) but never tracks hijacked connections, so every core rollout ends every
  open WebSocket session on the old pods. Core changed in 146 commits during October 2026, so
  this is frequent. Billing stays correct (per-turn settlement, estimate + loss kind for an
  open turn); the user loses the conversation and must reconnect. On SIGTERM core sends a warning
  event, stops accepting new sessions and closes the rest within the grace period. WebRTC calls
  survive a restart through the lease and re-attach ([design C](#c-realtime-over-webrtc-post-v1realtimecalls)).
- **Realtime runs inside core** (decided). `handlers/realtime` stays self-contained, so a later
  split into a separate `core-realtime` Deployment of the same image is a manifest and
  gateway-route change, not a code change ([Decisions](#decisions)).
- **Session cap: 15 minutes at launch** (decided). A deployment's edge or load balancer
  may impose its own request timeout (900 s is assumed here); core closes the
  session itself at 15 minutes with a warning event shortly before. Raising it later is an edge
  policy change in the operator's deployment configuration plus one core setting.

### C. Realtime over WebRTC: `POST /v1/realtime/calls`

Core creates the call itself: the browser posts its SDP (with a Tokamak key or `tkrt_` token) to
`POST /v1/realtime/calls`, core admits one turn, forwards the SDP to OpenAI **with the platform
key**, returns the answer and `Location`, then opens the control channel
`wss://api.openai.com/v1/realtime?call_id=…`. Media flows browser ↔ OpenAI; Tokamak never sees
UDP. Terminating media ourselves (Bifrost's pion relay) needs public UDP and is not planned.

Over the control channel core:

1. sends `session.update` with a finite `max_output_tokens` and `create_response: false` (both
   verified to apply to the call; the browser could set them back, so they are re-sent whenever
   a `session.updated` shows otherwise);
2. settles every `response.done` and `…transcription.completed` exactly as in B;
3. on exhausted credit sends `response.cancel`, then `POST /v1/realtime/calls/{id}/hangup`.

**One owner per call.** Two control channels on one call both receive every `response.done`
(live), so settling from both would double-charge. Core takes a Redis lease
`realtime:call:<call_id>` with a short TTL, renews it while the channel is open, and settles only
while holding it. The settle itself stays idempotent on `(call_id, response.id)` as a second
guard.

**Recovery.** The call survives a lost control channel and a new one can attach (live). When a pod
dies, the lease expires and another core pod (a sweeper over open calls in Redis)
re-attaches and continues settling. A call with no owner for longer than a grace period (30 s
proposed) is hung up, so no call runs unmetered. `hangup` from the client goes through core, which
then releases the lease; after hangup the control channel answers `call_id_not_found` (live).

The difference from B: the browser's data channel reaches OpenAI directly, so **core cannot refuse
a turn before it starts**. Exposure per call is one turn plus whatever the browser starts before
the hangup lands, bounded by the output cap.

### D. CLIProxy as an optional WebSocket upstream

If a CLIProxy with Codex (ChatGPT) accounts is configured, it can serve **new WebSocket sessions
only**:

- **As its own catalog model**, `gpt-live-1-codex`, because CLIProxy rewrites every
  `gpt-realtime*` request to it (`client_secret.go:369`). It is never a silent substitute for
  `gpt-realtime-2.1`; a customer chooses it, or the router picks it under an explicit policy.
- **Chosen at connect time only.** Conversation state lives upstream, so a live session cannot move
  between OpenAI and CLIProxy. A fallback (for example, OpenAI refusing with a rate limit) can only
  choose CLIProxy for a session that has not started.
- **Same core flow as B.** Core dials `wss://cliproxy:8317/v1/realtime` with CLIProxy's API key,
  waits for `session.created`, and reads `response.done` from the frames CLIProxy relays unchanged.
- **Not for WebRTC** (CLIProxy terminates media and needs UDP), **transcription sessions** or
  **HTTP transcription** (no route / "capability not supported").
- **Behind its own flag, off until tested.** Its WebSocket path sends a ChatGPT OAuth token to
  `api.openai.com` and has a dedicated "not supported by the Codex OAuth upstream" error; whether it
  works, and whether its `response.done` carries the same usage, must be checked against a real
  Codex account first.

## Later (not in this plan)

Kept so the OpenAI-shaped design does not close these doors; each reuses the same units, dialects
and per-turn tap.

- **TTS over HTTP** with a vendor that is not retiring it: OpenRouter (OpenAI, Google, Mistral,
  ElevenLabs voices) or direct keys. Adds `per_1k_characters` and `per_second_audio_output`, and
  a `Speech` dialect (SSE-upstream with binary re-encoding when usage is token-based).
- **Realtime translation** (`gpt-realtime-translate`), once core's count of appended audio seconds
  is reconciled against OpenAI's usage dashboard; it has its own event set
  (`session.input_audio_buffer.append`, `session.output_*`, `session.close`).
- **SIP** calls (`accept`, `reject`, `refer`).
- **Other upstreams:**

| Upstream (provider kind) | TTS | STT | Realtime WS | WebRTC |
|---|---|---|---|---|
| Azure OpenAI (`azure_openai`) | yes | yes | GA URL `wss://<resource>.openai.azure.com/openai/v1/realtime?model=<deployment>`, `api-key` header, no `api-version` | possible |
| OpenRouter (`openrouter`) | yes | yes, returns `usage.seconds` and `usage.cost` | no | no |
| Groq / self-hosted OpenAI-compatible (`groq`, `custom`) | yes | yes | only if it speaks OpenAI realtime events | no |
| CLIProxy (`custom`) | Grok voices; needs an xAI credential in Home | no | [design D](#d-cliproxy-as-an-optional-websocket-upstream) | no (needs UDP) |

- **Non-OpenAI realtime protocols**, each needing an event translator to OpenAI's events:
  - **Gemini Live** (`BidiGenerateContent`): ~10-minute connections with `sessionResumption` and a
    `GoAway{timeLeft}` warning; `usageMetadata` per turn with per-modality detail; context is
    re-billed every turn. Under the existing `google` kind.
  - **Bedrock Nova Sonic**: AWS bidirectional streaming, not WebSocket; usage is cumulative, so a
    turn is the clamped difference of totals.

## Code changes

**Pricing** (`core/internal/domain/model`, `billingceiling`, `billingsettle`, `routingcost`)

- The six units: constant in `provider_model.go`, `knownUnits`, dialect `unitSet`, `rate.go`, the
  `routingcost` quote, `Units` / `Observed` in `billingsettle/settler.go`, and
  `PassthroughUsage` fields with scanner support.
- Dialects `Transcription` and `Realtime`, each with an admission bound and a
  `billingroute.Producer`, and each a new branch in `forwardGateRequest` (`Admission` has no
  dialect field). Realtime lines take precedence over chat lines for the same model.

**Gateway** (`gateway/internal/server`)

- Policy rows for `/v1/audio/transcriptions` (`classInference`, so the 32 MiB body cap applies)
  and `/v1/realtime*` in `route_policies.go`. Rebuild the gateway image with them.
- `classRealtime` (own pool, per-org session cap), the read-deadline reset on upgrade, the
  subprotocol credential (refuse anything but `tkrt_` there, since OpenAI would accept a
  platform key). `POST /v1/realtime/calls` takes `application/sdp` and multipart bodies.

**Core**

- `handlers/audio.Transcribe`, modelled on image edits; path added to `modelgate`
  (`modelgate.go:103-108`) and `trafficguard` (`guard.go:50`, which also needs to admit `GET` for
  `/v1/realtime`). JSON-upstream with `text`/`srt`/`vtt` rendering; usage read on 2xx only.
- `handlers/realtime` (WebSocket): first WebSocket library in core's `go.mod`, the
  wait-for-`session.created` handshake, the `create_response: false` rewrite and core-issued
  `response.create`, per-turn tickets, transcription settles keyed by `item_id`, transcription
  sessions, session limits, the `tkrt_` token store and `/v1/realtime/client_secrets`.
- `handlers/realtime` (WebRTC): `calls` and `hangup` handlers, the control-channel client, the
  `realtime:call:<call_id>` lease, the re-attach sweeper and the no-owner hangup; settle idempotent
  on `(call_id, response.id)`.
- Realtime upstream URL builder for the `openai` kind, and for the CLIProxy `custom` provider
  behind its own flag.

**Catalog and docs**

- Catalog rows: `gpt-realtime-2.1`, `gpt-realtime-2.1-mini`, `gpt-transcribe`,
  `gpt-live-transcribe`, `gpt-realtime-whisper` (and `gpt-live-1-codex` if CLIProxy is enabled),
  priced through the unit mapping, added only after the unit-aware build is on every replica.
- API reference pages in `tokamak-docs`; a conformance note that the OpenAI SDKs, LiveKit Agents,
  Pipecat and the OpenAI Agents SDK work by setting the base URL to Tokamak.

## Delivery: one release

One feature flag (`realtime` capability, off by default), one rollout. The work lands as stacked
PRs so each can be reviewed, but nothing is enabled until all are on the environment:

1. **Units build.** The six units, `Transcription` and `Realtime` dialects, scanner fields. No
   catalog lines. Must be on every replica of an environment before step 5 there (the cache-write rollout rule).
2. **Transcription.** Gateway row, `handlers/audio.Transcribe`.
3. **Realtime WebSocket.** `client_secrets` + `tkrt_` store, gateway `classRealtime` and
   read-deadline fix, `handlers/realtime` WebSocket path including transcription sessions, and
   the SIGTERM warning/close in core.
4. **Realtime WebRTC.** `calls`, `hangup`, control channel, lease, sweeper.
5. **Catalog and docs.** Price lines for the five models, API reference.
CLIProxy is not in this release: no CLIProxy deployment has realtime/voice today. Design D stays
as the plan for when one does, starting with the live test.

Rollout: dev (flag on for test orgs) → staging (SDK acceptance tests, a reconnect drill that kills
a core pod mid-call, and an invoice comparison against OpenAI's usage dashboard for
the same key) → production. Target: before **2027-01-06**. Estimate 6-8 weeks for one engineer
(a judgment, not measured). If the date slips, the fallback is to hold transcription for a
follow-up and keep WebSocket and WebRTC; that change to the one-shot scope needs re-approval.

## Risks

- **Unbilled spend on abnormal close.** A turn cut before `response.done` has no usage. The turn
  ticket bounds the exposure; settle on our estimate with a loss kind.
- **WebRTC double settlement or orphan calls.** Two control channels both see every turn, and a
  call outlives its pod. The lease, the idempotent settle and the no-owner hangup cover both;
  the reconnect drill in stag proves them.
- **WebRTC turns cannot be refused in advance.** Core only settles, cancels and hangs up. Keep the
  output cap low and the per-org session cap tight for WebRTC.
- **Core resources.** Two goroutines and two sockets per WebSocket session, one socket per WebRTC
  call; load-test before setting the per-org cap.
- **Turn bound vs. long inputs.** The reserve at turn start must cover accumulated context (which
  is re-billed each turn); compute it from the previous turn's input tokens plus the output cap.
- **Single upstream.** Everything except optional CLIProxy sessions depends on one OpenAI key: an
  outage, rate limit or revocation stops voice traffic. Give the key its own rate-limit headroom
  (read `rate_limits.updated` on the key in use) and alert on upstream `error` codes.
- **CLIProxy.** Internal, account-bound endpoints with an untested WebSocket path; a different
  model; never the only upstream for a paying customer.
- **Session length.** 15 minutes at launch. Longer sessions need the operator's load-balancer policy
  changed, outside this repo.
- **Guardrails.** Audio bypasses text guardrails; transcripts arrive after the audio was sent, so
  realtime guardrails act only after the fact.

## Decisions

All taken on 2026-11-02:

| Decision | Choice |
|---|---|
| Upstream | An OpenAI platform API key as an `openai` provider: an OpenAI project key verified on 2026-11-02 |
| Scope | The six [Supported APIs](#supported-apis); everything in [Not supported](#not-supported) stays out |
| Delivery | One release: stacked PRs, one feature flag, switched on together ([Delivery](#delivery-one-release)) |
| Session length | 15 minutes for now; raise later through the operator's edge policy |
| Deployment | **Inside core.** No new Deployment, HPA, PDB or gateway route; the WebRTC sweeper runs in every core pod. Accepted cost: each core rollout drops open WebSocket sessions (billing stays correct; WebRTC calls re-attach). Split into a separate `core-realtime` Deployment of the same image later, when drops on deploy or resource contention justify it. |
| CLIProxy | Deferred; no CLIProxy has voice today. Design D and its live test wait until one does. |

## Before implementation starts

Not decisions; checks that do not change the design.

- [x] **Provider key.** Use an OpenAI project key for each environment. Store it in the deployment's secret store, never in the
  repository. Its project's rate limit is shared with anything else on that project.
- [ ] **Two live usage checks** (a few cents each): transcription usage inside a voice session
  with `gpt-transcribe` or `gpt-live-transcribe`, and `gpt-realtime-whisper` usage in a
  transcription session. If either reports no usage, that model leaves the catalog.
- [ ] **Prices.** Check the LiteLLM rates in [Price units](#price-units) against OpenAI's pricing
  page before the catalog step.
- [ ] **Migration numbers** are not needed (units are code; catalog lines are data), but re-check
  the open PRs touching `billingceiling` and `billingsettle` before starting the units build.

## Done when

- The official `openai` Python and Node SDKs and one LiveKit or Pipecat agent work against
  Tokamak for every supported API, on stag, with only `base_url` and the API key changed.
- Every turn, transcription item and HTTP transcription produces exactly one settled
  `token_usage` row; the stag invoice comparison against OpenAI's usage dashboard for the same key
  matches within rounding.
- A credit refusal returns `insufficient_quota` before a WebSocket turn starts, and cancels and
  hangs up a WebRTC call.
- The reconnect drill (kill a core pod mid-call) shows the WebRTC call re-attached and settled
  once, and the WebSocket session closed with the warning event.
- Sessions end at 15 minutes with a warning first.
- API reference pages are published and `ARCHITECT.md` / `INDEX.md` describe the new routes.

## Sources

- OpenAI: [deprecations](https://developers.openai.com/api/docs/deprecations),
  [realtime conversations](https://developers.openai.com/api/docs/guides/realtime-conversations),
  [server controls](https://developers.openai.com/api/docs/guides/realtime-server-controls),
  [server events](https://developers.openai.com/api/reference/resources/realtime/server-events),
  [audio reference](https://developers.openai.com/api/reference/resources/audio)
- Azure: [realtime WebRTC](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/realtime-audio-webrtc),
  [SIP](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/realtime-audio-sip),
  [preview → GA migration](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/realtime-audio-preview-api-migration-guide)
- Gemini Live: [API](https://ai.google.dev/api/live),
  [ephemeral tokens](https://ai.google.dev/gemini-api/docs/live-api/ephemeral-tokens),
  [sessions](https://ai.google.dev/gemini-api/docs/live-api/session-management)
- Bedrock: [Nova Sonic output events](https://docs.aws.amazon.com/nova/latest/nova2-userguide/sonic-output-events.html)
- Bifrost: [repo](https://github.com/maximhq/bifrost) (`transports/bifrost-http/handlers/wsrealtime.go`,
  `webrtcrelay.go`, `framework/modelcatalog/datasheet/`), [#8411](https://github.com/maximhq/bifrost/pull/8411)
- LiteLLM: [realtime](https://docs.litellm.ai/docs/realtime),
  [WebRTC](https://docs.litellm.ai/docs/proxy/realtime_webrtc),
  [TTS](https://docs.litellm.ai/docs/text_to_speech),
  [STT](https://docs.litellm.ai/docs/audio_transcription),
  [cost_calculator.py](https://github.com/BerriAI/litellm/blob/main/litellm/cost_calculator.py),
  [#25738](https://github.com/BerriAI/litellm/issues/25738)
- new-api: [repo](https://github.com/QuantumNous/new-api) (`relay/channel/openai/relay_realtime.go`,
  `service/quota.go`), [#7904](https://github.com/QuantumNous/new-api/issues/7904),
  [#7907](https://github.com/QuantumNous/new-api/pull/7907)
- Portkey: [realtime](https://portkey.ai/docs/product/ai-gateway/realtime-api)
- agentgateway: [realtime](https://agentgateway.dev/docs/standalone/latest/documentation/llm/api-types/realtime/),
  [#3799](https://github.com/agentgateway/agentgateway/issues/3799)
- Kong: [AI Proxy Advanced](https://developer.konghq.com/plugins/ai-proxy-advanced/),
  [voice observability](https://developer.konghq.com/cookbooks/voice-ai-observability/)
- Envoy AI Gateway: [releases](https://github.com/envoyproxy/ai-gateway/releases)
- Cloudflare: [realtime WebSockets](https://developers.cloudflare.com/ai-gateway/usage/websockets-api/realtime-api/)
- Vercel: [realtime](https://vercel.com/docs/ai-gateway/modalities/realtime),
  [STT](https://vercel.com/docs/ai-gateway/modalities/speech-to-text)
- OpenRouter: [audio APIs](https://openrouter.ai/blog/announcements/announcing-audio-apis/),
  [STT](https://openrouter.ai/docs/guides/overview/multimodal/stt)
- Frameworks: [LiveKit RealtimeModel](https://docs.livekit.io/reference/python/v1/livekit/plugins/openai/realtime/realtime_model.html),
  [Pipecat OpenAI realtime](https://docs.pipecat.ai/server/services/s2s/openai),
  [OpenAI Agents SDK realtime](https://openai.github.io/openai-agents-python/realtime/guide/)
