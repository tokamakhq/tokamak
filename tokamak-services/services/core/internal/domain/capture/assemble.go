package capture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Dialects a record is stored in. The lossless store keeps each dialect's own
// shape; exports project them onto OpenAI/ATIF.
const (
	DialectAnthropicMessages = "anthropic_messages"
	DialectOpenAIChat        = "openai_chat"
	DialectOpenAIResponses   = "openai_responses"
	DialectSystemOne         = "systemone"
	DialectImageGeneration   = "image_generation"
)

// DialectForRoute maps the forwarded path to its dialect.
func DialectForRoute(route string) string {
	switch {
	case strings.HasSuffix(route, "/messages"):
		return DialectAnthropicMessages
	case strings.HasSuffix(route, "/chat/completions"):
		return DialectOpenAIChat
	case strings.Contains(route, "/responses"):
		return DialectOpenAIResponses
	case strings.HasSuffix(route, "/systemone"):
		return DialectSystemOne
	case strings.Contains(route, "/images"):
		return DialectImageGeneration
	}
	return "unknown"
}

// Assembly is a response folded into its dialect's non-streaming shape.
type Assembly struct {
	// Final is the reassembled response object (Anthropic `message`, OpenAI
	// `chat.completion`, Responses `response`), or the JSON body as sent.
	Final json.RawMessage
	// Terminal names the terminal event seen: message_stop, [DONE],
	// response.completed, json, or "" when the stream never reached one.
	Terminal string
	// Partial is true when a stream did not reach its terminal event
	// (client cancelled, upstream cut, truncated capture).
	Partial bool
	// Error is set when an event shape was not understood; the caller then
	// keeps the raw SSE text for this record so nothing is lost.
	Error string
	// Preview is the last assistant text, for the search index.
	Preview string
}

// Assemble folds a captured response body. truncated says the capture cap was
// hit, which makes any stream partial. It never panics on bad input.
func Assemble(dialect string, body []byte, sse bool, truncated bool) (a Assembly) {
	defer func() {
		if r := recover(); r != nil {
			a = Assembly{Error: fmt.Sprintf("reassembly panicked: %v", r), Partial: true}
		}
	}()
	if len(bytes.TrimSpace(body)) == 0 {
		return Assembly{Partial: true}
	}
	if !sse {
		if json.Valid(body) {
			a = Assembly{Final: append(json.RawMessage(nil), body...), Terminal: "json"}
			a.Preview = previewOf(dialect, a.Final)
			return a
		}
		return Assembly{Partial: true, Error: "response body is not JSON"}
	}
	events := parseSSE(body)
	switch dialect {
	case DialectAnthropicMessages:
		a = foldAnthropic(events)
	case DialectOpenAIChat:
		a = foldOpenAIChat(events)
	case DialectOpenAIResponses:
		a = foldResponses(events)
	default:
		a = Assembly{Error: "no stream folder for dialect " + dialect}
	}
	if a.Terminal == "" || truncated {
		a.Partial = true
	}
	if a.Final != nil {
		a.Preview = previewOf(dialect, a.Final)
	}
	return a
}

type sseEvent struct {
	name string
	data []byte
}

// parseSSE splits an event stream into (event, data) pairs. Comment lines and
// keep-alives are skipped; multi-line data is joined with newlines.
func parseSSE(body []byte) []sseEvent {
	var out []sseEvent
	var cur sseEvent
	var data [][]byte
	flush := func() {
		if len(data) > 0 {
			cur.data = bytes.Join(data, []byte("\n"))
			out = append(out, cur)
		}
		cur, data = sseEvent{}, nil
	}
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for sc.Scan() {
		line := bytes.TrimRight(sc.Bytes(), "\r")
		switch {
		case len(line) == 0:
			flush()
		case bytes.HasPrefix(line, []byte(":")):
		case bytes.HasPrefix(line, []byte("event:")):
			cur.name = strings.TrimSpace(string(line[6:]))
		case bytes.HasPrefix(line, []byte("data:")):
			data = append(data, append([]byte(nil), bytes.TrimPrefix(line[5:], []byte(" "))...))
		}
	}
	flush()
	return out
}

// ── Anthropic Messages ──────────────────────────────────────────────────────

type anthropicBlock struct {
	raw       map[string]any
	text      strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	input     strings.Builder
	citations []any
}

func foldAnthropic(events []sseEvent) Assembly {
	var a Assembly
	var message map[string]any
	blocks := map[int]*anthropicBlock{}
	for _, ev := range events {
		var obj map[string]any
		if err := json.Unmarshal(ev.data, &obj); err != nil {
			continue
		}
		typ, _ := obj["type"].(string)
		switch typ {
		case "message_start":
			message, _ = obj["message"].(map[string]any)
		case "content_block_start":
			idx := intOf(obj["index"])
			cb, _ := obj["content_block"].(map[string]any)
			b := &anthropicBlock{raw: cb}
			if t, _ := cb["text"].(string); t != "" {
				b.text.WriteString(t)
			}
			if t, _ := cb["thinking"].(string); t != "" {
				b.thinking.WriteString(t)
			}
			blocks[idx] = b
		case "content_block_delta":
			b := blocks[intOf(obj["index"])]
			d, _ := obj["delta"].(map[string]any)
			if b == nil || d == nil {
				continue
			}
			switch d["type"] {
			case "text_delta":
				b.text.WriteString(str(d["text"]))
			case "thinking_delta":
				b.thinking.WriteString(str(d["thinking"]))
			case "signature_delta":
				b.signature.WriteString(str(d["signature"]))
			case "input_json_delta":
				b.input.WriteString(str(d["partial_json"]))
			case "citations_delta":
				b.citations = append(b.citations, d["citation"])
			default:
				a.Error = fmt.Sprintf("unknown content delta %v", d["type"])
			}
		case "message_delta":
			if message == nil {
				message = map[string]any{}
			}
			if d, ok := obj["delta"].(map[string]any); ok {
				for k, v := range d {
					message[k] = v
				}
			}
			if u, ok := obj["usage"].(map[string]any); ok {
				usage, _ := message["usage"].(map[string]any)
				if usage == nil {
					usage = map[string]any{}
				}
				for k, v := range u {
					usage[k] = v
				}
				message["usage"] = usage
			}
		case "message_stop":
			a.Terminal = "message_stop"
		case "error":
			a.Terminal = "error"
			if message == nil {
				message = map[string]any{}
			}
			message["error"] = obj["error"]
		case "ping", "content_block_stop":
		}
	}
	if message == nil {
		if a.Error == "" {
			a.Error = "no message_start event"
		}
		return a
	}
	idxs := make([]int, 0, len(blocks))
	for i := range blocks {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	content := make([]any, 0, len(idxs))
	for _, i := range idxs {
		b := blocks[i]
		out := map[string]any{}
		for k, v := range b.raw {
			out[k] = v
		}
		switch out["type"] {
		case "text":
			out["text"] = b.text.String()
			if len(b.citations) > 0 {
				out["citations"] = b.citations
			}
		case "thinking":
			out["thinking"] = b.thinking.String()
			if b.signature.Len() > 0 {
				out["signature"] = b.signature.String()
			}
		case "tool_use", "server_tool_use", "mcp_tool_use":
			if b.input.Len() > 0 {
				var input any
				if err := json.Unmarshal([]byte(b.input.String()), &input); err == nil {
					out["input"] = input
				} else {
					out["input_raw"] = b.input.String()
				}
			}
		}
		content = append(content, out)
	}
	message["content"] = content
	a.Final, _ = json.Marshal(message)
	return a
}

// ── OpenAI Chat Completions ─────────────────────────────────────────────────

type chatChoice struct {
	role      string
	content   strings.Builder
	reasoning strings.Builder
	finish    any
	tools     map[int]map[string]any
	args      map[int]*strings.Builder
}

func foldOpenAIChat(events []sseEvent) Assembly {
	var a Assembly
	out := map[string]any{"object": "chat.completion"}
	choices := map[int]*chatChoice{}
	seen := false
	for _, ev := range events {
		if string(bytes.TrimSpace(ev.data)) == "[DONE]" {
			a.Terminal = "[DONE]"
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal(ev.data, &chunk); err != nil {
			continue
		}
		seen = true
		for _, k := range []string{"id", "created", "model", "system_fingerprint", "service_tier"} {
			if v, ok := chunk[k]; ok && v != nil {
				out[k] = v
			}
		}
		if u, ok := chunk["usage"]; ok && u != nil {
			out["usage"] = u
		}
		if e, ok := chunk["error"]; ok {
			out["error"] = e
			a.Terminal = "error"
		}
		list, _ := chunk["choices"].([]any)
		for _, raw := range list {
			ch, _ := raw.(map[string]any)
			idx := intOf(ch["index"])
			c := choices[idx]
			if c == nil {
				c = &chatChoice{tools: map[int]map[string]any{}, args: map[int]*strings.Builder{}}
				choices[idx] = c
			}
			if fr, ok := ch["finish_reason"]; ok && fr != nil {
				c.finish = fr
			}
			d, _ := ch["delta"].(map[string]any)
			if d == nil {
				continue
			}
			if r, _ := d["role"].(string); r != "" {
				c.role = r
			}
			c.content.WriteString(str(d["content"]))
			c.reasoning.WriteString(str(d["reasoning_content"]))
			c.reasoning.WriteString(str(d["reasoning"]))
			calls, _ := d["tool_calls"].([]any)
			for _, rc := range calls {
				tc, _ := rc.(map[string]any)
				ti := intOf(tc["index"])
				t := c.tools[ti]
				if t == nil {
					t = map[string]any{"type": "function", "function": map[string]any{}}
					c.tools[ti] = t
					c.args[ti] = &strings.Builder{}
				}
				if id, _ := tc["id"].(string); id != "" {
					t["id"] = id
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					f := t["function"].(map[string]any)
					if n, _ := fn["name"].(string); n != "" {
						f["name"] = n
					}
					_, _ = c.args[ti].WriteString(str(fn["arguments"])) // strings.Builder never errors
				}
			}
		}
	}
	if !seen {
		a.Error = "no chat.completion.chunk events"
		return a
	}
	idxs := make([]int, 0, len(choices))
	for i := range choices {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	outChoices := make([]any, 0, len(idxs))
	for _, i := range idxs {
		c := choices[i]
		role := c.role
		if role == "" {
			role = "assistant"
		}
		msg := map[string]any{"role": role, "content": c.content.String()}
		if c.reasoning.Len() > 0 {
			msg["reasoning_content"] = c.reasoning.String()
		}
		if len(c.tools) > 0 {
			tis := make([]int, 0, len(c.tools))
			for ti := range c.tools {
				tis = append(tis, ti)
			}
			sort.Ints(tis)
			calls := make([]any, 0, len(tis))
			for _, ti := range tis {
				t := c.tools[ti]
				t["function"].(map[string]any)["arguments"] = c.args[ti].String()
				calls = append(calls, t)
			}
			msg["tool_calls"] = calls
		}
		outChoices = append(outChoices, map[string]any{"index": i, "message": msg, "finish_reason": c.finish})
	}
	out["choices"] = outChoices
	a.Final, _ = json.Marshal(out)
	return a
}

// ── OpenAI Responses ────────────────────────────────────────────────────────

func foldResponses(events []sseEvent) Assembly {
	var a Assembly
	var last map[string]any
	var items []any
	for _, ev := range events {
		var obj map[string]any
		if err := json.Unmarshal(ev.data, &obj); err != nil {
			continue
		}
		typ, _ := obj["type"].(string)
		switch typ {
		case "response.created", "response.in_progress":
			if r, ok := obj["response"].(map[string]any); ok {
				last = r
			}
		case "response.output_item.done":
			items = append(items, obj["item"])
		case "response.completed", "response.failed", "response.incomplete":
			if r, ok := obj["response"].(map[string]any); ok {
				last = r
			}
			a.Terminal = typ
		case "error":
			a.Terminal = "error"
			if last == nil {
				last = map[string]any{}
			}
			last["error"] = obj
		}
	}
	if last == nil {
		a.Error = "no response events"
		return a
	}
	if out, _ := last["output"].([]any); len(out) == 0 && len(items) > 0 {
		last["output"] = items
	}
	a.Final, _ = json.Marshal(last)
	return a
}

// ── helpers ─────────────────────────────────────────────────────────────────

// previewOf pulls the last assistant text out of a final object.
func previewOf(dialect string, final json.RawMessage) string {
	var obj map[string]any
	if json.Unmarshal(final, &obj) != nil {
		return ""
	}
	var parts []string
	switch dialect {
	case DialectAnthropicMessages:
		blocks, _ := obj["content"].([]any)
		for _, b := range blocks {
			if m, ok := b.(map[string]any); ok && m["type"] == "text" {
				parts = append(parts, str(m["text"]))
			}
		}
	case DialectOpenAIChat:
		choices, _ := obj["choices"].([]any)
		for _, c := range choices {
			if m, ok := c.(map[string]any); ok {
				if msg, ok := m["message"].(map[string]any); ok {
					parts = append(parts, str(msg["content"]))
				}
			}
		}
	case DialectOpenAIResponses:
		out, _ := obj["output"].([]any)
		for _, it := range out {
			m, _ := it.(map[string]any)
			content, _ := m["content"].([]any)
			for _, c := range content {
				if cm, ok := c.(map[string]any); ok {
					parts = append(parts, str(cm["text"]))
				}
			}
		}
	}
	return clip(strings.TrimSpace(strings.Join(parts, "\n")), previewBytes)
}

const previewBytes = 4096

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !validUTF8Tail(s) {
		s = s[:len(s)-1]
	}
	return s
}

func validUTF8Tail(s string) bool {
	return strings.ToValidUTF8(s, "�") == s
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}
