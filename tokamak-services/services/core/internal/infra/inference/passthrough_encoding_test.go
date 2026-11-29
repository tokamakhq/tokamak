package inference

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func TestCopyMeteredResponse_DecodedLimitPreservesDelivery(t *testing.T) {
	for _, encoding := range []string{"gzip", "br", "deflate"} {
		for _, size := range []int{1023, 1024, 1025, 100000} {
			t.Run(fmt.Sprintf("%s/%d", encoding, size), func(t *testing.T) {
				wire := encodedFixture(t, encoding, strings.Repeat("x", size))
				var dst, observed bytes.Buffer
				n, deliveryErr, observationErr := copyMeteredResponseWithLimit(&dst, bytes.NewReader(wire), &observed, encoding, 1024)
				if deliveryErr != nil || n != int64(len(wire)) || !bytes.Equal(dst.Bytes(), wire) {
					t.Fatalf("delivery changed: n=%d err=%v", n, deliveryErr)
				}
				if size > 1024 {
					if !errors.Is(observationErr, errDecodedObservationLimit) || observed.Len() != 1024 {
						t.Fatalf("observation not bounded: bytes=%d err=%v", observed.Len(), observationErr)
					}
				} else if observationErr != nil || observed.Len() != size {
					t.Fatalf("valid observation rejected: bytes=%d err=%v", observed.Len(), observationErr)
				}
			})
		}
	}
}

func TestCopyMeteredResponse_BoundsIntermediateDecoding(t *testing.T) {
	// Many empty gzip members have a tiny final body but a large intermediate
	// encoding. The outer decoder must stop before consuming every member.
	inner := bytes.Repeat(encodedFixture(t, "gzip", ""), 10000)
	wire := encodedFixture(t, "gzip", string(inner))
	var dst bytes.Buffer
	_, deliveryErr, observationErr := copyMeteredResponseWithLimit(&dst, bytes.NewReader(wire), io.Discard, "gzip, gzip", 1024)
	if deliveryErr != nil || !bytes.Equal(dst.Bytes(), wire) || !errors.Is(observationErr, errDecodedObservationLimit) {
		t.Fatalf("intermediate bound: delivery=%v observation=%v", deliveryErr, observationErr)
	}
}

func TestCopyMeteredResponse_ChainedEncodingsShareOneBudget(t *testing.T) {
	body := strings.Repeat("x", 1000)
	inner := encodedFixture(t, "gzip", body)
	wire := encodedFixture(t, "br", string(inner))
	// Both individual layers fit; only their combined decoded size exceeds
	// the first budget. The exact combined size must still be accepted.
	for _, limit := range []int64{1001, int64(len(inner) + len(body))} {
		var dst, observed bytes.Buffer
		_, deliveryErr, observationErr := copyMeteredResponseWithLimit(&dst, bytes.NewReader(wire), &observed, "gzip, br", limit)
		if deliveryErr != nil || !bytes.Equal(dst.Bytes(), wire) {
			t.Fatalf("wire delivery changed: %v", deliveryErr)
		}
		if limit == 1001 {
			if !errors.Is(observationErr, errDecodedObservationLimit) || int64(observed.Len()+len(inner)) > limit {
				t.Fatalf("shared budget not enforced: observed=%d err=%v", observed.Len(), observationErr)
			}
		} else if observationErr != nil || observed.String() != body {
			t.Fatalf("exact budget rejected: observed=%d err=%v", observed.Len(), observationErr)
		}
	}
}

func encodedFixture(t *testing.T, encoding, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	var w io.WriteCloser
	switch encoding {
	case "br":
		w = brotli.NewWriter(&b)
	case "gzip":
		w = gzip.NewWriter(&b)
	case "deflate":
		w = zlib.NewWriter(&b)
	}
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestForwardPassthrough_CompressedUsagePreservesWire(t *testing.T) {
	fixtures := map[string]string{
		"application/json": `{"type":"message","usage":{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":11,"cache_creation_input_tokens":13}}`,
		"text/event-stream": "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"cache_read_input_tokens\":11,\"cache_creation_input_tokens\":13}}}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n" +
			"data: {\"type\":\"message_stop\"}\n\n",
	}
	for contentType, body := range fixtures {
		for _, encoding := range []string{"br", "gzip", "deflate"} {
			t.Run(contentType+"/"+encoding, func(t *testing.T) {
				wire := encodedFixture(t, encoding, body)
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", contentType)
					w.Header().Set("Content-Encoding", encoding)
					_, _ = w.Write(wire)
				}))
				defer ts.Close()
				rec := httptest.NewRecorder()
				status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
					Provider: newPassthroughProvider(ts.URL), Path: "/messages", Method: http.MethodPost,
					Header: http.Header{"Accept-Encoding": {encoding}}, Body: []byte(`{"model":"test"}`),
				})
				if err != nil || status != 200 {
					t.Fatalf("forward: status=%d err=%v", status, err)
				}
				if !bytes.Equal(rec.Body.Bytes(), wire) || rec.Header().Get("Content-Encoding") != encoding {
					t.Fatal("encoded response was modified")
				}
				if !usage.Found || usage.PromptTokens != 5 || usage.CompletionTokens != 7 || usage.CacheReadTokens != 11 || usage.CacheWriteTokens != 13 {
					t.Fatalf("usage not decoded: %+v", usage)
				}
			})
		}
	}
}

func TestCopyMeteredResponse_CorruptOrUnknownEncodingStillDeliversAllBytes(t *testing.T) {
	valid := encodedFixture(t, "gzip", `{"usage":{"input_tokens":5,"output_tokens":7}}`)
	corrupt := append([]byte(nil), valid...)
	corrupt[len(corrupt)-8] ^= 0xff // JSON is valid, but checksum must invalidate observation.
	for _, tc := range []struct {
		name, encoding string
		wire           []byte
	}{
		{"checksum", "gzip", corrupt},
		{"header", "gzip", bytes.Repeat([]byte("bad-header"), 10000)},
		{"unknown", "future", valid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst bytes.Buffer
			scanner := newUsageScanner("application/json")
			n, copyErr, observationErr := copyMeteredResponse(&dst, bytes.NewReader(tc.wire), scanner, tc.encoding)
			if copyErr != nil || observationErr == nil || n != int64(len(tc.wire)) || !bytes.Equal(dst.Bytes(), tc.wire) {
				t.Fatalf("delivery/observation: n=%d copy=%v observe=%v", n, copyErr, observationErr)
			}
		})
	}
}

func TestForwardPassthrough_CompressedChecksumFailureRejectsUsage(t *testing.T) {
	wire := encodedFixture(t, "gzip", `{"usage":{"input_tokens":5,"output_tokens":7}}`)
	wire[len(wire)-8] ^= 0xff
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(wire)
	}))
	defer ts.Close()
	rec := httptest.NewRecorder()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL), Path: "/messages", Method: http.MethodPost,
		Header: http.Header{"Accept-Encoding": {"gzip"}}, Body: []byte(`{}`),
	})
	if err != nil || status != 200 || !bytes.Equal(rec.Body.Bytes(), wire) || usage.Found {
		t.Fatalf("corrupt encoding must preserve delivery without accepted usage: status=%d usage=%+v err=%v", status, usage, err)
	}
}
