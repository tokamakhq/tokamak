package middlewares

import (
	"bytes"
	"io"

	"github.com/gin-gonic/gin"
)

// rawBodyContextKey holds the untouched request body for handlers that must
// forward it verbatim.
const rawBodyContextKey = "tokamak_raw_request_body"

// rawBodyTooLargeKey marks a request whose body exceeded MaxRawBodyBytes.
const rawBodyTooLargeKey = rawBodyContextKey + ".too_large"

// MaxRawBodyBytes bounds what CaptureRawBody will hold in memory. Passthrough
// buffers the whole request because it has to replay the exact bytes upstream,
// so this is the ceiling on that buffer. Generous enough for a large multi-turn
// Claude Code payload with inlined file contents.
const MaxRawBodyBytes = 32 << 20 // 32 MiB

// CaptureRawBody reads the request body, stashes it on the context for later
// verbatim forwarding, and refills c.Request.Body so the normal
// ShouldBindJSON path still works.
//
// Needed because gin's binding consumes the body: a passthrough forward that ran
// after binding would have to re-marshal the parsed struct, which silently drops
// any field Tokamak's request types do not declare — exactly the corruption
// passthrough exists to avoid.
//
// Over-large bodies are left alone rather than rejected here: binding will fail
// on its own with the endpoint's own error shape, and this helper should not
// invent a second one. RawBody then reports false and the caller falls back to
// the transformed path.
//
// Idempotent: a request already captured (the model gate captures generation
// bodies before traffic-guard) keeps its first capture, and the body is not
// read a second time.
func CaptureRawBody(c *gin.Context) {
	if c.Request == nil || c.Request.Body == nil {
		return
	}
	if _, done := c.Get(rawBodyContextKey); done || RawBodyTooLarge(c) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, MaxRawBodyBytes+1))
	if err != nil {
		// Restore what we can; binding will surface the real failure.
		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	if len(raw) > MaxRawBodyBytes {
		c.Set(rawBodyTooLargeKey, true)
		return
	}
	c.Set(rawBodyContextKey, raw)
}

// RawBodyTooLarge reports that CaptureRawBody saw a body past MaxRawBodyBytes,
// so a handler can answer 413 instead of "body required".
func RawBodyTooLarge(c *gin.Context) bool {
	if c == nil {
		return false
	}
	v, ok := c.Get(rawBodyTooLargeKey)
	return ok && v == true
}

// RawBody returns the body captured by CaptureRawBody. ok is false when nothing
// was captured (no body, a read error, or a body past MaxRawBodyBytes), in which
// case callers must NOT attempt a byte-for-byte forward.
func RawBody(c *gin.Context) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	value, exists := c.Get(rawBodyContextKey)
	if !exists {
		return nil, false
	}
	raw, ok := value.([]byte)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}
