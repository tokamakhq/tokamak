package inference

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/config"
)

// Shipped values, used when no configuration snapshot is available (a nil
// config in tests) or a provider was built without the resolvers.
const (
	defaultStreamTimeout     = time.Hour
	defaultStreamIdleTimeout = 5 * time.Minute
	defaultStreamKeepAlive   = 15 * time.Second
)

// sseKeepAliveComment is an SSE comment line plus the blank line that ends an
// event. The SSE spec has clients ignore lines that start with ':', and the
// OpenAI and Anthropic SDKs, Claude Code and Codex all do.
const sseKeepAliveComment = ": keep-alive\n\n"

// errStreamIdle is what a body read returns once STREAM_IDLE_TIMEOUT has cut
// an upstream that stopped sending.
var errStreamIdle = errors.New("upstream sent nothing within the stream idle timeout")

// runtimeStreamKeepAlive and runtimeStreamIdleTimeout resolve their settings
// from the live configuration snapshot on every forward, so an operator can
// switch keep-alives off, or change either, without a restart. Zero or a
// negative value means off; anything else is clamped to config's bounds.
func runtimeStreamKeepAlive() time.Duration {
	if cfg := config.Runtime(); cfg != nil {
		return config.ClampStreamSetting(cfg.StreamKeepAliveInterval, config.MinStreamKeepAliveInterval, config.MaxStreamKeepAliveInterval)
	}
	return defaultStreamKeepAlive
}

func runtimeStreamIdleTimeout() time.Duration {
	if cfg := config.Runtime(); cfg != nil {
		return config.ClampStreamSetting(cfg.StreamIdleTimeout, config.MinStreamIdleTimeout, config.MaxStreamIdleTimeout)
	}
	return defaultStreamIdleTimeout
}

// exchangeCeiling is STREAM_TIMEOUT, or the shipped hour for a provider built
// without a config: a zero here would be a deadline that has already passed.
func (ip *InferenceProvider) exchangeCeiling() time.Duration {
	if ip == nil || ip.streamTimeout <= 0 {
		return defaultStreamTimeout
	}
	return ip.streamTimeout
}

// warnClampedStreamSetting says once, at construction, that an environment
// value is outside the bounds and which value is in effect instead; platform
// settings refuses such values, the environment cannot.
func warnClampedStreamSetting(key string, d, lo, hi time.Duration) {
	if in := config.ClampStreamSetting(d, lo, hi); in != d && d > 0 {
		log.Warn().Str("setting", key).Dur("configured", d).Dur("in_effect", in).
			Msg("stream setting outside its bounds; clamped")
	}
}

// keepAliveNow and idleTimeoutNow are the nil-safe reads: a provider built as
// a bare struct gets the shipped values rather than zero, which would read as
// "off".
func (ip *InferenceProvider) keepAliveNow() time.Duration {
	if ip == nil || ip.keepAlive == nil {
		return defaultStreamKeepAlive
	}
	return ip.keepAlive()
}

func (ip *InferenceProvider) idleTimeoutNow() time.Duration {
	if ip == nil || ip.idleTimeout == nil {
		return defaultStreamIdleTimeout
	}
	return ip.idleTimeout()
}

// isEventStream reports whether an upstream response is a successful SSE
// stream. Every one gets the buffering opt-out, compressed or not.
func isEventStream(status int, h http.Header) bool {
	if status < 200 || status > 299 {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Get("Content-Type"))), "text/event-stream")
}

// isPlainEventStream is an SSE stream whose bytes reach the client as plain
// text. Only those get keep-alives: a compressed stream is relayed encoded,
// and a comment written into it would corrupt the client's decoder.
func isPlainEventStream(status int, h http.Header) bool {
	if !isEventStream(status, h) {
		return false
	}
	return plainEncoding(h.Get("Content-Encoding"))
}

// plainEncoding reports whether a Content-Encoding leaves the body as is.
func plainEncoding(enc string) bool {
	enc = strings.TrimSpace(enc)
	return enc == "" || strings.EqualFold(enc, "identity")
}

// sseKeepAlive writes an SSE comment to the client whenever the upstream has
// been silent for the interval, so a reasoning model that emits nothing for a
// minute does not look like a dead connection to the proxies in front of
// Tokamak. Without it, NGINX's 60s read timeout and Cloudflare's 100s one cut
// streams that were still working, and the request was billed anyway.
//
// It sits between the metered delivery and the client writer. Response bytes
// pass through Write unchanged; the comments are written straight to the
// client, so they never reach the usage scanner (fed from the upstream reader)
// and never set the first-byte time. A comment is only written on an event
// boundary: an upstream that stalls halfway through an event gets none, since
// a comment line inside an event would become part of it.
type sseKeepAlive struct {
	mu       sync.Mutex
	next     io.Writer
	client   io.Writer
	flusher  http.Flusher
	interval time.Duration
	last     time.Time
	// tail holds the last bytes written, enough to see whether they end an
	// event: an empty line in any of the three SSE line endings.
	tail   []byte
	failed bool
	sent   int

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func newSSEKeepAlive(client http.ResponseWriter, next io.Writer, interval time.Duration) *sseKeepAlive {
	k := &sseKeepAlive{
		next:     next,
		client:   client,
		interval: interval,
		last:     time.Now(),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if f, ok := client.(http.Flusher); ok {
		k.flusher = f
	}
	go k.run()
	return k
}

func (k *sseKeepAlive) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	n, err := k.next.Write(p)
	k.last = time.Now()
	k.tail = append(k.tail, p[:n]...)
	if len(k.tail) > 4 {
		k.tail = k.tail[len(k.tail)-4:]
	}
	if err != nil {
		k.failed = true
	}
	return n, err
}

// atBoundary reports whether the bytes written so far end an event. Nothing
// written yet counts: a comment is a valid start to a stream.
func (k *sseKeepAlive) atBoundary() bool {
	t := string(k.tail)
	return t == "" || strings.HasSuffix(t, "\n\n") || strings.HasSuffix(t, "\r\r") || strings.HasSuffix(t, "\r\n\r\n")
}

func (k *sseKeepAlive) run() {
	defer close(k.done)
	timer := time.NewTimer(k.interval)
	defer timer.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-timer.C:
		}
		k.mu.Lock()
		if k.failed {
			k.mu.Unlock()
			return
		}
		wait := k.interval - time.Since(k.last)
		if wait <= 0 {
			if k.atBoundary() {
				if _, err := io.WriteString(k.client, sseKeepAliveComment); err != nil {
					k.failed = true
					k.mu.Unlock()
					return
				}
				if k.flusher != nil {
					k.flusher.Flush()
				}
				k.sent++
			}
			k.last = time.Now()
			wait = k.interval
		}
		k.mu.Unlock()
		timer.Reset(wait)
	}
}

// Stop ends the keep-alive goroutine and waits for it, so nothing writes to
// the client after the handler returns. It is safe to call more than once.
func (k *sseKeepAlive) Stop() {
	k.stopOnce.Do(func() { close(k.stop) })
	<-k.done
}

// Sent is how many keep-alive comments were written.
func (k *sseKeepAlive) Sent() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.sent
}

// idleWatch cancels the upstream exchange once d passes with nothing from the
// upstream: no response headers while waiting for them, then no body byte. It
// is armed before the request is sent, because an upstream that accepts the
// connection and never answers would otherwise hold the forward, its
// connection and its capacity lease until the ceiling (STREAM_TIMEOUT), long
// after the client has gone. A working stream resets the clock with every
// chunk, so only an upstream that has stopped is cut.
//
// A non-streaming answer sends no header until it is complete, so it is also
// bounded by d. That matches the gateway, which stops waiting for core's first
// byte after GATEWAY_RESPONSE_HEADER_TIMEOUT (5m), and the edge, which gives
// up sooner still.
type idleWatch struct {
	d     time.Duration
	timer *time.Timer
	fired atomic.Bool
}

func newIdleWatch(d time.Duration, onIdle func()) *idleWatch {
	iw := &idleWatch{d: d}
	iw.timer = time.AfterFunc(d, func() {
		iw.fired.Store(true)
		onIdle()
	})
	return iw
}

// Touch restarts the clock: something arrived, or a new attempt starts.
func (iw *idleWatch) Touch() {
	if iw != nil && !iw.fired.Load() {
		iw.timer.Reset(iw.d)
	}
}

// Pause stops the clock while core is busy on the client side, so time spent
// blocked writing to a slow client is not counted as upstream silence. Touch
// resumes it.
func (iw *idleWatch) Pause() {
	if iw != nil && !iw.fired.Load() {
		iw.timer.Stop()
	}
}

// Writer wraps the client writer so the clock is paused for each write and
// restarted when it returns: only the upstream's own silence cuts it.
func (iw *idleWatch) Writer(w io.Writer) io.Writer {
	if iw == nil {
		return w
	}
	return idleWriter{w: w, watch: iw}
}

type idleWriter struct {
	w     io.Writer
	watch *idleWatch
}

func (iw idleWriter) Write(p []byte) (int, error) {
	iw.watch.Pause()
	defer iw.watch.Touch()
	return iw.w.Write(p)
}

// Stop disarms the timer. Fired reports whether it cut the exchange.
func (iw *idleWatch) Stop() {
	if iw != nil {
		iw.timer.Stop()
	}
}

func (iw *idleWatch) Fired() bool { return iw != nil && iw.fired.Load() }

// Reader wraps an upstream body so every byte read touches the watch, and a
// read the watch cut reports errStreamIdle rather than a bare cancellation.
func (iw *idleWatch) Reader(r io.Reader) io.Reader {
	if iw == nil {
		return r
	}
	return idleReader{r: r, watch: iw}
}

type idleReader struct {
	r     io.Reader
	watch *idleWatch
}

func (ir idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.watch.Touch()
	}
	if err != nil && err != io.EOF && ir.watch.Fired() {
		err = errStreamIdle
	}
	return n, err
}
