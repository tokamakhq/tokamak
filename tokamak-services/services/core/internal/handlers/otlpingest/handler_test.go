package otlpingest

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"tokamak/contract"
	"tokamak/core/internal/domain/clienttelemetry"
)

type testStore struct {
	fail   bool
	events []clienttelemetry.Event
}

func (s *testStore) Store(_ context.Context, e []clienttelemetry.Event) error {
	if s.fail {
		return errors.New("fixture database unavailable")
	}
	s.events = append(s.events, e...)
	return nil
}
func request(body []byte, principal, org int64) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/telemetry/users/untrusted/v1/logs", bytes.NewReader(body))
	c.Params = gin.Params{{Key: "userId", Value: "untrusted"}}
	if principal > 0 {
		c.Set("otlp_principal_id", uint(principal))
	}
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: principal, OrgID: org}})
	return c, w
}
func TestAuthenticationAndInputFailures(t *testing.T) {
	h := NewHandler(nil, nil, zerolog.Nop())
	for _, tc := range []struct {
		principal, org int64
		body, content  string
		status         int
	}{{0, 8, "{}", "", 401}, {7, 0, "{}", "", 403}, {7, 8, "bad", "", 400}, {7, 8, "{}", "text/plain", 415}} {
		c, w := request([]byte(tc.body), tc.principal, tc.org)
		c.Request.Header.Set("Content-Type", tc.content)
		h.HandleUserLogs(c)
		if w.Code != tc.status {
			t.Fatalf("status %d want %d: %s", w.Code, tc.status, w.Body.String())
		}
	}
	c, w := request([]byte(`{}`), 7, 8)
	c.Params = nil
	h.HandleUserLogs(c)
	if w.Code != 400 {
		t.Fatal("missing route scope accepted")
	}
}
func TestProtobufPersistenceAndRetryUseAuthenticatedScope(t *testing.T) {
	raw, _ := proto.Marshal(&logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{{TimeUnixNano: uint64(time.Now().UnixNano())}}}}}}})
	store := &testStore{}
	h := NewHandler(clienttelemetry.NewService(store), nil, zerolog.Nop())
	c, w := request(raw, 7, 8)
	c.Request.Header.Set("Content-Type", "application/x-protobuf")
	h.HandleUserLogs(c)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("response: %d %s", w.Code, w.Body.String())
	}
	if len(store.events) != 1 || store.events[0].Scope.UserID != 7 || *store.events[0].Scope.OrganizationID != 8 {
		t.Fatal("URL hint changed ownership")
	}
	var ack logs.ExportLogsServiceResponse
	if err := proto.Unmarshal(w.Body.Bytes(), &ack); err != nil {
		t.Fatal(err)
	}
	store.fail = true
	c, w = request(raw, 7, 8)
	c.Request.Header.Set("Content-Type", "application/x-protobuf")
	h.HandleUserLogs(c)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("failed persistence acknowledged: %d", w.Code)
	}
}
func TestMetricsAndTracesAreRealOTLPSurfaces(t *testing.T) {
	h := NewHandler(clienttelemetry.NewService(&testStore{}), nil, zerolog.Nop())
	for _, handle := range []func(*gin.Context){h.HandleMetrics, h.HandleTraces} {
		c, w := request([]byte(`{}`), 7, 8)
		handle(c)
		if w.Code != 200 {
			t.Fatalf("signal rejected: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestPartialAcknowledgmentAndGzipLimits(t *testing.T) {
	raw, _ := protojson.Marshal(&logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{{TimeUnixNano: uint64(time.Now().UnixNano())}, {TimeUnixNano: 1}}}}}}})
	store := &testStore{}
	h := NewHandler(clienttelemetry.NewService(store), nil, zerolog.Nop())
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, _ = z.Write(raw)
	_ = z.Close()
	c, w := request(compressed.Bytes(), 7, 8)
	c.Request.Header.Set("Content-Encoding", "gzip")
	h.HandleUserLogs(c)
	var ack logs.ExportLogsServiceResponse
	if w.Code != 200 || protojson.Unmarshal(w.Body.Bytes(), &ack) != nil || ack.GetPartialSuccess().GetRejectedLogRecords() != 1 || len(store.events) != 1 {
		t.Fatalf("partial result: %d %s", w.Code, w.Body.String())
	}
	compressed.Reset()
	z = gzip.NewWriter(&compressed)
	_, _ = z.Write(bytes.Repeat([]byte(" "), maxBodySize+1))
	_ = z.Close()
	c, w = request(compressed.Bytes(), 7, 8)
	c.Request.Header.Set("Content-Encoding", "gzip")
	h.HandleUserLogs(c)
	if w.Code != 413 || len(store.events) != 1 {
		t.Fatal("decompression bound not enforced")
	}
}
