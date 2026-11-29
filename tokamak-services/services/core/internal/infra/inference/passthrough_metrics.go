package inference

import (
	"context"
	"errors"
	"net/http/httptrace"

	"tokamak/core/internal/domain/inferencemetrics"
)

// streamEndReason names why a stream the client was reading ended
// (tokamak_inference_stream_end_total).
//
// A client that went away wins over an upstream failure: once nobody is
// reading, whatever the upstream did next is not what cut the stream.
func streamEndReason(clientGone, upstreamFailed, idleFired bool, upstreamErr error) string {
	switch {
	case clientGone:
		return inferencemetrics.StreamEndClientGone
	case idleFired:
		return inferencemetrics.StreamEndIdleTimeout
	case errors.Is(upstreamErr, context.DeadlineExceeded):
		return inferencemetrics.StreamEndMaxLifetime
	case upstreamFailed:
		return inferencemetrics.StreamEndUpstreamError
	default:
		return inferencemetrics.StreamEndComplete
	}
}

// upstreamConnTrace counts, per upstream attempt, whether the transport handed
// back an idle pooled connection or dialled a new one
// (tokamak_upstream_conn_reused_total). It is shared and stateless: GotConn
// runs once per connection obtained, and httptrace composes it with any trace
// already on the context (otelhttp's).
var upstreamConnTrace = &httptrace.ClientTrace{
	GotConn: func(info httptrace.GotConnInfo) {
		inferencemetrics.ObserveUpstreamConn(info.Reused)
	},
}
