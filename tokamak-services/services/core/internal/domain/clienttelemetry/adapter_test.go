package clienttelemetry

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func logExport(service string, records ...*logpb.LogRecord) []byte {
	req := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource:  &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", service)}},
		ScopeLogs: []*logpb.ScopeLogs{{LogRecords: records}},
	}}}
	wire, _ := proto.Marshal(req)
	return wire
}

func logRecord(now time.Time, name string, attrs ...*common.KeyValue) *logpb.LogRecord {
	return &logpb.LogRecord{TimeUnixNano: uint64(now.UnixNano()), Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: name}}, Attributes: attrs}
}

func TestRegistryClassifiesEveryClientOntoOneVocabulary(t *testing.T) {
	cases := []struct {
		client, name string
		wantName     string
		wantKind     Kind
	}{
		{"claude-code", "user_prompt", "claude_code.user_prompt", KindUserPrompt},
		{"claude-code", "claude_code.api_request", "claude_code.api_request", KindAPIRequest},
		{"claude-cowork", "user_prompt", "cowork.user_prompt", KindUserPrompt},
		{"claude-cowork", "claude_code.token.usage", "claude_code.token.usage", KindTokenUsage},
		{"codex-cli", "codex.user_prompt", "codex.user_prompt", KindUserPrompt},
		{"codex-app", "codex.conversation_starts", "codex.conversation_starts", KindSessionStart},
		{"copilot", "gen_ai.client.token.usage", "gen_ai.client.token.usage", KindTokenUsage},
		{"oh-my-pi", "pi.omp.agent.run.completed", "pi.omp.agent.run.completed", KindUserPrompt},
		{"opencode", "gen_ai.client.inference.operation.details", "gen_ai.client.inference.operation.details", KindAPIRequest},
		{"jan-agent", "jan_agent.user_prompt", "jan_agent.user_prompt", KindUserPrompt},
		{"jan-agent", "jan_agent.api_request", "jan_agent.api_request", KindAPIRequest},
		{"jan-agent", "jan_agent.api_error", "jan_agent.api_error", KindAPIError},
		{"jan-agent", "jan_agent.tool_result", "jan_agent.tool_result", KindToolResult},
		{"jan-agent", "jan_agent.tool_decision", "jan_agent.tool_decision", KindToolDecision},
		{"jan-agent", "jan_agent.compaction", "jan_agent.compaction", KindCompaction},
		{"jan-agent", "jan_agent.subagent_result", "jan_agent.subagent_result", KindSubagent},
		{"jan-agent", "jan_agent.session.count", "jan_agent.session.count", KindSessionStart},
		{"jan-agent", "jan_agent.token.usage", "jan_agent.token.usage", KindTokenUsage},
		{"jan-agent", "jan_agent.cost.usage", "jan_agent.cost.usage", KindCost},
		{"jan-agent", "jan_agent.active_time.total", "jan_agent.active_time.total", KindActiveTime},
		{"jan-agent", "jan_agent.turn.count", "jan_agent.turn.count", KindTurn},
		// Jan's other counters restate its log events: sampled, never folded.
		{"jan-agent", "jan_agent.prompt.count", "jan_agent.prompt.count", KindUnknown},
		{"jan-agent", "jan_agent.api_request.count", "jan_agent.api_request.count", KindUnknown},
		{"jan-agent", "jan_agent.tool.count", "jan_agent.tool.count", KindUnknown},
		// An undeclared exporter reads Jan's names through the union too.
		{"unknown", "jan_agent.tool_result", "jan_agent.tool_result", KindToolResult},
		// Known namespace, unmapped name: kept verbatim so the sampler shows it.
		{"codex-cli", "codex.something_new", "codex.something_new", KindUnknown},
		// An undeclared client still reads the union.
		{"unknown", "claude_code.commit.count", "claude_code.commit.count", KindCommit},
		{"unknown", "api_request", "claude_code.api_request", KindAPIRequest},
		// Nobody's namespace.
		{"claude-code", "goose.tool_call", "other", KindUnknown},
	}
	for _, c := range cases {
		name, kind := AdapterFor(c.client).Classify(c.name)
		if name != c.wantName || kind != c.wantKind {
			t.Errorf("%s/%s: got %s/%s, want %s/%s", c.client, c.name, name, kind, c.wantName, c.wantKind)
		}
	}
	if len(Registered()) < 9 {
		t.Fatalf("registered adapters: %d", len(Registered()))
	}
	if a := AdapterFor("jan-agent"); a.Client != "jan-agent" || !a.IgnoreSpanOps {
		t.Fatalf("jan-agent adapter: %+v", a)
	}
	for _, a := range Registered() {
		if a.Client != "jan-agent" && a.IgnoreSpanOps {
			t.Errorf("%s ignores span operations; only jan-agent may", a.Client)
		}
	}
}

// The helpers below build a Jan Agent export the way janhq/jan's hand-rolled
// encoder writes it (src-tauri/src/core/agent/otel/encode.rs and mod.rs):
//   - resource: service.name=jan-agent, the launcher's OTEL_RESOURCE_ATTRIBUTES
//     (tokamak.launch.id), then service.version, os.type and host.arch;
//   - scope: jan-agent/<version>;
//   - LogRecord: time and observed time, severity 9/INFO or 17/ERROR, the full
//     event name as event_name AND as the string body, and the attributes
//     event.name (the full name again), session.id, prompt.id, agent.run_id +
//     subagent.name for a subagent, then the event's own fields;
//   - Metric: name, description, unit and a monotonic Sum whose points carry
//     start/time, asInt or asDouble and string attributes.

func janValue(k string, v *common.AnyValue) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: v}
}
func janInt(k string, v int64) *common.KeyValue {
	return janValue(k, &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}})
}
func janDouble(k string, v float64) *common.KeyValue {
	return janValue(k, &common.AnyValue{Value: &common.AnyValue_DoubleValue{DoubleValue: v}})
}
func janBool(k string, v bool) *common.KeyValue {
	return janValue(k, &common.AnyValue{Value: &common.AnyValue_BoolValue{BoolValue: v}})
}

func janResource(launch string) *resource.Resource {
	return &resource.Resource{Attributes: []*common.KeyValue{
		attr("service.name", "jan-agent"), attr("tokamak.launch.id", launch),
		attr("service.version", "0.8.4-55"), attr("os.type", "linux"), attr("host.arch", "x86_64"),
	}}
}

var janScope = &common.InstrumentationScope{Name: "jan-agent", Version: "0.8.4-55"}

func janLog(at time.Time, name string, failed bool, session, prompt string, child []*common.KeyValue, fields ...*common.KeyValue) *logpb.LogRecord {
	attrs := []*common.KeyValue{attr("event.name", name), attr("session.id", session)}
	if prompt != "" {
		attrs = append(attrs, attr("prompt.id", prompt))
	}
	attrs = append(append(attrs, child...), fields...)
	severity, text := logpb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
	if failed {
		severity, text = logpb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	}
	n := uint64(at.UnixNano())
	return &logpb.LogRecord{
		TimeUnixNano: n, ObservedTimeUnixNano: n, SeverityNumber: severity, SeverityText: text,
		Body:       &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: name}},
		Attributes: attrs, EventName: name,
	}
}

func janSum(name, description, unit string, points ...*metricpb.NumberDataPoint) *metricpb.Metric {
	return &metricpb.Metric{Name: name, Description: description, Unit: unit, Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{
		DataPoints: points, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, IsMonotonic: true,
	}}}
}

func janPoint(start, at time.Time, value float64, double bool, attrs ...*common.KeyValue) *metricpb.NumberDataPoint {
	p := &metricpb.NumberDataPoint{StartTimeUnixNano: uint64(start.UnixNano()), TimeUnixNano: uint64(at.UnixNano()), Attributes: attrs}
	if double {
		p.Value = &metricpb.NumberDataPoint_AsDouble{AsDouble: value}
	} else {
		p.Value = &metricpb.NumberDataPoint_AsInt{AsInt: int64(value)}
	}
	return p
}

// janExport is one prompt of a Jan Agent session: the prompt, a main-run and a
// subagent inference call, one tool decided by config and run, the subagent's
// result, a failed run and a compaction, plus the delta metrics of the export
// interval, every point carrying session.id.
func janExport(now time.Time, session, launch string) (*logs.ExportLogsServiceRequest, *metrics.ExportMetricsServiceRequest) {
	const prompt, model = "5d0c1f7e-0a54-4c1b-9e8e-2f0f2b1a9c33", "claude-sonnet-4-6"
	child := []*common.KeyValue{attr("agent.run_id", "run-7"), attr("subagent.name", "explore")}
	request := func(extra ...*common.KeyValue) []*common.KeyValue {
		return append([]*common.KeyValue{
			attr("model", model), janInt("input_tokens", 1200), janInt("output_tokens", 300),
			janInt("cache_read_tokens", 5000), janInt("cache_write_tokens", 800), attr("provider", "tokamak"),
			janInt("duration_ms", 2300), janInt("request_bytes", 45000), janDouble("cost_usd", 0.0123),
		}, extra...)
	}
	records := []*logpb.LogRecord{
		janLog(now.Add(-50*time.Second), "jan_agent.user_prompt", false, session, prompt, nil,
			janInt("prompt_length", 13), attr("prompt", "fix the build")),
		janLog(now.Add(-45*time.Second), "jan_agent.api_request", false, session, prompt, nil,
			request(attr("execution_id", "0199b1c2-0000-7000-8000-00000000abcd"))...),
		janLog(now.Add(-40*time.Second), "jan_agent.tool_decision", false, session, prompt, nil,
			attr("tool_name", "bash"), attr("decision", "accept"), attr("source", "config")),
		janLog(now.Add(-40*time.Second), "jan_agent.tool_result", false, session, prompt, nil,
			attr("tool_name", "bash"), janBool("success", true), janInt("duration_ms", 150), attr("decision", "accept"),
			attr("decision_source", "config"), janInt("result_size_bytes", 2048), attr("tool_parameters", `{"command":"cargo build --secret-flag"}`)),
		janLog(now.Add(-30*time.Second), "jan_agent.api_request", false, session, prompt, child, request()...),
		janLog(now.Add(-25*time.Second), "jan_agent.subagent_result", false, session, prompt, child, janBool("success", true)),
		janLog(now.Add(-20*time.Second), "jan_agent.api_error", true, session, prompt, nil,
			attr("code", "error"), attr("error", "provider returned 503 private-detail"), attr("model", model), janInt("duration_ms", 900)),
		janLog(now.Add(-10*time.Second), "jan_agent.compaction", false, session, prompt, nil, janInt("message_count", 42)),
	}
	logReq := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource: janResource(launch), ScopeLogs: []*logpb.ScopeLogs{{Scope: janScope, LogRecords: records}},
	}}}

	start := now.Add(-time.Minute)
	sid := attr("session.id", session)
	usage := func(class string, n float64) *metricpb.NumberDataPoint {
		return janPoint(start, now, n, false, sid, attr("model", model), attr("provider", "tokamak"), attr("type", class))
	}
	metricReq := &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{
		Resource: janResource(launch),
		ScopeMetrics: []*metricpb.ScopeMetrics{{Scope: janScope, Metrics: []*metricpb.Metric{
			janSum("jan_agent.session.count", "Sessions started", "1", janPoint(start, now, 1, false, sid)),
			janSum("jan_agent.prompt.count", "User prompts submitted", "1", janPoint(start, now, 1, false, sid)),
			janSum("jan_agent.turn.count", "Agent loop turns (model requests that start a step)", "1",
				janPoint(start, now, 3, false, sid, attr("agent", "main"))),
			janSum("jan_agent.token.usage", "Tokens used, by type", "tokens",
				usage("input", 2400), usage("output", 600), usage("cache_read", 10000), usage("cache_write", 1600)),
			janSum("jan_agent.cost.usage", "Estimated cost from the model catalog's published prices", "USD",
				janPoint(start, now, 0.0246, true, sid, attr("model", model), attr("provider", "tokamak"))),
			janSum("jan_agent.api_request.count", "Provider requests, by outcome", "1",
				janPoint(start, now, 2, false, sid, attr("model", model), attr("provider", "tokamak"), attr("success", "true"))),
			janSum("jan_agent.active_time.total", "Time the agent spent running", "s", janPoint(start, now, 42.5, true, sid)),
		}}},
	}}}
	return logReq, metricReq
}

func TestJanAgentProtobufExportParsesOntoTheVocabulary(t *testing.T) {
	now := time.Now().UTC()
	const session, launch = "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b", "9a8b7c6d5e4f30211203f4e5d6c7b8a9"
	logReq, metricReq := janExport(now, session, launch)
	logWire, _ := proto.Marshal(logReq)
	metricWire, _ := proto.Marshal(metricReq)

	// Hand-run Jan declares nothing but its service.name; the launcher adds the
	// X-Client-Name and launch id headers. Both read as jan-agent.
	for _, export := range []ExportContext{{}, {Client: "jan-agent", LaunchID: launch}} {
		res, err := ParseExport("logs", logWire, true, export, now)
		if err != nil || res.Rejected != 0 || len(res.Events) != 8 {
			t.Fatalf("logs %+v: %v %+v", export, err, res)
		}
		want := []struct {
			name string
			kind Kind
		}{
			{"jan_agent.user_prompt", KindUserPrompt}, {"jan_agent.api_request", KindAPIRequest},
			{"jan_agent.tool_decision", KindToolDecision}, {"jan_agent.tool_result", KindToolResult},
			{"jan_agent.api_request", KindAPIRequest}, {"jan_agent.subagent_result", KindSubagent},
			{"jan_agent.api_error", KindAPIError}, {"jan_agent.compaction", KindCompaction},
		}
		for i, e := range res.Events {
			if e.Name != want[i].name || e.Kind != want[i].kind || e.Client != "jan-agent" {
				t.Errorf("record %d: %s/%s/%s, want %s/%s/jan-agent", i, e.Name, e.Kind, e.Client, want[i].name, want[i].kind)
			}
			// The subagent's records keep the parent's session: agent.run_id is
			// not a session key.
			if e.SessionID != session || e.LaunchID != launch || e.PromptID != "5d0c1f7e-0a54-4c1b-9e8e-2f0f2b1a9c33" {
				t.Errorf("record %d identity: session %q launch %q prompt %q", i, e.SessionID, e.LaunchID, e.PromptID)
			}
			if e.Failed != (e.Kind == KindAPIError) {
				t.Errorf("record %d failed = %v", i, e.Failed)
			}
			for k := range e.Attrs {
				// app_version is the resource service.version (allowlisted).
				if k != "tool_name" && k != "decision" && k != "app_version" {
					t.Errorf("record %d kept attribute %q outside the allowlist", i, k)
				}
			}
		}
		if got := res.Events[0].PromptText; got != "fix the build" {
			t.Errorf("prompt text = %q", got)
		}
		if e := res.Events[3]; e.Attrs["tool_name"] != "bash" || e.Attrs["decision"] != "accept" {
			t.Errorf("tool attributes: %+v", e.Attrs)
		}
		if res.Events[1].Model != "claude-sonnet-4-6" || res.Events[6].Model != "claude-sonnet-4-6" {
			t.Errorf("model: %q / %q", res.Events[1].Model, res.Events[6].Model)
		}
		saved, _ := json.Marshal(res.Events)
		for _, leaked := range []string{"fix the build", "cargo build", "private-detail", "input_tokens", "provider"} {
			if strings.Contains(string(saved), leaked) {
				t.Errorf("stored events carry %q: %s", leaked, saved)
			}
		}
	}

	res, err := ParseExport("metrics", metricWire, true, ExportContext{}, now)
	if err != nil || res.Rejected != 0 || len(res.Events) != 10 {
		t.Fatalf("metrics: %v %+v", err, res)
	}
	byName := map[string][]Event{}
	for _, e := range res.Events {
		if e.SessionID != session || e.LaunchID != launch || !e.Delta || e.Numeric == nil || e.Client != "jan-agent" {
			t.Errorf("metric %s: session %q launch %q delta %v client %s", e.Name, e.SessionID, e.LaunchID, e.Delta, e.Client)
		}
		byName[e.Name] = append(byName[e.Name], e)
	}
	tokens := map[string]float64{}
	for _, e := range byName["jan_agent.token.usage"] {
		if e.Kind != KindTokenUsage || e.Model != "claude-sonnet-4-6" {
			t.Errorf("token point: %+v", e)
		}
		tokens[e.Attrs["type"]] = *e.Numeric
	}
	wantTokens := map[string]float64{TypeInput: 2400, TypeOutput: 600, TypeCacheRead: 10000, TypeCacheCreation: 1600}
	if !reflect.DeepEqual(tokens, wantTokens) {
		t.Errorf("token classes = %v, want %v (cache_write must fold onto cache_creation)", tokens, wantTokens)
	}
	for name, want := range map[string]struct {
		kind  Kind
		value float64
	}{
		"jan_agent.session.count":     {KindSessionStart, 1},
		"jan_agent.turn.count":        {KindTurn, 3},
		"jan_agent.cost.usage":        {KindCost, 0.0246},
		"jan_agent.active_time.total": {KindActiveTime, 42.5},
		"jan_agent.prompt.count":      {KindUnknown, 1},
		"jan_agent.api_request.count": {KindUnknown, 2},
	} {
		got := byName[name]
		if len(got) != 1 || got[0].Kind != want.kind || *got[0].Numeric != want.value {
			t.Errorf("%s = %+v, want kind %s value %v", name, got, want.kind, want.value)
		}
	}
	var sampled bool
	for _, s := range res.Samples {
		if s.Name == "jan_agent.prompt.count" && s.Kind == KindUnknown && s.Client == "jan-agent" {
			sampled = true
		}
	}
	if !sampled {
		t.Errorf("an unmapped Jan metric must reach the vocabulary sampler: %+v", res.Samples)
	}

	// Jan's OTLP/JSON encoding describes the same messages.
	js, _ := protojson.Marshal(logReq)
	fromJSON, _, err := Parse("logs", js, false, "", now)
	fromProto, _, _ := Parse("logs", logWire, true, "", now)
	if err != nil || !reflect.DeepEqual(fromJSON, fromProto) {
		t.Fatalf("JSON and protobuf disagree: %v", err)
	}
}

func TestSessionIdentityChainAndLaunchFallback(t *testing.T) {
	now := time.Now().UTC()
	// Codex: conversation.id on the record.
	events, _, err := Parse("logs", logExport("codex", logRecord(now, "codex.api_request", attr("conversation.id", "conv-1"))), true, "", now)
	if err != nil || len(events) != 1 || events[0].SessionID != "conv-1" || events[0].Client != "codex-cli" {
		t.Fatalf("codex identity: %v %+v", err, events)
	}
	// OMP: no session identity; the launch id header names the session.
	res, err := ParseExport("logs", logExport("omp", logRecord(now, "pi.omp.agent.run.completed")), true, ExportContext{LaunchID: "0f1e2d3c4b5a69788796a5b4c3d2e1f0"}, now)
	if err != nil || len(res.Events) != 1 {
		t.Fatalf("omp: %v %+v", err, res)
	}
	if e := res.Events[0]; e.SessionID != "launch:0f1e2d3c4b5a69788796a5b4c3d2e1f0" || e.LaunchID != "0f1e2d3c4b5a69788796a5b4c3d2e1f0" || e.Kind != KindUserPrompt {
		t.Fatalf("launch fallback: %+v", e)
	}
	// The resource attribute is the other carrier of the launch id.
	req := &logs.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource:  &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "claude-code"), attr("tokamak.launch.id", "abc123")}},
		ScopeLogs: []*logpb.ScopeLogs{{LogRecords: []*logpb.LogRecord{logRecord(now, "claude_code.api_request", attr("event.name", "api_request"), attr("session.id", "s-9"), attr("request_id", "req_011CT"))}}},
	}}}
	wire, _ := proto.Marshal(req)
	res, err = ParseExport("logs", wire, true, ExportContext{}, now)
	if err != nil || len(res.Events) != 1 {
		t.Fatal(err)
	}
	if e := res.Events[0]; e.LaunchID != "abc123" || e.SessionID != "s-9" || e.RequestRef != "req_011CT" || e.Kind != KindAPIRequest {
		t.Fatalf("resource launch id / request ref: %+v", e)
	}
	// A record nobody knows is kept as "other" / unknown (never a body or an
	// attribute of it) and sampled under that name.
	res, err = ParseExport("logs", logExport("mystery-tool", logRecord(now, "mystery.thing")), true, ExportContext{}, now)
	if err != nil || len(res.Events) != 1 || res.Rejected != 0 || res.Events[0].Name != "other" || res.Events[0].Kind != KindUnknown {
		t.Fatalf("unknown vocabulary: %v %+v", err, res)
	}
	if len(res.Samples) != 1 || res.Samples[0].Name != "other" || res.Samples[0].Client != "unknown" {
		t.Fatalf("samples: %+v", res.Samples)
	}
}

func TestTokenTypesAreCanonicalAcrossClients(t *testing.T) {
	now := time.Now().UTC()
	point := func(attrs ...*common.KeyValue) *metricpb.NumberDataPoint {
		return &metricpb.NumberDataPoint{TimeUnixNano: uint64(now.UnixNano()), Value: &metricpb.NumberDataPoint_AsInt{AsInt: 5}, Attributes: attrs}
	}
	sum := func(name string, p *metricpb.NumberDataPoint) *metricpb.Metric {
		return &metricpb.Metric{Name: name, Data: &metricpb.Metric_Sum{Sum: &metricpb.Sum{DataPoints: []*metricpb.NumberDataPoint{p}, AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, IsMonotonic: true}}}
	}
	hist := &metricpb.Metric{Name: "gen_ai.client.token.usage", Data: &metricpb.Metric_Histogram{Histogram: &metricpb.Histogram{AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, DataPoints: []*metricpb.HistogramDataPoint{{TimeUnixNano: uint64(now.UnixNano()), Count: 2, Sum: proto.Float64(1234), Attributes: []*common.KeyValue{attr("gen_ai.token.type", "input"), attr("session.id", "c-1")}}}}}}
	req := &metrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{
		{Resource: &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "claude-code")}}, ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{sum("claude_code.token.usage", point(attr("type", "cacheRead"), attr("session.id", "a")))}}}},
		// Codex's real shape: a delta histogram whose points carry token_type
		// and metadata tags but no conversation.id (codex-rs
		// core/src/state/turn_token_usage.rs).
		{Resource: &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "codex_cli_rs")}}, ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{{Name: "codex.turn.token_usage", Data: &metricpb.Metric_Histogram{Histogram: &metricpb.Histogram{AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, DataPoints: []*metricpb.HistogramDataPoint{{TimeUnixNano: uint64(now.UnixNano()), Count: 1, Sum: proto.Float64(5), Attributes: []*common.KeyValue{attr("token_type", "cached_input"), attr("originator", "codex-tui")}}}}}}}}}},
		{Resource: &resource.Resource{Attributes: []*common.KeyValue{attr("service.name", "copilot")}}, ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{hist}}}},
	}}
	wire, _ := proto.Marshal(req)
	events, rejected, err := Parse("metrics", wire, true, "", now)
	if err != nil || rejected != 0 || len(events) != 3 {
		t.Fatalf("parse: %v %d %d", err, rejected, len(events))
	}
	for i, e := range events[:2] {
		if e.Attrs["type"] != TypeCacheRead || !e.Delta || e.Numeric == nil || *e.Numeric != 5 {
			t.Fatalf("token class not canonical: %+v", e)
		}
		// Codex's histogram is kept, never folded: its tokens fold per
		// conversation from response.completed instead.
		if want := []Kind{KindTokenUsage, KindTokenTotals}[i]; e.Kind != want {
			t.Fatalf("token kind %s, want %s: %+v", e.Kind, want, e)
		}
	}
	h := events[2]
	if h.Kind != KindTokenUsage || h.Attrs["type"] != TypeInput || h.Numeric == nil || *h.Numeric != 1234 || !h.Delta || h.SessionID != "c-1" {
		t.Fatalf("histogram sum not folded: %+v", h)
	}
	if CanonicalType("cacheCreation") != TypeCacheCreation || CanonicalType("weird") != "weird" || CanonicalType("") != "" {
		t.Fatal("CanonicalType")
	}
}

func TestPromptTextFromGenAIMessagesAndCowork(t *testing.T) {
	now := time.Now().UTC()
	messages := `[{"role":"system","parts":[{"type":"text","content":"be terse"}]},{"role":"user","parts":[{"type":"text","content":"first ask"}]},{"role":"assistant","parts":[{"type":"text","content":"ok"}]},{"role":"user","parts":[{"type":"text","content":"fix the build"},{"type":"text","content":"please"}]}]`
	res, err := ParseExport("logs", logExport("copilot", logRecord(now, "gen_ai.user.message", attr("session.id", "cp-1"), attr("gen_ai.input.messages", messages))), true, ExportContext{}, now)
	if err != nil || len(res.Events) != 1 {
		t.Fatal(err)
	}
	if got := res.Events[0].PromptText; got != "fix the build\nplease" {
		t.Fatalf("last user message = %q", got)
	}
	if _, leaked := res.Events[0].Attrs["gen_ai.input.messages"]; leaked {
		t.Fatal("content leaked into attrs")
	}
	res, err = ParseExport("logs", logExport("cowork", logRecord(now, "user_prompt", attr("event.name", "user_prompt"), attr("session.id", "cw-1"), attr("prompt", "draft the memo"))), true, ExportContext{}, now)
	if err != nil || len(res.Events) != 1 || res.Events[0].Name != "cowork.user_prompt" || res.Events[0].PromptText != "draft the memo" || res.Events[0].Client != "claude-cowork" {
		t.Fatalf("cowork prompt: %v %+v", err, res.Events)
	}
}
