# Stream lifetime and billing reservations

Core uses one shared upstream transport (1,024 idle connections globally, 64 per
host; HTTP/2 when negotiated; 10-second dial and TLS-handshake limits). This
accommodates 16 provider hosts at the per-host idle ceiling. Active connections
remain governed by traffic admission, not the idle pool. Billing clients share
a separate pool with 128 idle connections per host and 256 globally.

Three independent bounds apply to passthrough, without a per-request
`http.Client.Timeout`:

- `STREAM_TIMEOUT`: the hard whole-exchange ceiling, one hour by default,
  including terminal usage draining. Credential rotations do not reset it.
- `STREAM_IDLE_TIMEOUT`: upstream silence, five minutes by default. Client-side
  writes pause the idle clock; keep-alives do not reset upstream silence.
- Client disconnect does not shorten the remaining terminal-usage drain window.
  Draining retains the original whole-exchange ceiling and idle limit; it cannot
  extend either. Capacity lease loss still cancels immediately.

Stream-end metrics distinguish `client_gone`, `idle_timeout`, `max_lifetime`,
`upstream_error` and `complete`, in that precedence order. A client that left
before the upstream timed out remains `client_gone`.

The gateway cancels an unfinished request body when its class-specific upload
deadline fires and returns 408. Finishing the body or starting a final response
disarms this timer; time spent
streaming the response cannot become a body timeout.

`TOKAMAK_BILLING_MAX_REQUEST_DURATION` defaults to one hour. Above `DISABLED`,
boot rejects an environment value below `STREAM_TIMEOUT`. Unsafe admin overrides
are rejected before persistence; conflicting stored overrides are skipped with a
warning, preserving the valid environment baseline and access to the admin API.
The effective configuration is checked again before serving. The reaper retains its coupled
minimum age (maximum duration plus one-minute clock skew). This deliberately
trades slower abandoned-hold recovery for not stranding a live generation.
Deployments that retain a ten-minute reservation must lower `STREAM_TIMEOUT`
to ten minutes too. See [billing clocks](billing.md#22-core--the-attempt-clock).

This does not raise the production edge limit or prove a deployed 15-minute
stream settles. The deployment acceptance gate and a staging connection-reuse observation remain open, and the edge configuration is owned elsewhere.
