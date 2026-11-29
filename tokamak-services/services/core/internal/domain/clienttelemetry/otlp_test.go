package clienttelemetry

import (
	"context"
	"encoding/json"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"reflect"
	"strings"
	"testing"
	"time"
)

func attr(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

func TestRemovedClientEventNamesAreGeneric(t *testing.T) {
	if got := eventName("goose.tool_call"); got != "other" {
		t.Fatalf("removed client event = %q, want other", got)
	}
	if got := eventName("gen_ai.invoke_agent.tool_calls"); got != "gen_ai.invoke_agent.tool_calls" {
		t.Fatalf("standard event changed: %q", got)
	}
}
func TestJSONAndProtobufRedactContentAndKeepIdentity(t *testing.T) {
	now := time.Now().UTC()
	record := &logpb.LogRecord{TimeUnixNano: uint64(now.UnixNano()), Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "private prompt fixture-secret"}}, Attributes: []*common.KeyValue{attr("event.name", "claude_code.api_request"), attr("gen_ai.request.model", "vendor/model"), attr("tool.arguments", "private-content")}}
	request := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{Resource: &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "claude_code"), attr("secret", "fixture-secret")}}, ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{record}}}}}}

	wire, _ := proto.Marshal(request)
	js, _ := protojson.Marshal(request)
	a, ra, err := Parse("logs", wire, true, "", now)
	if err != nil || ra != 0 || len(a) != 1 {
		t.Fatalf("parse: %v %d %+v", err, ra, a)
	}
	b, rb, err := Parse("logs", js, false, "", now)
	if err != nil || rb != 0 || !reflect.DeepEqual(a, b) {
		t.Fatalf("encoding mismatch: %v %+v %+v", err, a, b)
	}
	saved, _ := json.Marshal(a)
	if strings.Contains(string(saved), "fixture-secret") || strings.Contains(string(saved), "private-content") {
		t.Fatalf("content leaked: %s", saved)
	}
	if a[0].Client != "claude-code" || a[0].Model != "vendor/model" {
		t.Fatalf("metadata lost: %+v", a)
	}
}
func TestCumulativeMetricKeepsSemanticsAndDropsExemplarsAndAttributes(t *testing.T) {
	now := time.Now().UTC()
	point := &metricpb.NumberDataPoint{StartTimeUnixNano: uint64(now.Add(-time.Hour).UnixNano()), TimeUnixNano: uint64(now.UnixNano()), Value: &metricpb.NumberDataPoint_AsInt{AsInt: 123}, Attributes: []*common.KeyValue{attr("secret", "fixture-secret")}}
	request := &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{{Name: "gen_ai.invoke_agent.tool_calls", Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{DataPoints: []*metricpb.NumberDataPoint{point}, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, IsMonotonic: true}}}}}}}}}
	raw, _ := proto.Marshal(request)
	events, rejected, err := Parse("metrics", raw, true, "pi", now)
	if err != nil || rejected != 0 || len(events) != 1 {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(string(events[0].Data), `"temporality":2`) || strings.Contains(string(events[0].Data), "fixture-secret") {
		t.Fatalf("bad metric: %s", events[0].Data)
	}
	again, _, _ := Parse("metrics", raw, true, "pi", now)
	if events[0].ID != again[0].ID {
		t.Fatal("replay identity changed")
	}
}

type memoryRepo struct{ rows map[string]Event }

func (r *memoryRepo) Store(_ context.Context, events []Event) error {
	for _, e := range events {
		r.rows[e.ID] = e
	}
	return nil
}
func TestIngestionNamespacesReplayByAuthenticatedScope(t *testing.T) {
	repo := &memoryRepo{rows: map[string]Event{}}
	s := NewService(repo)
	org := uint(8)
	otherOrg := uint(9)
	key := "key-a"
	e := []Event{{ID: "event-a", Signal: "logs", Data: json.RawMessage(`{}`)}}
	scope := Scope{UserID: 7, OrganizationID: &org, APIKeyID: &key}
	for i := 0; i < 2; i++ {
		if err := s.Ingest(context.Background(), scope, e); err != nil {
			t.Fatal(err)
		}
	}
	if len(repo.rows) != 1 {
		t.Fatal("duplicate export duplicated activity")
	}
	scope.OrganizationID = &otherOrg
	if err := s.Ingest(context.Background(), scope, e); err != nil {
		t.Fatal(err)
	}
	if len(repo.rows) != 2 {
		t.Fatal("tenants collided")
	}
	if err := s.Ingest(context.Background(), Scope{UserID: 7}, e); err == nil {
		t.Fatal("unbound scope accepted")
	}
	if e[0].Scope.UserID != 0 {
		t.Fatal("caller slice mutated")
	}
}

func TestTraceIdentityAndExecutionMetadata(t *testing.T) {
	now := time.Now().UTC()
	span := &tracepb.Span{TraceId: []byte("1234567890123456"), SpanId: []byte("12345678"), StartTimeUnixNano: uint64(now.Add(-time.Second).UnixNano()), EndTimeUnixNano: uint64(now.UnixNano()), Name: "secret shell command", Attributes: []*common.KeyValue{attr("gen_ai.operation.name", "execute_tool"), attr("tool.arguments", "private-content")}, Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "private-content"}}
	req := &traces.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{span}}}}}}
	raw, _ := proto.Marshal(req)
	events, rejected, err := Parse("traces", raw, true, "codex", now)
	if err != nil || rejected != 0 || len(events) != 1 || !events[0].Failed || events[0].Operation != "execute_tool" || *events[0].DurationMS != 1000 {
		t.Fatalf("trace lost: %v %+v", err, events)
	}
	before := events[0].ID
	span.Name = "enriched on retry"
	raw, _ = proto.Marshal(req)
	events, _, _ = Parse("traces", raw, true, "codex", now)
	if events[0].ID != before {
		t.Fatal("trace replay changed identity")
	}
	span.TraceId = make([]byte, 16)
	raw, _ = proto.Marshal(req)
	events, rejected, err = Parse("traces", raw, true, "codex", now)
	if err != nil || rejected != 1 || len(events) != 0 {
		t.Fatal("invalid zero trace ID accepted")
	}
}

// spanExport is one resource of spans with the given service.name ("" for
// none), each span named by its GenAI operation.
func spanExport(now time.Time, service string, ops ...string) []byte {
	var res *resource.Resource
	if service != "" {
		res = &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", service)}}
	}
	spans := make([]*tracepb.Span, 0, len(ops))
	for i, op := range ops {
		spans = append(spans, &tracepb.Span{
			TraceId: []byte("1234567890123456"), SpanId: []byte{1, 2, 3, 4, 5, 6, 7, byte(i + 1)},
			StartTimeUnixNano: uint64(now.Add(-time.Second).UnixNano()), EndTimeUnixNano: uint64(now.UnixNano()),
			Name: "span " + op, Attributes: []*common.KeyValue{attr("gen_ai.operation.name", op), attr("session.id", "s-1")},
		})
	}
	wire, _ := proto.Marshal(&traces.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{Resource: res, ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}})
	return wire
}

// TestSpanOperationsCountUnlessTheAdapterIgnoresThem: OpenCode exports traces
// only, so its chat and execute_tool spans ARE its inference calls and tool
// runs, under its own adapter and under the generic one. Jan Agent reports the
// same work as log events, so under its adapter the same spans stay KindSpan
// (never folded) while keeping their operation for the per-signal Tools count.
func TestSpanOperationsCountUnlessTheAdapterIgnoresThem(t *testing.T) {
	now := time.Now().UTC()
	for _, c := range []struct {
		service, declared, client string
		chat, tool                Kind
	}{
		{"opencode", "", "opencode", KindAPIRequest, KindToolResult},
		{"", "opencode", "opencode", KindAPIRequest, KindToolResult},
		{"", "", "unknown", KindAPIRequest, KindToolResult},
		{"jan-agent", "", "jan-agent", KindSpan, KindSpan},
		{"", "jan-agent", "jan-agent", KindSpan, KindSpan},
	} {
		res, err := ParseExport("traces", spanExport(now, c.service, "chat", "execute_tool", "invoke_agent"), true, ExportContext{Client: c.declared}, now)
		if err != nil || res.Rejected != 0 || len(res.Events) != 3 {
			t.Fatalf("%+v: %v %+v", c, err, res)
		}
		wantTurn := KindTurn
		if c.client == "jan-agent" {
			wantTurn = KindSpan
		}
		for i, want := range []struct {
			op   string
			kind Kind
		}{{"chat", c.chat}, {"execute_tool", c.tool}, {"invoke_agent", wantTurn}} {
			e := res.Events[i]
			if e.Client != c.client || e.Operation != want.op || e.Kind != want.kind || e.Name != "span" || e.SessionID != "s-1" {
				t.Errorf("%s/%s span %s: client %s op %s kind %s name %s session %s, want %s", c.service, c.declared, want.op,
					e.Client, e.Operation, e.Kind, e.Name, e.SessionID, want.kind)
			}
		}
	}
}

func TestOversizedBatchIsRejectedBeforeIngest(t *testing.T) {
	records := make([]*logpb.LogRecord, MaxRecords+1)
	for i := range records {
		records[i] = &logpb.LogRecord{TimeUnixNano: uint64(time.Now().UnixNano())}
	}
	raw, _ := proto.Marshal(&logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{ScopeLogs: []*logpb.ScopeLogs{{LogRecords: records}}}}})
	events, _, err := Parse("logs", raw, true, "codex-cli", time.Now())
	if err == nil || len(events) > 0 {
		t.Fatal("oversized batch accepted")
	}
}
