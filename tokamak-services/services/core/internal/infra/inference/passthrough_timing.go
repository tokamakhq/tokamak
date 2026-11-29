package inference

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"tokamak/core/internal/domain/inferencemetrics"
)

// Upstream timing and the provider-attempt span.
//
// Nothing here changes a byte on the wire: the span lives on the request's
// context only (the upstream client's transport is not otelhttp-wrapped, so no
// traceparent is injected into a provider request), and the content detector
// reads the decoded copy the usage scanner already receives.

// upstreamTracer is resolved through the global provider, so it is the
// exporting SDK tracer when OTEL_ENABLED installed one (runtime/otel.go) and a
// non-recording no-op otherwise.
var upstreamTracer = otel.Tracer("tokamak-core/inference")

// attemptSpanKind is built once: span options are values, and rebuilding
// them per attempt would allocate even when tracing is off.
var attemptSpanKind = trace.WithSpanKind(trace.SpanKindClient)

// startAttemptSpan opens the span for one upstream attempt. Its attributes
// are code-owned enums and a small integer: no URL, header, credential,
// model, body or tenant identifier is ever attached. They are only built for
// a recording span, so with tracing off an attempt costs the no-op Start.
func startAttemptSpan(ctx context.Context, attempt int, endpoint inferencemetrics.Endpoint, stream bool, providerKind string) (context.Context, trace.Span) {
	ctx, span := upstreamTracer.Start(ctx, "inference.upstream_attempt", attemptSpanKind)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.Int("tokamak.inference.attempt", attempt),
			attribute.String("tokamak.inference.endpoint", endpoint.String()),
			attribute.Bool("tokamak.inference.stream", stream),
			attribute.String("tokamak.inference.provider_kind", inferencemetrics.ProviderKindLabel(providerKind)),
		)
	}
	return ctx, span
}

// endAttemptSpan closes an attempt span with its status class ("2xx" …
// "5xx", or "none" when no status line arrived). Nil-safe.
func endAttemptSpan(span trace.Span, status int) {
	if span == nil {
		return
	}
	if span.IsRecording() {
		span.SetAttributes(attribute.String("tokamak.inference.status_class", statusClassOf(status)))
		if status == 0 {
			// A fixed description: the transport error text can carry the
			// provider's internal host.
			span.SetStatus(codes.Error, "no response from the provider")
		} else if status >= 500 {
			span.SetStatus(codes.Error, "provider answered "+strconv.Itoa(status/100)+"xx")
		}
	}
	span.End()
}

func statusClassOf(status int) string {
	switch {
	case status <= 0:
		return "none"
	case status < 200:
		return "1xx"
	case status < 300:
		return "2xx"
	case status < 400:
		return "3xx"
	case status < 500:
		return "4xx"
	case status < 600:
		return "5xx"
	}
	return inferencemetrics.Other
}

// firstContentScanCap bounds how much of one SSE line the detector looks at.
// The fields it classifies on (`type`, `choices[].delta`'s keys) sit at the
// front of every dialect's event; a line longer than this is classified on
// its head and the rest is skipped, so the detector's memory is fixed.
const firstContentScanCap = 1024

// firstContentDetector finds the first server-sent event that carries
// generated content, as the client would see it:
//
//   - Anthropic Messages: a `content_block_delta` event (text, thinking or
//     tool-input delta);
//   - OpenAI Responses: any `response.*.delta` event (output text, reasoning,
//     refusal, function-call arguments);
//   - OpenAI chat completions: a chunk whose delta carries non-empty
//     `content`, `reasoning_content`, `reasoning` or `refusal`, or any
//     `tool_calls`.
//
// For any other endpoint family (generic) the first non-empty data event
// other than `[DONE]` counts. It is a byte matcher over the line head, not a
// JSON decoder: once it has fired every further Write is one branch.
type firstContentDetector struct {
	generic bool
	found   bool
	at      time.Time
	// The current line's head, and whether it was already classified because
	// it outgrew the head.
	buf        [firstContentScanCap]byte
	n          int
	classified bool
}

func newFirstContentDetector(endpoint inferencemetrics.Endpoint) *firstContentDetector {
	switch endpoint {
	case inferencemetrics.EndpointChat, inferencemetrics.EndpointMessages, inferencemetrics.EndpointResponses:
		return &firstContentDetector{}
	default:
		// the remaining endpoints use the generic detector
	}
	return &firstContentDetector{generic: true}
}

// Found reports when the first content event was seen.
func (d *firstContentDetector) Found() (time.Time, bool) {
	if d == nil || !d.found {
		return time.Time{}, false
	}
	return d.at, true
}

func (d *firstContentDetector) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !d.found {
		nl := bytes.IndexByte(p, '\n')
		chunk := p
		if nl >= 0 {
			chunk = p[:nl]
		}
		if !d.classified {
			copied := copy(d.buf[d.n:], chunk)
			d.n += copied
			if d.n == len(d.buf) && (nl < 0 || copied < len(chunk)) {
				d.classified = true
				d.classify()
			}
		}
		if nl < 0 {
			break
		}
		if !d.classified {
			d.classify()
		}
		d.n, d.classified = 0, false
		p = p[nl+1:]
	}
	return n, nil
}

func (d *firstContentDetector) classify() {
	if d.found {
		return
	}
	line := bytes.TrimRight(d.buf[:d.n], "\r")
	if !bytes.HasPrefix(line, sseDataPrefix) {
		return
	}
	payload := bytes.TrimSpace(line[len(sseDataPrefix):])
	if len(payload) == 0 || bytes.Equal(payload, sseDone) {
		return
	}
	if d.generic || sseEventCarriesContent(payload) {
		d.found, d.at = true, time.Now()
	}
}

var (
	sseDataPrefix = []byte("data:")
	sseDone       = []byte("[DONE]")
)

// sseEventCarriesContent classifies one data payload (see firstContentDetector).
func sseEventCarriesContent(payload []byte) bool {
	if t, ok := jsonStringValue(payload, `"type"`); ok {
		if bytes.Equal(t, []byte("content_block_delta")) {
			return true
		}
		if bytes.HasPrefix(t, []byte("response.")) && bytes.HasSuffix(t, []byte(".delta")) {
			return true
		}
	}
	i := bytes.Index(payload, []byte(`"delta"`))
	if i < 0 {
		return false
	}
	delta := payload[i:]
	for _, key := range chatContentKeys {
		if v, ok := jsonStringValue(delta, key); ok && len(v) > 0 {
			return true
		}
	}
	if j := bytes.Index(delta, []byte(`"tool_calls"`)); j >= 0 {
		rest := skipJSONSpace(delta[j+len(`"tool_calls"`):])
		if len(rest) > 0 && rest[0] == ':' {
			rest = skipJSONSpace(rest[1:])
			if len(rest) > 0 && rest[0] == '[' {
				if inner := skipJSONSpace(rest[1:]); len(inner) > 0 && inner[0] != ']' {
					return true
				}
			}
		}
	}
	return false
}

var chatContentKeys = []string{`"content"`, `"reasoning_content"`, `"reasoning"`, `"refusal"`}

// jsonStringValue returns the raw (still escaped) string value of the first
// occurrence of key in b that is followed by `:` and a string. A key followed
// by any other value is skipped and the next occurrence tried.
func jsonStringValue(b []byte, key string) ([]byte, bool) {
	for {
		i := bytes.Index(b, []byte(key))
		if i < 0 {
			return nil, false
		}
		b = b[i+len(key):]
		rest := skipJSONSpace(b)
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		rest = skipJSONSpace(rest[1:])
		if len(rest) == 0 || rest[0] != '"' {
			continue
		}
		rest = rest[1:]
		for j := 0; j < len(rest); j++ {
			switch rest[j] {
			case '\\':
				j++
			case '"':
				return rest[:j], true
			}
		}
		// The value runs past the scanned head: it is non-empty.
		return rest, true
	}
}

func skipJSONSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}

// timedObserver feeds the usage scanner first, exactly as before, and the
// content detector after it.
type timedObserver struct {
	scanner  io.Writer
	detector *firstContentDetector
}

func (o *timedObserver) Write(p []byte) (int, error) {
	n, err := o.scanner.Write(p)
	if !o.detector.found {
		_, _ = o.detector.Write(p)
	}
	return n, err
}
