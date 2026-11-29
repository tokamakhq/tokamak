package inference

import (
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
)

// Bound CPU spent observing compressed bodies while allowing large JSON/SSE
// responses. Delivery remains byte-for-byte even when observation is abandoned.
const maxDecodedObservationBytes int64 = 64 << 20

var errDecodedObservationLimit = errors.New("decoded usage observation exceeds size limit")

// copyMeteredResponse delivers the original wire bytes while observing decoded
// JSON/SSE. Decoding is streaming and does not buffer the response. An unsupported
// or corrupt encoding disables usage observation, never delivery to the caller.
func copyMeteredResponse(dst io.Writer, body io.Reader, observer io.Writer, encoding string) (int64, error, error) {
	return copyMeteredResponseWithLimit(dst, body, observer, encoding, maxDecodedObservationBytes)
}

func copyMeteredResponseWithLimit(dst io.Writer, body io.Reader, observer io.Writer, encoding string, limit int64) (int64, error, error) {
	raw := &observedResponseReader{Reader: body}
	wire := io.TeeReader(raw, dst)
	decoded, closeDecoder, observationErr := decodeResponseWithLimit(wire, encoding, limit)
	defer closeDecoder()
	if observationErr == nil {
		_, observationErr = io.Copy(observer, decoded)
	}
	// A failed decoder may have stopped early. Bytes it read ahead already went
	// to dst; forward every remaining byte once, including after disconnects.
	_, drainErr := io.Copy(io.Discard, wire)
	if raw.err != nil {
		drainErr = raw.err
		// Retain the existing partial-stream evidence policy on transport
		// failures; decoder corruption is a separate observation failure.
		if errors.Is(observationErr, raw.err) {
			observationErr = nil
		}
	}
	return raw.n, drainErr, observationErr
}

type observedResponseReader struct {
	io.Reader
	n   int64
	err error
}

func (r *observedResponseReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n += int64(n)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func decodeResponseWithLimit(wire io.Reader, encoding string, limit int64) (io.Reader, func(), error) {
	var closers []io.Closer
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			_ = closers[i].Close()
		}
	}
	decoded := wire
	encodings := strings.Split(encoding, ",")
	if len(encodings) > 4 {
		return nil, closeAll, errors.New("too many response content encodings")
	}
	for i := len(encodings) - 1; i >= 0; i-- {
		switch name := strings.ToLower(strings.TrimSpace(encodings[i])); name {
		case "", "identity":
			continue
		case "br":
			decoded = brotli.NewReader(decoded)
		case "gzip", "x-gzip":
			r, err := gzip.NewReader(decoded)
			if err != nil {
				return nil, closeAll, err
			}
			closers = append(closers, r)
			decoded = r
		case "deflate":
			r, err := zlib.NewReader(decoded)
			if err != nil {
				return nil, closeAll, err
			}
			closers = append(closers, r)
			decoded = r
		default:
			return nil, closeAll, fmt.Errorf("unsupported response content encoding %q", name)
		}
		// All layers charge the same budget, including intermediate output.
		decoded = &decodedObservationReader{reader: decoded, remaining: &limit}
	}
	return decoded, closeAll, nil
}

type decodedObservationReader struct {
	reader    io.Reader
	remaining *int64
}

func (r *decodedObservationReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if *r.remaining == 0 {
		var probe [1]byte
		n, err := r.reader.Read(probe[:])
		if n > 0 {
			return 0, errDecodedObservationLimit
		}
		return 0, err
	}
	if int64(len(p)) > *r.remaining {
		p = p[:*r.remaining]
	}
	n, err := r.reader.Read(p)
	// Reading this decoder can recursively charge inner layers. Re-check
	// after the read so a chain cannot overdraw the shared counter.
	if int64(n) > *r.remaining {
		n = int(*r.remaining)
		*r.remaining = 0
		return n, errDecodedObservationLimit
	}
	*r.remaining -= int64(n)
	return n, err
}
