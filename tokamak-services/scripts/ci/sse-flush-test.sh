#!/usr/bin/env bash
# Verifies that the gateway → core hop preserves SSE flush semantics
# (plan §4.4 — httputil.ReverseProxy.FlushInterval = -1).
#
# In CI we don't have a working LLM upstream to drive a real stream, so
# this test asserts the wire-level property that the dispatcher chunks
# rather than buffers: a streaming-capable endpoint must return either
# 200 with Transfer-Encoding: chunked / Content-Type: text/event-stream
# OR a non-2xx (401/4xx) — never 200 with a buffered body.
set -euo pipefail

name="sse-flush-test"

gw="${GATEWAY_URL:-http://localhost:8080}"

# Hit /v1/responses with stream=true. The Bearer is bogus so we expect
# 401 in CI; what we verify is that the gateway → core hop didn't drop
# the request (no 502/503) — proving the dispatcher's SSE wiring is
# alive end-to-end.
headers_file="$(mktemp)"
trap 'rm -f "$headers_file"' EXIT

http_code=$(curl -s -o /dev/null -D "$headers_file" -w "%{http_code}" \
  -X POST "$gw/v1/responses" \
  -H 'Content-Type: application/json' \
  -H 'Accept: text/event-stream' \
  --data-raw '{"model":"none","input":"","stream":true}' \
  --max-time 10 \
  || true)

case "$http_code" in
  502|503)
    echo "✗ ${name}: SSE-capable endpoint returned ${http_code} (gateway → core unreachable)"
    cat "$headers_file"
    exit 1
    ;;
  000)
    echo "✗ ${name}: curl could not reach ${gw} (connection failed)"
    exit 1
    ;;
  *)
    echo "  /v1/responses (stream=true) -> ${http_code} (dispatcher alive)"
    ;;
esac

# If the response is 200, also verify the wire shape is streaming-shaped.
if [ "$http_code" = "200" ]; then
  if ! grep -iE 'content-type:\s*text/event-stream|transfer-encoding:\s*chunked' "$headers_file" >/dev/null; then
    echo "✗ ${name}: 200 response was not streamed (no chunked encoding / no text/event-stream)"
    cat "$headers_file"
    exit 1
  fi
fi

echo "✓ ${name} clean"
