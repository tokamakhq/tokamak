package clienttelemetry

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

func TestSessionIdentityAndAllowlistedAttributesSurvive(t *testing.T) {
	now := time.Now().UTC()
	record := &logpb.LogRecord{
		TimeUnixNano: uint64(now.UnixNano()),
		Body:         &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.user_prompt"}},
		Attributes: []*common.KeyValue{
			attr("event.name", "user_prompt"),
			attr("session.id", "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f"),
			attr("terminal.type", "vscode"),
			attr("prompt", "private text fixture-secret"),
			attr("user.email", "someone@example.invalid"),
			attr("workspace.host_paths", "/home/someone/repo"),
		},
	}
	request := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource:  &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "claude-code"), attr("app.version", "2.1.270"), attr("vcs.repository.name", "tokamak")}},
		ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{record}}},
	}}}
	wire, _ := proto.Marshal(request)
	events, rejected, err := Parse("logs", wire, true, "claude-code", now)
	if err != nil || rejected != 0 || len(events) != 1 {
		t.Fatalf("parse: %v %d %+v", err, rejected, events)
	}
	e := events[0]
	// A bare short event name is promoted into the Claude Code namespace, so
	// the projection can count prompts.
	if e.Name != "claude_code.user_prompt" {
		t.Fatalf("event name = %q", e.Name)
	}
	if e.SessionID != "8f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f" {
		t.Fatalf("session id lost: %q", e.SessionID)
	}
	if e.Attrs["terminal_type"] != "vscode" || e.Attrs["app_version"] != "2.1.270" || e.Attrs["repository"] != "tokamak" {
		t.Fatalf("allowlist: %+v", e.Attrs)
	}
	if len(e.Attrs) != 3 {
		t.Fatalf("non-allowlisted attribute retained: %+v", e.Attrs)
	}
	saved, _ := json.Marshal(e)
	for _, leak := range []string{"fixture-secret", "example.invalid", "/home/someone"} {
		if strings.Contains(string(saved), leak) {
			t.Fatalf("content leaked: %s", saved)
		}
	}
}

func TestOversizeOrMalformedSessionIDIsDropped(t *testing.T) {
	now := time.Now().UTC()
	long := strings.Repeat("a", MaxSessionIDLength+1)
	for _, bad := range []string{long, "has space", "", "semi;colon"} {
		record := &logpb.LogRecord{TimeUnixNano: uint64(now.UnixNano()), Attributes: []*common.KeyValue{attr("event.name", "api_request"), attr("session.id", bad)}}
		request := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{record}}}}}}
		wire, _ := proto.Marshal(request)
		events, _, err := Parse("logs", wire, true, "claude-code", now)
		if err != nil || len(events) != 1 {
			t.Fatal(err)
		}
		if events[0].SessionID != "" {
			t.Fatalf("bad session id %q retained", bad)
		}
	}
}

func TestMetricPointCarriesSessionValueAndTemporality(t *testing.T) {
	now := time.Now().UTC()
	point := func(v int64, attrs ...*common.KeyValue) *metricpb.NumberDataPoint {
		return &metricpb.NumberDataPoint{StartTimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()), TimeUnixNano: uint64(now.UnixNano()), Value: &metricpb.NumberDataPoint_AsInt{AsInt: v}, Attributes: append([]*common.KeyValue{attr("session.id", "sess-1"), attr("model", "claude-opus-5")}, attrs...)}
	}
	request := &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{
		{Name: "claude_code.token.usage", Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{DataPoints: []*metricpb.NumberDataPoint{point(1500, attr("type", "input"))}, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, IsMonotonic: true}}},
		{Name: "claude_code.commit.count", Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{DataPoints: []*metricpb.NumberDataPoint{point(7)}, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, IsMonotonic: true}}},
	}}}}}}
	wire, _ := proto.Marshal(request)
	events, rejected, err := Parse("metrics", wire, true, "claude-code", now)
	if err != nil || rejected != 0 || len(events) != 2 {
		t.Fatalf("parse: %v %d %d", err, rejected, len(events))
	}
	tokens, commits := events[0], events[1]
	if tokens.SessionID != "sess-1" || tokens.Model != "claude-opus-5" || tokens.Attrs["type"] != "input" {
		t.Fatalf("token point: %+v", tokens)
	}
	if tokens.Numeric == nil || *tokens.Numeric != 1500 || !tokens.Delta {
		t.Fatalf("delta value lost: %+v", tokens)
	}
	if commits.Numeric == nil || *commits.Numeric != 7 || commits.Delta {
		t.Fatalf("cumulative point must be marked non-delta: %+v", commits)
	}
	// The persisted metric payload still carries no attributes.
	if strings.Contains(string(tokens.Data), "sess-1") || strings.Contains(string(tokens.Data), "attributes") {
		t.Fatalf("attributes leaked into data: %s", tokens.Data)
	}
}
