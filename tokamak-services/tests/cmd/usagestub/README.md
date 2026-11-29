# Local usage stub

`usagestub` is a deterministic, credential-free HTTP upstream for local tests.
It never calls an upstream provider, reads a secret file, connects to a
database, or stores request bodies. Bind it to loopback for local runs:

```sh
go run ./cmd/usagestub -addr 127.0.0.1:9876
```

The isolated dev Compose service may retain its container-facing invocation:

```sh
go run ./cmd/usagestub -addr :9876
```

Do not point this command at a deployed or public endpoint. The performance
manifest accepts only literal loopback `http://` endpoints and the Python tools
reject inherited credential/provider/proxy settings.

## Routes and deterministic models

Both bare and `/v1` paths are served.

| Model | Behavior |
|---|---|
| `usagestub-mini` | Native success with 13 input / 7 output tokens and 3 cached input tokens; Messages also reports 2 cache-creation tokens (1 one-hour), Responses reports 2 reasoning tokens. |
| `usagestub-zero` | Same native shapes with explicit zero usage fields. |
| `usagestub-error` | Configured HTTP error (default 500), preserving each dialect's error envelope. Any model containing `error` follows this case for legacy alias coverage. |
| `usagestub-delay` | Bounded pre-header delay from `-delay`; cancellation stops waiting. |
| `usagestub-idle` | Bounded native stream idle pause after the first event; cancellation stops the stream. |
| `usagestub-terminate` | Emits a bounded prefix and closes without final usage/stop evidence; non-streaming requests are rejected. |

The exact synthetic counts can be changed with bounded flags such as
`-input-tokens`, `-output-tokens`, `-cached-tokens`, `-cache-create-tokens`,
`-cache-create-1h-tokens`, `-reasoning-tokens`, and `-image-count`. Delays are
bounded to one minute; token counts, image count, error status and termination
frame count are validated at startup. Values are test fixtures, not tokenizer
measurements, billing prices or customer records.

## Native routes

- `POST /v1/chat/completions`: existing Chat JSON/SSE wire shape, including its
  unconditional final usage chunk and `data: [DONE]`.
- `POST /v1/messages`: Anthropic-shaped JSON and named native SSE events ending
  in `message_stop`; no Chat `[DONE]`.
- `POST /v1/responses`: Responses-shaped JSON and named native SSE events ending
  in `response.completed`; no Chat `[DONE]`.
- `POST /v1/images/generations` and `/v1/images/edits`: bounded JSON and
  multipart edit requests with synthetic base64 output and exact usage.
- The Images streaming form and Responses persistence endpoints are deliberately
  not part of this minimal slice and fail explicitly rather than emulating a
  different protocol.

Request bodies are bounded to 2 MiB. Streams observe request cancellation and
write failures. Messages cache fields and Responses reasoning fields are native
wire details; zero is explicit and is never rewritten as missing.

The coordinator owns serial validation. The command's regression and native
unit tests are in this directory; do not use this stub for real inference or
provider/financial calls.
