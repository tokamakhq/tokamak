package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

// scopePeekLimit bounds how much of a request body the scope resolver may
// read. It is process-wide because resolveRequestScope takes an
// *http.Request and is reached from several call sites that hold no
// Config; the value is written once during router construction and only
// read afterwards, so an atomic keeps that honest without threading a
// parameter through every caller.
var scopePeekLimit atomic.Int64

func init() { scopePeekLimit.Store(1 << 20) }

func setScopePeekLimit(n int64) {
	if n > 0 {
		scopePeekLimit.Store(n)
	}
}

// limitRequestBody caps the inbound body at the route class's ceiling.
//
// Two mechanisms, because one is not enough. A declared Content-Length over
// the limit is refused immediately, before a byte is read — the cheap case,
// and the one a well-behaved client hits. A chunked or lying Content-Length
// is bounded by http.MaxBytesReader, which fails the read once the limit is
// passed; that is what stops a body that claims 1 KiB and sends 10 GiB.
//
// Before this the gateway read every JSON body into memory in full to look
// for a scope, checked the 1 MiB cap AFTER the allocation, and separately
// buffered every non-JSON body whole so the proxy could rewind it. Neither
// path had a ceiling.
func limitRequestBody(cfg Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body == nil || c.Request.Body == http.NoBody {
			c.Next()
			return
		}
		if isHealthProbe(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		class := classForContext(c)
		limit := cfg.maxBodyBytes(class)
		if limit <= 0 {
			c.Next()
			return
		}
		if c.Request.ContentLength > limit {
			rejectOversizedBody(c, class, limit)
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		stopDeadline := setBodyReadDeadline(c, cfg.bodyReadDeadline(class))
		defer stopDeadline()
		c.Next()
	}
}

// setBodyReadDeadline bounds how long a caller may take to SEND its request.
//
// The size ceiling alone is not enough, and reasoning that it was is what left
// this open: MaxBytesReader bounds total BYTES, not DURATION. A client can
// drip a chunked body forever while staying under the byte cap, and because
// concurrency admission runs before body limiting, enough such connections
// occupy every in-flight slot and shed unrelated traffic with 503 — a
// slow-loris that moved from the header phase to the body phase.
//
// A read deadline is the right instrument precisely because it is asymmetric:
// http.Server's read side governs the REQUEST only, so bounding it cannot
// truncate an SSE stream or a long generation, which are response-side. That
// is the distinction the write deadline gets wrong and this one gets right.
//
// Per class, because a 256 MiB upload over a slow link legitimately takes
// minutes while a control-plane POST does not.
// bodyDeadlineKey marks that this request carried a body read deadline, so a
// cancellation can be told apart from a client hanging up. It lives on the
// REQUEST context rather than the gin context because the only consumers are
// the ReverseProxy error handlers, which see *http.Request and nothing else.
type bodyDeadlineKeyType struct{}

var bodyDeadlineKey bodyDeadlineKeyType

var errRequestBodyDeadline = errors.New("request body read deadline exceeded")

type bodyDeadline struct {
	io.ReadCloser
	state     atomic.Int32
	remaining int64
	timer     *time.Timer
}

func (body *bodyDeadline) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if body.remaining > 0 {
		body.remaining -= int64(count)
	}
	if err == io.EOF || body.remaining == 0 { //nolint:errorlint // io.Reader contract: EOF is returned unwrapped
		body.finish()
	}
	var timeout net.Error
	if body.state.Load() == 1 && errors.As(err, &timeout) && timeout.Timeout() {
		err = errors.Join(errRequestBodyDeadline, err)
	}
	return count, err
}

type bodyDeadlineWriter struct {
	gin.ResponseWriter
	body *bodyDeadline
}

func (writer *bodyDeadlineWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

func (writer *bodyDeadlineWriter) WriteHeader(status int) {
	if status >= http.StatusOK {
		writer.body.finish()
	}
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *bodyDeadlineWriter) WriteHeaderNow() {
	writer.body.finish()
	writer.ResponseWriter.WriteHeaderNow()
}

func (writer *bodyDeadlineWriter) Write(data []byte) (int, error) {
	writer.body.finish()
	return writer.ResponseWriter.Write(data)
}

func (writer *bodyDeadlineWriter) WriteString(data string) (int, error) {
	writer.body.finish()
	return writer.ResponseWriter.WriteString(data)
}

func (writer *bodyDeadlineWriter) Flush() {
	writer.body.finish()
	writer.ResponseWriter.Flush()
}

func (body *bodyDeadline) finish() {
	if body.state.CompareAndSwap(0, 2) {
		body.timer.Stop()
	}
}

func setBodyReadDeadline(c *gin.Context, d time.Duration) func() {
	if d <= 0 {
		return func() {}
	}
	body := &bodyDeadline{ReadCloser: c.Request.Body, remaining: c.Request.ContentLength}
	ctx, cancel := context.WithCancel(c.Request.Context())
	controller := http.NewResponseController(c.Writer)
	fired := make(chan struct{})
	body.timer = time.AfterFunc(d, func() {
		defer close(fired)
		if body.state.CompareAndSwap(0, 1) {
			_ = controller.SetReadDeadline(time.Now())
			cancel()
		}
	})
	c.Request = c.Request.WithContext(context.WithValue(ctx, bodyDeadlineKey, body))
	c.Request.Body = body
	c.Writer = &bodyDeadlineWriter{ResponseWriter: c.Writer, body: body}
	return func() {
		body.finish()
		if body.state.Load() == 1 {
			<-fired
		}
		cancel()
	}
}

// bodyDeadlineFired reports whether this request's body deadline has passed.
// Used to distinguish our own timeout from a client disconnect, which reach
// the error handler as the same context.Canceled.
func bodyDeadlineFired(r *http.Request) bool {
	if r == nil {
		return false
	}
	body, ok := r.Context().Value(bodyDeadlineKey).(*bodyDeadline)
	return ok && body.state.Load() == 1
}

func rejectOversizedBody(c *gin.Context, class routeClass, limit int64) {
	metricBodyRejections.WithLabelValues(string(class)).Inc()
	log.Warn().
		Str("path", c.Request.URL.Path).
		Str("class", string(class)).
		Int64("limit_bytes", limit).
		Int64("content_length", c.Request.ContentLength).
		Msg("gateway refused request: body exceeds class limit")
	c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
		"error":       "request body too large",
		"code":        "body_too_large",
		"limit_bytes": limit,
	})
}
