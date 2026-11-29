package capture

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/contract/capturecap"
)

const anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"The limit is "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"a constant."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

: keep-alive

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"I'll make it "}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"adaptive."}}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"Edit","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":\"grasp.py\","}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"limit\":3.5}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":42}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAssembleAnthropicStream(t *testing.T) {
	a := Assemble(DialectAnthropicMessages, []byte(anthropicStream), true, false)
	require.Empty(t, a.Error)
	require.Equal(t, "message_stop", a.Terminal)
	require.False(t, a.Partial)
	var msg map[string]any
	require.NoError(t, json.Unmarshal(a.Final, &msg))
	require.Equal(t, "tool_use", msg["stop_reason"])
	require.EqualValues(t, 42, msg["usage"].(map[string]any)["output_tokens"])
	require.EqualValues(t, 12, msg["usage"].(map[string]any)["input_tokens"])
	content := msg["content"].([]any)
	require.Len(t, content, 3)
	require.Equal(t, "The limit is a constant.", content[0].(map[string]any)["thinking"])
	require.Equal(t, "sig-abc", content[0].(map[string]any)["signature"])
	require.Equal(t, "I'll make it adaptive.", content[1].(map[string]any)["text"])
	input := content[2].(map[string]any)["input"].(map[string]any)
	require.Equal(t, "grasp.py", input["file_path"])
	require.Equal(t, "I'll make it adaptive.", a.Preview)
}

func TestAssembleAnthropicCutStreamIsPartial(t *testing.T) {
	cut := anthropicStream[:strings.Index(anthropicStream, "event: message_delta")]
	a := Assemble(DialectAnthropicMessages, []byte(cut), true, false)
	require.True(t, a.Partial)
	require.Empty(t, a.Terminal)
	require.NotNil(t, a.Final, "what was folded is kept")
}

const chatStream = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-5.6-sol","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hello "}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run","arguments":"{\"cmd\":"}}]}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"tool_calls"}]}

data: {"id":"c1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7}}

data: [DONE]

`

func TestAssembleOpenAIChatStream(t *testing.T) {
	a := Assemble(DialectOpenAIChat, []byte(chatStream), true, false)
	require.Empty(t, a.Error)
	require.Equal(t, "[DONE]", a.Terminal)
	var out map[string]any
	require.NoError(t, json.Unmarshal(a.Final, &out))
	require.Equal(t, "chat.completion", out["object"])
	ch := out["choices"].([]any)[0].(map[string]any)
	require.Equal(t, "tool_calls", ch["finish_reason"])
	msg := ch["message"].(map[string]any)
	require.Equal(t, "Hello world", msg["content"])
	require.Equal(t, "think", msg["reasoning_content"])
	call := msg["tool_calls"].([]any)[0].(map[string]any)
	require.Equal(t, "call_1", call["id"])
	require.Equal(t, `{"cmd":"ls"}`, call["function"].(map[string]any)["arguments"])
	require.EqualValues(t, 7, out["usage"].(map[string]any)["completion_tokens"])
}

func TestAssembleResponsesStream(t *testing.T) {
	stream := `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"hi"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hi there"}]}]}}

`
	a := Assemble(DialectOpenAIResponses, []byte(stream), true, false)
	require.Equal(t, "response.completed", a.Terminal)
	require.Equal(t, "hi there", a.Preview)
}

func TestAssembleNonStreamAndGarbage(t *testing.T) {
	a := Assemble(DialectAnthropicMessages, []byte(`{"id":"m","content":[{"type":"text","text":"ok"}]}`), false, false)
	require.Equal(t, "json", a.Terminal)
	require.Equal(t, "ok", a.Preview)
	g := Assemble(DialectOpenAIChat, []byte("data: {not json\n\n"), true, false)
	require.NotEmpty(t, g.Error)
	require.True(t, g.Partial)
	require.NotPanics(t, func() { Assemble("unknown", []byte("data: x\n\n"), true, true) })
}

func TestSplitJoinRoundTripAndDedup(t *testing.T) {
	req := map[string]any{
		"model":  "claude-opus-5-5",
		"system": []any{map[string]any{"type": "text", "text": "You are Claude Code"}},
		"tools":  []any{map[string]any{"name": "Edit"}},
		"messages": []any{
			map[string]any{"role": "user", "content": "one"},
			map[string]any{"role": "assistant", "content": "two"},
		},
		"max_tokens": json.Number("1024"),
	}
	blocks := map[string][]byte{}
	s := Split(req, blocks)
	require.Len(t, s.MessageRefs, 2)
	require.Len(t, s.SystemRefs, 1)
	require.NotEmpty(t, s.ToolsRef)
	require.Len(t, blocks, 4)
	back := Join(s, blocks)
	require.Equal(t, string(Canonical(req)), string(Canonical(back)))

	// The next turn resends the same prefix: only the new message is new.
	req2 := map[string]any{"model": "claude-opus-5-5", "system": req["system"], "tools": req["tools"],
		"messages": append(req["messages"].([]any), map[string]any{"role": "user", "content": "three"})}
	before := len(blocks)
	Split(req2, blocks)
	require.Equal(t, before+1, len(blocks))
}

func TestSplitKeepsStringSystemAndResponsesInput(t *testing.T) {
	blocks := map[string][]byte{}
	s := Split(map[string]any{"system": "plain", "input": "just text", "instructions": nil}, blocks)
	require.True(t, s.SystemString)
	back := Join(s, blocks)
	require.Equal(t, "plain", back["system"])
	require.Equal(t, "just text", back["input"])
}

func TestRedaction(t *testing.T) {
	in := "key sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345 and AKIAABCDEFGHIJKLMNOP and ghp_" + strings.Repeat("a", 36)
	out, n := RedactString(in)
	require.Equal(t, 3, n)
	require.Contains(t, out, "[REDACTED:anthropic_key]")
	require.Contains(t, out, "[REDACTED:aws_access_key]")
	require.Contains(t, out, "[REDACTED:github_token]")
	v := map[string]any{"type": "thinking", "signature": "sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345", "text": "AKIAABCDEFGHIJKLMNOP"}
	_, n = RedactValue(v)
	require.Equal(t, 1, n, "signatures round-trip untouched")
	require.Equal(t, "sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345", v["signature"])
}

// An agent's ceiling only lowers the organization's decision, and nothing in
// the request can raise it back: it runs after the member header and tags.
func TestApplyAgentCap(t *testing.T) {
	full := DefaultSettings(7)
	full.Mode = ModeFull
	full.RequireTag = true
	tagged := Decide(true, full, false, "", true)
	require.True(t, tagged.Capture)
	require.Equal(t, ModeFull, tagged.Mode)

	require.Equal(t, tagged, ApplyAgentCap(tagged, capturecap.Inherit), "inherit leaves the decision alone")
	require.False(t, ApplyAgentCap(tagged, capturecap.Off).Capture, "off beats tags and require_tag")

	m := ApplyAgentCap(tagged, capturecap.MetadataOnly)
	require.True(t, m.Capture)
	require.Equal(t, ModeMetadataOnly, m.Mode)
	require.True(t, m.ContentOmitted)
	require.Equal(t, tagged.Destination, m.Destination)

	meta := Decide(true, DefaultSettings(7), false, "", false)
	require.Equal(t, meta, ApplyAgentCap(meta, capturecap.MetadataOnly), "metadata stays metadata")

	// A ceiling never turns capture on.
	require.False(t, ApplyAgentCap(Decide(false, full, false, "", true), capturecap.Inherit).Capture)
	require.False(t, ApplyAgentCap(Decide(true, full, false, "", false), capturecap.MetadataOnly).Capture, "require_tag still refuses untagged")

	// A member's "full" never exists; a member's opt-out still applies under a cap.
	optOut := Decide(true, full, false, "off", true)
	require.False(t, ApplyAgentCap(optOut, capturecap.MetadataOnly).Capture)
}

func TestDecide(t *testing.T) {
	s := DefaultSettings(7)
	require.False(t, Decide(false, s, false, "", false).Capture, "feature off")
	d := Decide(true, s, false, "", false)
	require.True(t, d.Capture)
	require.Equal(t, ModeMetadataOnly, d.Mode, "switching on starts in metadata only")
	require.Equal(t, DestinationPlatform, d.Destination)
	require.False(t, Decide(true, s, true, "off", false).Capture, "member opt-out honoured")
	s.MemberOptOutAllowed = false
	require.True(t, Decide(true, s, true, "off", false).Capture, "org-forced capture ignores opt-out")
	s.Mode = ModeFull
	m := Decide(true, s, true, "metadata", false)
	require.Equal(t, ModeMetadataOnly, m.Mode)
	require.True(t, m.ContentOmitted)
	require.Equal(t, DestinationOrg, m.Destination)
	s.RequireTag = true
	require.False(t, Decide(true, s, false, "", false).Capture)
	require.True(t, Decide(true, s, false, "", true).Capture)
	s.Mode = ModeOff
	require.False(t, Decide(true, s, false, "", true).Capture)
}

func fullEvent() Event {
	now := time.Date(2026, 9, 29, 10, 41, 7, 0, time.UTC)
	settings := DefaultSettings(1)
	settings.Mode = ModeFull
	img := strings.Repeat("iVBORw0KGgo", 60)
	req := `{"model":"claude-opus-5-5","stream":true,"system":[{"type":"text","text":"You are Claude Code"}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"fix grasp, key AKIAABCDEFGHIJKLMNOP"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + img + `"}}]}]}`
	return Event{ExecutionID: "0b6f7c1e-1111-4222-8333-444455556666", OrganizationID: 1, UserID: "42",
		Route: "/v1/messages", Stream: true, Request: []byte(req), Response: []byte(anthropicStream), ResponseSSE: true,
		Status: 200, UpstreamStatus: 200, PromptTokens: 12, CompletionTokens: 42, Tags: []string{"exp-42"},
		StartedAt: now.Add(-8 * time.Second), EndedAt: now,
		Decision: Decision{Capture: true, Mode: ModeFull, Settings: settings, Destination: DestinationPlatform}}
}

func TestBuildFullRecord(t *testing.T) {
	b, err := Build(fullEvent(), "captures", "tokamak-capture")
	require.NoError(t, err)
	require.Equal(t, "captures/org=1/dt=2026-09-29/hour=10/0b6f7c1e-1111-4222-8333-444455556666.json.gz", b.ObjectKey)
	raw, err := Gunzip(b.Payload)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "AKIAABCDEFGHIJKLMNOP", "redacted before storage")
	var env map[string]any
	require.NoError(t, json.Unmarshal(raw, &env))
	require.EqualValues(t, 1, env["envelope_version"])
	resp := env["response"].(map[string]any)
	require.Equal(t, "message_stop", resp["terminal_event"])
	require.NotNil(t, resp["final"])
	body := env["request"].(map[string]any)["body"].(map[string]any)
	require.Len(t, body["message_refs"], 1)
	require.Equal(t, 1, b.Index.Redactions)
	require.Equal(t, "claude-opus-5-5", b.Index.ModelRequested, "the requested model is read from the body")
	require.Equal(t, 2, b.Index.BlockCount, "one system block, one message")
	require.Contains(t, b.Index.PreviewText, "fix grasp")
	require.Contains(t, b.Index.PreviewText, "adaptive")
	require.Equal(t, time.Date(2026, 12, 28, 10, 41, 7, 0, time.UTC), b.Index.ExpiresAt)

	scRaw, err := Gunzip(b.Sidecar)
	require.NoError(t, err)
	var sc Sidecar
	require.NoError(t, json.Unmarshal(scRaw, &sc))
	require.Len(t, sc.Blobs, 1, "the inline image is hoisted to a blob")
	for _, blk := range sc.Blocks {
		require.NotContains(t, string(blk), "AKIA", "blocks hash the redacted text")
		require.NotContains(t, string(blk), "iVBORw0KGgo", "blocks reference the blob, not its bytes")
	}
}

func TestBuildMetadataOnlyKeepsNoContent(t *testing.T) {
	ev := fullEvent()
	ev.Decision.Mode = ModeMetadataOnly
	b, err := Build(ev, "", "bucket")
	require.NoError(t, err)
	raw, _ := Gunzip(b.Payload)
	require.NotContains(t, string(raw), "fix grasp")
	require.NotContains(t, string(raw), "adaptive")
	require.Contains(t, string(raw), `"final":"[OMITTED]"`)
	require.True(t, b.Index.ContentOmitted)
	require.Empty(t, b.Sidecar)
	require.Empty(t, b.Index.PreviewText)
}

func TestEnqueueNeverBlocksAndCountsDrops(t *testing.T) {
	svc := NewService(Config{Enabled: true, QueueSize: 1}, nopRepo{}, nil, nil, nil, zerolog.Nop())
	require.True(t, svc.Enqueue(Event{OrganizationID: 3}))
	done := make(chan bool)
	go func() { done <- svc.Enqueue(Event{OrganizationID: 3}) }()
	select {
	case ok := <-done:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("Enqueue blocked on a full queue")
	}
	require.EqualValues(t, 1, svc.metrics.DroppedFull.Load())
	require.EqualValues(t, 1, svc.drops[3])
}

func TestMemoryBudget(t *testing.T) {
	svc := NewService(Config{Enabled: true, MaxResponseBytes: 100, MemoryBudgetBytes: 150, PreviewBytes: 10}, nopRepo{}, nil, nil, nil, zerolog.Nop())
	n, ok := svc.ReserveResponse()
	require.True(t, ok)
	require.Equal(t, 100, n)
	n, ok = svc.ReserveResponse()
	require.False(t, ok, "budget exhausted: preview only")
	require.Equal(t, 10, n)
	svc.ReleaseResponse(100)
	_, ok = svc.ReserveResponse()
	require.True(t, ok)
}

type nopRepo struct{ Repository }

func TestPreviewSkipsInjectedContext(t *testing.T) {
	req := map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "<system-reminder>\nattribution rules\n</system-reminder>"},
		map[string]any{"type": "text", "text": "Say hi in one word"},
		map[string]any{"type": "text", "text": "# Environment\nlinux"},
	}}}}
	require.Equal(t, "Say hi in one word", firstUserText(req))
}
