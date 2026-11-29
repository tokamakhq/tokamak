# Voice: transcription, speech and Realtime

Core serves three OpenAI voice surfaces: `POST /v1/audio/transcriptions` (a
passthrough forward, like images), `POST /v1/audio/speech` (text read aloud
by a Realtime model, one verified sentence at a time) and the OpenAI Realtime
GA API over WebSocket and WebRTC (a relay that core holds open). All use
inference keys and the normal credit gate; none adds a new billing system.
The design records are [docs/plans/voice-tts-stt-realtime.md](../../../docs/plans/voice-tts-stt-realtime.md)
and [docs/plans/tts-speech-endpoint.md](../../../docs/plans/tts-speech-endpoint.md);
the customer guide is `tokamak-docs/content/docs/developers/api-reference/{audio,speech,realtime}.mdx`.
Every audio setting is edited on the platform console's **Audio** page
([Settings](#settings)).

| Route | Handler | Producer (`billingroute`) | `token_usage.source` |
|---|---|---|---|
| `POST /v1/audio/transcriptions` | `handlers/audio` | `audio.transcriptions` | `transcription` |
| `POST /v1/audio/speech` | `handlers/realtime` `Speech` | `audio.speech` | `speech` |
| `GET /v1/realtime` (WebSocket upgrade, `?model=` or `?intent=transcription`) | `handlers/realtime` `Connect` | `realtime.turn` | `realtime` (turn), `realtime_transcribe` (input transcription) |
| `POST /v1/realtime/client_secrets` | `ClientSecrets` | none (mints a token, never bills) | — |
| `POST /v1/realtime/calls` (WebRTC SDP offer, `application/sdp` or multipart) | `Calls` | `realtime.call_turn` | as WebSocket |
| `POST /v1/realtime/calls/:call_id/hangup` | `Hangup` | none | — |

Not served: `/v1/audio/translations` (retiring and reports no usage), `/v1/realtime/translations`, SIP verbs, and the beta API
(`/v1/realtime/sessions`, `OpenAI-Beta: realtime=v1`).

## Pricing units

Migration-free: pricing lines are rows of `provider_models.pricing`.

| Unit | Meaning |
|---|---|
| `per_1k_audio_input_tokens`, `per_1k_audio_cache_read_tokens`, `per_1k_audio_output_tokens` | Realtime audio tokens (micro-USD per 1K) |
| `per_1k_image_input_tokens`, `per_1k_image_cache_read_tokens` | Realtime image input tokens |
| `per_1k_audio_input_seconds` | Transcription, micro-USD per **1,000 seconds** (`gpt-transcribe` $0.000075/s = 75000) |

A realtime model must price prompt, completion, audio input and audio output
(`billingceiling.DialectRealtime` refuses it as unboundable otherwise). Absent
cached-audio lines rate at the audio input rate and absent image lines at the
text prompt rate — never zero. A transcription model needs the seconds line
(`DialectTranscription`); the billing boot readiness check judges it by
the same rule (`AdmissionBillable`) and accepts it as priced.

## Transcription

`handlers/audio` parses the multipart body, rewrites `model` to the provider's
id (`passthrough.RewriteMultipartField`), and forwards it. The admission bound
is `Admission.AudioSeconds`: the duration the file's container states
(`handlers/audio/duration.go`), rounded up, plus one second. It reads every
container OpenAI accepts, and where a header states a duration it takes the
larger of that and the duration of the audio actually present, since a header
can state less than the file carries and the provider bills what it decodes:
WAV (data bytes to the end of the file over the byte rate, for PCM, float or
G.711 only, with the block, sample size and byte rate agreeing), FLAC (STREAMINFO and a CRC-checked
frame walk), MP3 (every frame, so VBR is exact), MP4/M4A (`mvhd`/`mdhd`, and
per audio track its `stts`, its fragment runs summed and their furthest end —
a browser's MediaRecorder writes fragments — and its sample count times the
codec's frame length, with an Opus sample's read from its TOC), Ogg Opus (last granule and every packet's TOC
duration) and Ogg Vorbis (last granule and packets × half the long block),
and WebM (`Duration`, the end of the last block's audio — its time plus every
frame laced into it, an Opus frame's from its TOC byte — and each track's
frames added up, since blocks may share a timecode). Ogg FLAC is not bounded. No
bitrate floor stands in for a duration: silence under Opus DTX or AAC
compresses to 0.5–3 kbit/s, so a size-derived bound under-admits long, quiet
recordings and their settlement would trip the over-ceiling breaker. A file
whose duration cannot be read is **unboundable** (`Admission.AudioUnbounded`):
a charged organization gets 422, an uncharged one is served. The fixtures in
`handlers/audio/testdata` carry the seconds `gpt-transcribe` billed for each.
Settlement reads `usage.type = "duration"` / `usage.seconds` (rounded up) from
the JSON answer or the final `transcript.text.done` SSE event and rates it on
the seconds line; the row carries the explicit cost because it has no tokens.

`response_format=text` is sent upstream as `json` and turned back into
`text/plain` by an output filter, so usage is never lost. `srt`, `vtt`,
`verbose_json` and `diarized_json` are refused with 400 `unsupported_value`
(`gpt-transcribe` refuses them; `srt`/`vtt` carry no usage to bill).

## Realtime sessions

`Connect` resolves the model (catalog, `openai` provider, realtime pricing),
refuses a key a guardrail policy applies to unless the policy allows
unscreened voice (403 `guardrail_policy_unsupported`: audio cannot be
screened; [guardrails.md](guardrails.md#voice)), checks the per-org
cap, and runs an **affordability probe** — admits one worst-case turn (for
`intent=transcription`, one 30-second item on the first priced transcription
model) and
abandons it — so an unfunded organization gets 402 before the upgrade. It then
dials OpenAI with the provider key, sends an initial `session.update` that
sets `turn_detection.create_response=false` and the output cap, waits for
`session.updated`, and only then accepts the client's upgrade (subprotocol
`realtime`). The client sees a `session.created` that presents its own
settings.

Per session (`session.go`):

- **Turns.** Every `response.create` is admitted on the credit gate before it
  is forwarded (`meter.openTurn`, ceiling = context window at the dearest
  input rate + output cap at the dearest output rate). With server or semantic
  VAD, core itself sends the `response.create` on
  `input_audio_buffer.committed`, so no turn starts unadmitted. A refused turn
  sends the client an `error` event (`insufficient_quota`, or
  `billing_unavailable` for an outage) and closes with 1008.
- **Settlement.** Each `response.done` settles its own turn from
  `response.usage` (text/audio/image, cached split; `usage.go`). An input
  transcription settles on the transcription model from
  `conversation.item.input_audio_transcription.completed`. A turn with no
  usage settles as `usage_not_reported`; an `error` for a pending
  `response.create` releases its hold.
- **Controls.** `session.update` is rewritten: `model` is dropped,
  `max_output_tokens` is lowered to `TOKAMAK_CORE_REALTIME_OUTPUT_CAP` (on a
  WebRTC call, a turn the browser starts over its data channel is admitted at
  its own `max_output_tokens` as `response.created` reports it, up to the
  model's limit; `"inf"` is that limit),
  `create_response` is kept off upstream (and echoed back as the client set
  it), and an input transcription model must resolve to a priced catalog model.
- **Lifetime.** `TOKAMAK_CORE_REALTIME_MAX_SESSION_SECONDS` (900),
  `TOKAMAK_CORE_REALTIME_IDLE_TIMEOUT_SECONDS` (300), 15 s keepalive pings, and
  a 10 s drain on close so in-flight turns settle.
- **Cap.** `TOKAMAK_CORE_REALTIME_MAX_SESSIONS_PER_ORG` (20) per organization
  (a caller with none has its own), as two limits: open WebRTC calls across
  replicas — each takes one of the cap's slot keys (`realtime:slot:…`) with
  `SetNX` before its offer goes upstream, freed when the call is forgotten, so
  racing offers cannot exceed it, and a store error places no call — and
  WebSocket sessions **per core replica**, in memory.
- `TOKAMAK_CORE_REALTIME_ENABLED=false` makes the four realtime routes 404
  (transcription is unaffected).

Every row of a session carries `client_session_id` = the WebSocket session id
(`sess_tk_…`) or the WebRTC call id (`rtc_…`). Its `request_id` is the turn's
own execution id, not the HTTP request's: every turn runs under one upgrade
request, and `token_usage` keeps `request_id` unique until it is partitioned
(000071), so a shared id kept the first turn's row and dropped the rest as
replays. The same holds for each sentence attempt of a speech request. The
HTTP request id the client saw is kept in `upstream_request_id`, as
passthrough keeps it, so a row still joins the gateway's logs.

## Browser tokens (`tkrt_`)

`POST /v1/realtime/client_secrets` (API key or JWT) returns
`tkrt_<delegation JWT>`: the gateway's own 60-second core-access delegation
token for the caller, stored in the realtime store under
`realtime:token:<sha256>` with its model and session settings. It is **single
use** (`GetDel` on first use) and model-bound.

The gateway (`internal/server/realtime.go`) accepts it only on `/v1/realtime`
and `/v1/realtime/calls`, as a bearer or as the
`openai-insecure-api-key.<token>` WebSocket subprotocol; it verifies the
signature with its own JWKS, charges the token's principal the same rate
limit, 404 budget and key-class gate as any credential, and forwards it with
`X-Tokamak-Realtime-Ephemeral` (stripped from ingress). A non-`tkrt_` value
in the subprotocol is refused; `tkrt_` on any other route is refused, and the
bare JWT is no credential at the edge (the gateway resolves bearers through
auth, which refuses it — verified live). Core then consumes the record; a
registered client secret that reaches core without the gateway's mark is used
up and refused, so it never opens a session without its single-use binding.

## WebRTC calls

`Calls` forwards the offer to OpenAI's `/v1/realtime/calls` as multipart with
the controlled session, returns the answer with `Location:
/v1/realtime/calls/<id>`, and attaches a **sideband control channel**
(`wss …/realtime?call_id=`) where it meters exactly as for a WebSocket session
(media flows browser ↔ OpenAI directly). The call record (including the
caller's auth context and usage attribution) is saved under
`realtime:call:<id>`; the replica running the control channel holds
`realtime:lease:<id>` (15 s TTL, renewed every 5 s). A sweeper every 10 s
re-attaches any call whose lease lapsed, so a core restart does not leave a
call unmetered; one whose model is no longer served is hung up instead (its
record stays until the hangup succeeds; a lookup that fails is retried, not
taken as an answer). Each attach holds the lease under its own token, so an
attach that ended cannot free its successor's lease.

How a control channel ends decides what happens to the call:

| Ended by | Then |
|---|---|
| The 15-minute expiry, or a turn billing refuses | Hung up, then forgotten; the browser would otherwise go on being served unmetered |
| The channel dropping (including after a hangup) | Attached again after 1 s by the same replica, with the same session, so turns in flight keep their tickets and settle from the `response.done` the new channel delivers. OpenAI answers 404 for a call that ended (verified live): that call is forgotten |
| An attach failing any other way (blip, 5xx, timeout) | Retried up to 5 times, then left to a sweep; a call is never hung up for a failure of ours |
| Replica drain or lost lease | Handed over (below) |

A call's record is deleted only once its hangup succeeded (404 counts);
otherwise a sweep retries, and the record expires with the call.

A generation settled unreported (after a re-attach, a handover drain, or a
replica giving up) has its claim marked `released`; whichever replica later
sees it report takes the mark with one atomic `Swap` (`released` → its
owner; a Lua compare-and-set on Redis) and bills it from its usage, so a
live claim is never taken and two replicas cannot both bill a late report.
A report that arrives while its own replica is still releasing it is billed
there, and the mark is then not written.

A turn that starts while the channel is being re-attached reports its
`response.created` to no channel: its `response.done` on the new channel
claims it, admits it and settles it from its own usage (the same holds for a
transcribed item). A carried turn the new channel never reports (its
`response.done` went to no channel) is settled with no rated figure two
minutes after the re-attach, rather than held until the call ends; if it does
report later (a long turn), it is admitted again then and settled from its
usage.

`Hangup` is refused (404) for any user but the call's creator, and works on
a call whose model has since been deactivated (the provider is found
including inactive models).

A replica that hands a call over (drain, lost lease) releases the lease at
once and **does not cancel** the responses in flight: the user is still
hearing the answer, so it keeps its control channel for up to 10 s to settle
them from their own `response.done`. Cancelling is only for a call that has
ended (hangup, expiry, credit refused). While two replicas' control channels
are attached they see the same events, so each response and committed item is
claimed first (`realtime:claim:<call>:<kind>:<id>`, `SetNX`); only the holder
admits, starts and settles it.

A call's input transcription is metered on the model the call was created
with (kept in the call record) or the one the browser later names in a
`session.update` over its data channel, read from `session.updated`; a model
that is not a priced catalog model is turned off with a `session.update`.
Each committed item is bounded on the session's input audio timeline, from
the previous commit point to the end of the audio so far. On a call that
timeline is the time since the call started (its audio arrives in real time
as WebRTC media core never sees, so no byte count exists); on a WebSocket
session it is the appended bytes at the input rate upstream reports in
`session.updated` (a rate a client asks for only ever lowers it, a longer
bound, until upstream confirms it, so a refused or ignored rate cannot shrink
the admission). The commit point is the VAD's `audio_end_ms` when it reports
one, since a VAD commit can leave audio after it in the buffer for the next
item.

The store is Redis when configured (`infra/realtimestore`), in-memory
otherwise (single replica only).

A file transcription is refused the same way (403
`guardrail_policy_unsupported`) for a key whose guardrail policy does not
allow unscreened voice: the recording goes to the provider as uploaded.

Voice models are not in the agent-facing `GET /v1/models` list
([models.md](models.md)); they are served by id, and `/v1/audio/transcriptions`
refuses the Realtime-only ones (`gpt-live-*`, `gpt-realtime*`) with 400
`unsupported_value`, where OpenAI's file endpoint answers 404 "Invalid URL".

## Speech

`handlers/realtime/speech.go`, on the Realtime machinery rather than
OpenAI's speech endpoint, whose TTS models shut down on 2027-01-06.

1. The request is OpenAI's (`model`, `input`, `voice`, `instructions`,
   `response_format`, `speed`, `stream_format`). A request naming an OpenAI
   TTS model (`tts-1`, `tts-1-hd`, `gpt-4o-mini-tts`) or none uses
   `TOKAMAK_CORE_SPEECH_MODEL` (default `openai/gpt-realtime-2.1-mini`). Formats:
   `wav` (default) and `pcm`, what a Realtime model emits; compressed formats
   are refused (the only pure-Go MP3 encoder is LGPL). `speed` is 0.25–1.5,
   OpenAI's Realtime range.
2. The input is screened by the organization's guardrail policy like a
   prompt (`guardrailhook.Screen`), then split into sentences
   (`speech_text.go`).
3. The whole request's bound is admitted once and abandoned (a 402 before
   any audio), and counts against the realtime per-org session cap.
4. One Realtime WebSocket per model: audio out, VAD off, the voice and speed,
   and instructions confining the model to the text between `<read>` tags.
   Each sentence is an **out-of-band** `response.create`
   (`conversation: "none"`, the sentence as its `input`), so the context does
   not grow, bounded by the sentence (`input ≤ bytes + framing`,
   `output = 64 + 8 × characters`, within the output cap) and admitted and
   settled as its own turn.
5. The turn's `response.output_audio_transcript.done` is checked against the
   sentence (`readBack`): nearly every plain word in order, and no more words
   than the sentence's spoken form allows, so "four eight two one three" and
   "dot ai" pass while an answer, or an answer appended to the read-back,
   fails. A sentence mostly in a script written without spaces (Han, kana,
   Thai, Lao, Khmer, Myanmar) is compared letter by letter instead, with 80%
   recall, since a transcript may write a word in another script; such text
   is split at `。！？` and, past 300 bytes, on a character boundary. A failed attempt is settled (billed) with
   `finish_reason = retried_unverified` and retried up to
   `TOKAMAK_CORE_SPEECH_RETRIES` times, then once on
   `TOKAMAK_CORE_SPEECH_FALLBACK_MODEL` when set; still failing, the request
   answers 502 `speech_unverified` (a stream ends; SSE with an `error` event).
6. Only verified audio is emitted: a WAV or PCM body, chunked audio
   sentence by sentence (`stream_format=audio`, a streaming WAV header), or
   OpenAI's `speech.audio.delta` / `speech.audio.done` (with usage) events.
   `X-Tokamak-Execution-Id` lists every attempt's execution id on a whole
   body or a refusal (a 502 included). A stream sends its headers with the
   first sentence, so there it names that sentence's attempts, and the
   closing SSE event (`speech.audio.done` or `error`) carries all of them in
   `execution_ids`.

Measured on 2026-11-03 against OpenAI: with the tags, 30/30 sentences read
verbatim on `gpt-realtime-2.1` and 29/30 on `-mini` (the miss is what the
check and retry are for); about $0.027 per minute of speech on `-mini` and
$0.10 on `gpt-realtime-2.1` (20 audio tokens per second; `speed` does not
change it).

## Settings

All thirteen audio settings are **hot**: `handlers/realtime` reads them from
`config.Runtime()` per request (`Handler.conf`; a number outside
`adminconfig.AudioIntBounds` is held at the nearer bound and logged once, except
that a negative per-org cap takes the default 20 rather than 0, which is no cap), so a change applies on the writing replica at
once and on the others within the 30 s admin-config poll. A Realtime
session keeps the limits it opened with. The platform console's **Audio**
page edits them as one form through `GET/PUT /v1/admin/audio-settings` and
`DELETE /v1/admin/audio-settings/override` (`admin.settings.manage`,
`handlers/adminconfig/audio.go`): a save is validated whole before any key is
written, through the same override store, audit record and validators as
Platform settings, where the same keys appear under the Audio category. The
model dropdowns list the active catalog models priced on audio output
(Realtime) or per second (transcription), with a per-minute price.

| Setting | Default | Meaning |
|---|---|---|
| `TOKAMAK_CORE_SPEECH_ENABLED` | `true` | Serve `/v1/audio/speech` |
| `TOKAMAK_CORE_SPEECH_MODEL` | `openai/gpt-realtime-2.1-mini` | The model a request naming an OpenAI TTS model, or none, is read by |
| `TOKAMAK_CORE_SPEECH_FALLBACK_MODEL` | empty | Tried once for a sentence the default did not read back |
| `TOKAMAK_CORE_SPEECH_VOICE` / `_FORMAT` | `marin` / `wav` | Used when a request names none |
| `TOKAMAK_CORE_SPEECH_RETRIES` | `2` (0–5) | Attempts per sentence after the first |
| `TOKAMAK_CORE_SPEECH_MAX_INPUT_CHARS` | `4096` (1–4096) | Longest input |
| `TOKAMAK_CORE_REALTIME_ENABLED` | `true` | Serve the four Realtime routes |
| `TOKAMAK_CORE_REALTIME_TRANSCRIPTION_MODEL` | empty | What a transcription-only session is admitted on first; empty tries the built-in order |
| `TOKAMAK_CORE_REALTIME_MAX_SESSION_SECONDS` | `900` (60–3600) | Session length |
| `TOKAMAK_CORE_REALTIME_IDLE_TIMEOUT_SECONDS` | `300` (30–3600) | WebSocket idle timeout |
| `TOKAMAK_CORE_REALTIME_OUTPUT_CAP` | `4096` (64–4096) | Output tokens per response |
| `TOKAMAK_CORE_REALTIME_MAX_SESSIONS_PER_ORG` | `20` (0–1000) | The per-org cap |

## Gateway

`/v1/audio` is `classInference`; `/v1/realtime` is `classRealtime`: global
pool only, inference timeout, and the upgrade's read/write deadlines are
cleared so a session is not cut at the HTTP timeout. Both are
`KeyClassInference`. CORS exposes `Location` for the WebRTC answer.

## Enabling on a deployment

Nothing is served until the catalog has the models:

1. An `openai`-kind (or `custom` OpenAI-shaped) provider whose key may call
   the Realtime and transcription APIs.
2. Its synced provider models activated and priced from OpenAI's list rates —
   `gpt-realtime-2.1` / `gpt-realtime-2.1-mini` with all eight token lines
   above plus `token_limits.context_length` (the turn ceiling's input bound;
   128,000 is assumed when absent), and `gpt-transcribe` (plus any realtime
   transcription model a session may name) with `per_1k_audio_input_seconds`.
   Set them in the console's model pages or `PATCH
   /v1/admin/models/provider-models/:id`.
3. Redis configured for core when it runs more than one replica (tokens and
   WebRTC calls must be visible to every replica).

Verified end to end on a local AUTHORITY stack with an ENFORCED wallet
(2026-11-02): transcription in every served format, WebSocket sessions with
VAD and explicit turns, client secrets, WebRTC calls with an API key and a
client secret, 402 for an unfunded organization, the official Python and
Node SDKs, and a core restart during a WebRTC call (both turns settled once).
