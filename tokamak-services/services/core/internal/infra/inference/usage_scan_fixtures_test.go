package inference

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Realistic upstream response fixtures for the usage scanner benchmarks and
// equivalence tests. The frame shapes mirror tests/cmd/usagestub (Chat
// Completions chunks, Anthropic Messages events, Responses events), with
// generated text that mixes ASCII, JSON escapes and multi-byte UTF-8 so the
// projection meets every string-scanning path.

// fixtureText is cycled to build deltas. It contains quotes, backslashes,
// control escapes, HTML-significant characters, 2/3/4-byte UTF-8 and U+2028.
var fixtureText = []string{
	"Hello", " world", ", here is", " some code:\n", "```go\n", "if a < b && c > d {", " return \"x\\y\" }\n", "```",
	" Größe", " 日本語の", "テキスト", " 🚀🔥", " tab\there", " line\u2028sep", " and", " more", " tokens", ".",
}

type fixtureOptions struct {
	// usage: "full", "zero" (explicit all-zero usage) or "none" (missing usage).
	usage string
	crlf  bool
	done  bool
}

func fixtureDelta(i int) string { return fixtureText[i%len(fixtureText)] }

func fixtureJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func sseFrame(sb *strings.Builder, event, data string, crlf bool) {
	nl := "\n"
	if crlf {
		nl = "\r\n"
	}
	if event != "" {
		sb.WriteString("event: " + event + nl)
	}
	sb.WriteString("data: " + data + nl + nl)
}

func usageFields(kind string, opts fixtureOptions) map[string]any {
	in, out, cached := 1234, 567, 89
	if opts.usage == "zero" {
		in, out, cached = 0, 0, 0
	}
	switch kind {
	case "chat":
		return map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out,
			"prompt_tokens_details": map[string]any{"cached_tokens": cached}}
	case "messages":
		return map[string]any{"input_tokens": in, "output_tokens": out, "cache_read_input_tokens": cached,
			"cache_creation_input_tokens": cached / 2,
			"cache_creation":              map[string]any{"ephemeral_5m_input_tokens": cached/2 - cached/4, "ephemeral_1h_input_tokens": cached / 4}}
	default:
		return map[string]any{"input_tokens": in, "output_tokens": out, "total_tokens": in + out,
			"input_tokens_details": map[string]any{"cached_tokens": cached}, "output_tokens_details": map[string]any{"reasoning_tokens": 3}}
	}
}

// chatSSE builds a Chat Completions stream of roughly size bytes.
func chatSSE(size int, opts fixtureOptions) string {
	var sb strings.Builder
	for i := 0; sb.Len() < size; i++ {
		sseFrame(&sb, "", fixtureJSON(map[string]any{
			"id": "chatcmpl-stub-1", "object": "chat.completion.chunk", "created": 1791936000, "model": "tokamak-1-preview",
			"system_fingerprint": "fp_stub", "choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": fixtureDelta(i)}, "logprobs": nil, "finish_reason": nil}},
		}), opts.crlf)
	}
	sseFrame(&sb, "", fixtureJSON(map[string]any{
		"id": "chatcmpl-stub-1", "object": "chat.completion.chunk", "created": 1791936000, "model": "tokamak-1-preview",
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	}), opts.crlf)
	if opts.usage != "none" {
		sseFrame(&sb, "", fixtureJSON(map[string]any{
			"id": "chatcmpl-stub-1", "object": "chat.completion.chunk", "created": 1791936000, "model": "tokamak-1-preview",
			"choices": []any{}, "usage": usageFields("chat", opts),
		}), opts.crlf)
	}
	if opts.done {
		sseFrame(&sb, "", "[DONE]", opts.crlf)
	}
	return sb.String()
}

// messagesSSE builds an Anthropic Messages stream of roughly size bytes.
func messagesSSE(size int, opts fixtureOptions) string {
	var sb strings.Builder
	start := map[string]any{"id": "msg_stub_1", "type": "message", "role": "assistant", "model": "tokamak-1-preview",
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil}
	if opts.usage != "none" {
		u := usageFields("messages", opts)
		u["output_tokens"] = 1
		start["usage"] = u
	}
	sseFrame(&sb, "message_start", fixtureJSON(map[string]any{"type": "message_start", "message": start}), opts.crlf)
	sseFrame(&sb, "content_block_start", fixtureJSON(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}), opts.crlf)
	for i := 0; sb.Len() < size; i++ {
		sseFrame(&sb, "content_block_delta", fixtureJSON(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": fixtureDelta(i)}}), opts.crlf)
	}
	sseFrame(&sb, "content_block_stop", `{"type":"content_block_stop","index":0}`, opts.crlf)
	delta := map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}}
	if opts.usage != "none" {
		out := 567
		if opts.usage == "zero" {
			out = 0
		}
		delta["usage"] = map[string]any{"output_tokens": out}
	}
	sseFrame(&sb, "message_delta", fixtureJSON(delta), opts.crlf)
	sseFrame(&sb, "message_stop", `{"type":"message_stop"}`, opts.crlf)
	if opts.done {
		sseFrame(&sb, "", "[DONE]", opts.crlf)
	}
	return sb.String()
}

// responsesSSE builds a Responses stream of roughly size bytes. Like the real
// API, the terminal response.completed event repeats the whole output text,
// so the stream ends with one very long data line.
func responsesSSE(size int, opts fixtureOptions) string {
	var sb, text strings.Builder
	started := map[string]any{"id": "resp_stub_1", "object": "response", "created_at": 1791936000, "status": "in_progress",
		"model": "tokamak-1-preview", "output": []any{}, "usage": nil, "error": nil, "incomplete_details": nil}
	sseFrame(&sb, "response.created", fixtureJSON(map[string]any{"type": "response.created", "sequence_number": 0, "response": started}), opts.crlf)
	sseFrame(&sb, "response.in_progress", fixtureJSON(map[string]any{"type": "response.in_progress", "sequence_number": 1, "response": started}), opts.crlf)
	seq := 2
	for i := 0; sb.Len()+text.Len() < size; i++ {
		d := fixtureDelta(i)
		text.WriteString(d)
		sseFrame(&sb, "response.output_text.delta", fixtureJSON(map[string]any{"type": "response.output_text.delta", "sequence_number": seq,
			"item_id": "msg_resp_stub_1", "output_index": 0, "content_index": 0, "delta": d, "logprobs": []any{}}), opts.crlf)
		seq++
	}
	part := map[string]any{"type": "output_text", "text": text.String(), "annotations": []any{}, "logprobs": []any{}}
	item := map[string]any{"id": "msg_resp_stub_1", "type": "message", "status": "completed", "role": "assistant", "content": []any{part}}
	completed := map[string]any{"id": "resp_stub_1", "object": "response", "created_at": 1791936000, "status": "completed",
		"model": "tokamak-1-preview", "output": []any{item}, "error": nil, "incomplete_details": nil}
	if opts.usage != "none" {
		completed["usage"] = usageFields("responses", opts)
	}
	sseFrame(&sb, "response.completed", fixtureJSON(map[string]any{"type": "response.completed", "sequence_number": seq, "response": completed}), opts.crlf)
	if opts.done {
		sseFrame(&sb, "", "[DONE]", opts.crlf)
	}
	return sb.String()
}

// chatJSON is a non-streaming Chat Completions body of roughly size bytes.
func chatJSON(size int, opts fixtureOptions) string {
	var text strings.Builder
	for i := 0; text.Len() < size; i++ {
		text.WriteString(fixtureDelta(i))
	}
	body := map[string]any{"id": "chatcmpl-stub-1", "object": "chat.completion", "created": 1791936000, "model": "tokamak-1-preview",
		"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": text.String()}, "finish_reason": "stop"}}}
	if opts.usage != "none" {
		body["usage"] = usageFields("chat", opts)
	}
	return fixtureJSON(body)
}

type usageFixture struct {
	name        string
	contentType string
	body        string
}

var benchSizes = []int{4 << 10, 50 << 10, 118 << 10, 256 << 10}

func benchFixtures(size int) []usageFixture {
	opts := fixtureOptions{usage: "full", done: true}
	return []usageFixture{
		{"chat_sse", "text/event-stream", chatSSE(size, opts)},
		{"messages_sse", "text/event-stream", messagesSSE(size, fixtureOptions{usage: "full"})},
		{"responses_sse", "text/event-stream", responsesSSE(size, fixtureOptions{usage: "full"})},
		{"chat_json", "application/json", chatJSON(size, opts)},
	}
}

// equivalenceFixtures is every fixture variant the oracle comparison runs.
func equivalenceFixtures() []usageFixture {
	var out []usageFixture
	for _, size := range []int{600, 4 << 10, 50 << 10} {
		for _, usage := range []string{"full", "zero", "none"} {
			for _, crlf := range []bool{false, true} {
				opts := fixtureOptions{usage: usage, crlf: crlf, done: true}
				tag := fmt.Sprintf("%d_%s_crlf%v", size, usage, crlf)
				out = append(out,
					usageFixture{"chat_sse_" + tag, "text/event-stream", chatSSE(size, opts)},
					usageFixture{"messages_sse_" + tag, "text/event-stream", messagesSSE(size, opts)},
					usageFixture{"responses_sse_" + tag, "text/event-stream", responsesSSE(size, opts)},
					usageFixture{"chat_json_" + tag, "application/json", chatJSON(size, opts)},
				)
			}
		}
	}
	return out
}

func feedChunks(w interface{ Write([]byte) (int, error) }, body []byte, chunk int) {
	for len(body) > 0 {
		n := min(chunk, len(body))
		_, _ = w.Write(body[:n])
		body = body[n:]
	}
}

func BenchmarkUsageScanner(b *testing.B) {
	for _, size := range benchSizes {
		for _, fx := range benchFixtures(size) {
			body := []byte(fx.body)
			b.Run(fmt.Sprintf("%s/%dKiB", fx.name, size>>10), func(b *testing.B) {
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				for b.Loop() {
					s := newUsageScanner(fx.contentType)
					feedChunks(s, body, 4096)
					if u := s.Usage(); !u.Found {
						b.Fatal("usage not found")
					}
				}
			})
		}
	}
}
