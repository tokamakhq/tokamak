package clienttelemetry

import (
	"math"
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

func intAttr(k string, v int64) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}}}
}

// codexLogs wraps records the way Codex 0.155-0.160 exports them: service.name
// is the originator, every record carries event.name and conversation.id.
func codexLogs(now time.Time, records ...*logpb.LogRecord) []byte {
	req := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource:  &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "codex-tui"), attr("service.version", "0.160.0")}},
		ScopeLogs: []*logpb.ScopeLogs{{LogRecords: records}},
	}}}
	wire, _ := proto.Marshal(req)
	return wire
}

func TestCodexResponseCompletedCarriesPerConversationTokens(t *testing.T) {
	now := time.Now().UTC()
	// input/output are Display-formatted (strings), the rest are i64 fields
	// (codex-rs otel/src/events/session_telemetry.rs sse_event_completed).
	completed := logRecord(now, "codex.sse_event",
		attr("event.name", "codex.sse_event"), attr("event.kind", "response.completed"),
		attr("conversation.id", "conv-7"), attr("app.version", "0.160.0"),
		attr("input_token_count", "1200"), attr("output_token_count", "300"),
		intAttr("cached_token_count", 1000), intAttr("cache_write_token_count", 50),
		intAttr("reasoning_token_count", 120), attr("tool_token_count", "1500"))
	delta := logRecord(now, "codex.sse_event",
		attr("event.name", "codex.sse_event"), attr("event.kind", "response.output_text.delta"),
		attr("conversation.id", "conv-7"))
	res, err := ParseExport("logs", codexLogs(now, completed, delta), true, ExportContext{Client: "codex-cli"}, now)
	if err != nil || len(res.Events) != 2 {
		t.Fatalf("parse: %v %+v", err, res)
	}
	got := res.Events[0]
	want := map[string]int64{TypeInput: 200, TypeCacheRead: 1000, TypeCacheCreation: 50, TypeOutput: 300}
	if got.Kind != KindStreamEvent || got.SessionID != "conv-7" || len(got.Tokens) != len(want) {
		t.Fatalf("completed: %+v", got)
	}
	for class, n := range want {
		if got.Tokens[class] != n {
			t.Errorf("tokens[%s] = %d, want %d", class, got.Tokens[class], n)
		}
	}
	// Counts never become stored attributes.
	for k := range got.Attrs {
		if k != "app_version" {
			t.Errorf("stored attribute %q", k)
		}
	}
	if res.Events[1].Tokens != nil {
		t.Fatalf("a delta frame carries no tokens: %+v", res.Events[1])
	}
}

func TestCodexFailedRequestIsAnAPIError(t *testing.T) {
	now := time.Now().UTC()
	ok := logRecord(now, "codex.api_request", attr("event.name", "codex.api_request"), attr("conversation.id", "c"), intAttr("http.response.status_code", 200))
	failed := logRecord(now, "codex.api_request", attr("event.name", "codex.api_request"), attr("conversation.id", "c"), intAttr("http.response.status_code", 402), attr("error.message", "payment required"))
	res, err := ParseExport("logs", codexLogs(now, ok, failed), true, ExportContext{Client: "codex-app"}, now)
	if err != nil || len(res.Events) != 2 {
		t.Fatalf("parse: %v %+v", err, res)
	}
	if e := res.Events[0]; e.Kind != KindAPIRequest || e.Failed {
		t.Fatalf("success: %+v", e)
	}
	if e := res.Events[1]; e.Kind != KindAPIError || !e.Failed || e.Name != "codex.api_request" {
		t.Fatalf("failure: %+v", e)
	}
}

func TestCodexCostIsMicroUSDPerConversation(t *testing.T) {
	now := time.Now().UTC()
	point := &metricpb.NumberDataPoint{TimeUnixNano: uint64(now.UnixNano()), Value: &metricpb.NumberDataPoint_AsInt{AsInt: 12_500}, Attributes: []*common.KeyValue{attr("conversation.id", "conv-7"), attr("turn.id", "t1")}}
	req := &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{
		Resource: &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "codex_exec")}},
		ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{{Name: "codex.turn.cost_microusd", Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{
			DataPoints: []*metricpb.NumberDataPoint{point}, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, IsMonotonic: true,
		}}}}}},
	}}}
	wire, _ := proto.Marshal(req)
	res, err := ParseExport("metrics", wire, true, ExportContext{}, now)
	if err != nil || len(res.Events) != 1 {
		t.Fatalf("parse: %v %+v", err, res)
	}
	e := res.Events[0]
	if e.Client != "codex-cli" || e.Kind != KindCost || e.SessionID != "conv-7" || e.Numeric == nil || math.Abs(*e.Numeric-0.0125) > 1e-12 {
		t.Fatalf("cost: %+v", e)
	}
}

func TestCurrentCodexNamesAreMappedAndRetiredOnesAreNot(t *testing.T) {
	a := AdapterFor("codex-cli")
	for name, kind := range map[string]Kind{
		"codex.conversation.turn.count": KindTurn,
		"codex.turn.e2e_duration_ms":    KindLatency,
		"codex.api_request.duration_ms": KindLatency,
		"codex.turn.token_usage":        KindTokenTotals,
		"codex.turn.cost_microusd":      KindCost,
	} {
		if _, got := a.Classify(name); got != kind {
			t.Errorf("%s = %s, want %s", name, got, kind)
		}
	}
	// Names no Codex release emits stay unmapped (sampled, never folded).
	for _, name := range []string{"codex.turn.count", "codex.turn.e2e_latency", "codex.api_request.count", "codex.tool.invocation"} {
		if _, got := a.Classify(name); got != KindUnknown {
			t.Errorf("%s = %s, want unknown", name, got)
		}
	}
	for raw, class := range map[string]string{"cache_write_input": TypeCacheCreation, "reasoning_output": TypeReasoning} {
		if got := a.TypeOf(rule{TypeAttr: "token_type"}, []*common.KeyValue{attr("token_type", raw)}); got != class {
			t.Errorf("token_type %s = %q, want %q", raw, got, class)
		}
	}
}

func TestRedactionPlaceholdersAreNotPrompts(t *testing.T) {
	a := AdapterFor("codex-cli")
	for _, placeholder := range []string{"[REDACTED]", "<REDACTED>", " redacted "} {
		if got := a.PromptText([]*common.KeyValue{attr("prompt", placeholder)}); got != "" {
			t.Errorf("%q captured as %q", placeholder, got)
		}
	}
	if got := a.PromptText([]*common.KeyValue{attr("prompt", "fix the [REDACTED] test")}); got == "" {
		t.Error("a prompt that mentions the word is still a prompt")
	}
}

func TestDecisionAndDesktopVersionAreRetained(t *testing.T) {
	got := allowlisted(
		[]*common.KeyValue{attr("decision", "approved_for_session")},
		[]*common.KeyValue{attr("service.name", "cowork"), attr("service.version", "2.19675.0")},
	)
	if got["decision"] != "approved_for_session" || got["app_version"] != "2.19675.0" {
		t.Fatalf("allowlisted: %+v", got)
	}
	// A record's app.version wins over the resource's service.version.
	got = allowlisted([]*common.KeyValue{attr("app.version", "2.1.287")}, []*common.KeyValue{attr("service.version", "2.19675.0")})
	if got["app_version"] != "2.1.287" {
		t.Fatalf("app.version precedence: %+v", got)
	}
}
