package capture

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Exports project every dialect onto one shape — OpenAI chat messages plus
// tool definitions — because that is what every surveyed trainer and
// converter reads (docs §7). The lossless per-dialect record stays in the
// store; this is a view of it.

// Message is an OpenAI-convention chat message.
type Message struct {
	Role             string     `json:"role"`
	Content          any        `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	// IsError marks a tool result the agent reported as failed.
	IsError bool `json:"is_error,omitempty"`
	// Loss says whether a trainer should learn this turn (assistant turns).
	Loss *bool `json:"loss,omitempty"`
}

// ToolCall is an OpenAI tool call; Arguments is a JSON string.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Step is one inference of a trajectory, normalised.
type Step struct {
	ExecutionID string
	Timestamp   string
	Model       string
	// NewInput is what this request added to the conversation since the
	// previous record: user turns and tool results.
	NewInput []Message
	// Response is the assistant message the model produced.
	Response *Message
	// System is the system prompt (set on the first step and at compaction).
	System string
	Tools  []any
	// Compacted is set when the history did not extend the previous one.
	Compacted        bool
	StopReason       string
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	CacheCreation    int
	Status           int
	ErrorClass       string
	Envelope         map[string]any
}

// StepsFrom turns a session's rehydrated envelopes (oldest first) into steps.
func StepsFrom(envs []map[string]any) []Step {
	var steps []Step
	var prevMsgs []string
	for _, env := range envs {
		routing, _ := env["routing"].(map[string]any)
		dialect := str(routing["dialect"])
		req, _ := env["request"].(map[string]any)
		body, _ := req["body"].(map[string]any)
		resp, _ := env["response"].(map[string]any)
		usage, _ := env["usage"].(map[string]any)
		st := Step{ExecutionID: str(env["execution_id"]), Model: str(routing["model_requested"]), Envelope: env,
			Status: intOf(resp["status"]), ErrorClass: str(resp["error_class"])}
		if ts, ok := env["timing"].(map[string]any); ok {
			st.Timestamp = str(ts["started_at"])
		}
		st.PromptTokens, st.CompletionTokens = intOf(usage["prompt_tokens"]), intOf(usage["completion_tokens"])
		st.CachedTokens, st.CacheCreation = intOf(usage["cache_read_tokens"]), intOf(usage["cache_creation_tokens"])
		if body != nil {
			system, msgs, tools := requestMessages(dialect, body)
			st.Tools = tools
			// Continuity is judged on what the CLIENT contributed (user turns and
			// tool results): the assistant turns a client resends may differ from
			// what the model produced (thinking dropped, text trimmed, a client
			// that edits history), and that must not read as a compaction.
			var inputs []Message
			for _, m := range msgs {
				if m.Role != "assistant" {
					inputs = append(inputs, m)
				}
			}
			keys := make([]string, len(inputs))
			for i, m := range inputs {
				keys[i] = messageKey(m)
			}
			start := 0
			if len(prevMsgs) > 0 && hasPrefix(keys, prevMsgs) {
				start = len(prevMsgs)
			} else if len(prevMsgs) > 0 {
				st.Compacted = true
			}
			if len(prevMsgs) == 0 || st.Compacted {
				st.System = system
			}
			st.NewInput = append(st.NewInput, inputs[start:]...)
			prevMsgs = keys
		}
		if final, ok := resp["final"].(map[string]any); ok {
			m, stop := responseMessage(dialect, final)
			st.Response, st.StopReason = m, stop
		}
		steps = append(steps, st)
	}
	return steps
}

// messageKey identifies a client-contributed message across requests.
func messageKey(m Message) string {
	var b strings.Builder
	b.WriteString(m.Role)
	b.WriteString("\x00")
	b.WriteString(strings.TrimSpace(textOf(m.Content)))
	for _, tc := range m.ToolCalls {
		b.WriteString("\x00" + tc.ID + ":" + tc.Function.Name)
	}
	b.WriteString("\x00" + m.ToolCallID)
	return b.String()
}

func hasPrefix(all, prefix []string) bool {
	if len(prefix) > len(all) {
		return false
	}
	for i := range prefix {
		if all[i] != prefix[i] {
			return false
		}
	}
	return true
}

// requestMessages projects a request onto (system, messages, tools).
func requestMessages(dialect string, body map[string]any) (string, []Message, []any) {
	switch dialect {
	case DialectAnthropicMessages:
		return anthropicSystem(body["system"]), anthropicMessages(body["messages"]), anthropicTools(body["tools"])
	case DialectOpenAIResponses:
		return str(body["instructions"]), responsesInput(body["input"]), responsesTools(body["tools"])
	default:
		msgs := chatMessages(body["messages"])
		system := ""
		var rest []Message
		for _, m := range msgs {
			if m.Role == "system" || m.Role == "developer" {
				if system != "" {
					system += "\n\n"
				}
				system += textOf(m.Content)
				continue
			}
			rest = append(rest, m)
		}
		tools, _ := body["tools"].([]any)
		return system, rest, tools
	}
}

// responseMessage projects a final response onto one assistant message.
func responseMessage(dialect string, final map[string]any) (*Message, string) {
	switch dialect {
	case DialectAnthropicMessages:
		content, _ := final["content"].([]any)
		m := anthropicAssistant(content)
		return &m, str(final["stop_reason"])
	case DialectOpenAIResponses:
		out, _ := final["output"].([]any)
		msgs := responsesInput(out)
		m := Message{Role: "assistant"}
		var text []string
		for _, x := range msgs {
			if x.Role == "assistant" {
				text = append(text, textOf(x.Content))
				m.ToolCalls = append(m.ToolCalls, x.ToolCalls...)
				if x.ReasoningContent != "" {
					m.ReasoningContent += x.ReasoningContent
				}
			}
		}
		m.Content = strings.Join(text, "")
		return &m, str(final["status"])
	default:
		choices, _ := final["choices"].([]any)
		if len(choices) == 0 {
			return nil, ""
		}
		ch, _ := choices[0].(map[string]any)
		msg, _ := ch["message"].(map[string]any)
		ms := chatMessages([]any{msg})
		if len(ms) == 0 {
			return nil, str(ch["finish_reason"])
		}
		ms[0].Role = "assistant"
		return &ms[0], str(ch["finish_reason"])
	}
}

func anthropicSystem(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []any:
		var parts []string
		for _, b := range s {
			if m, ok := b.(map[string]any); ok {
				parts = append(parts, str(m["text"]))
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func anthropicTools(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, t := range list {
		m, _ := t.(map[string]any)
		if m == nil {
			continue
		}
		if m["input_schema"] == nil {
			// A server tool (web_search, code_execution…): kept as declared.
			out = append(out, m)
			continue
		}
		out = append(out, map[string]any{"type": "function", "function": map[string]any{
			"name": m["name"], "description": m["description"], "parameters": m["input_schema"]}})
	}
	return out
}

func anthropicMessages(v any) []Message {
	list, _ := v.([]any)
	var out []Message
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		role := str(m["role"])
		switch c := m["content"].(type) {
		case string:
			out = append(out, Message{Role: role, Content: c})
		case []any:
			if role == "assistant" {
				out = append(out, anthropicAssistant(c))
				continue
			}
			var parts []any
			for _, b := range c {
				bm, _ := b.(map[string]any)
				switch bm["type"] {
				case "tool_result":
					out = append(out, Message{Role: "tool", ToolCallID: str(bm["tool_use_id"]), Content: toolResultText(bm["content"]),
						IsError: bm["is_error"] == true})
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": str(bm["text"])})
				case "image", "document":
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaRef(bm["source"])}})
				}
			}
			if len(parts) > 0 {
				out = append(out, Message{Role: role, Content: flatten(parts)})
			}
		}
	}
	return out
}

func anthropicAssistant(content []any) Message {
	m := Message{Role: "assistant"}
	var text []string
	for _, b := range content {
		bm, _ := b.(map[string]any)
		switch bm["type"] {
		case "text":
			text = append(text, str(bm["text"]))
		case "thinking":
			m.ReasoningContent += str(bm["thinking"])
		case "tool_use", "server_tool_use", "mcp_tool_use":
			var tc ToolCall
			tc.ID, tc.Type = str(bm["id"]), "function"
			tc.Function.Name = str(bm["name"])
			args, _ := json.Marshal(bm["input"])
			tc.Function.Arguments = string(args)
			m.ToolCalls = append(m.ToolCalls, tc)
		}
	}
	m.Content = strings.Join(text, "")
	return m
}

func toolResultText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if m, ok := b.(map[string]any); ok {
				if t := str(m["text"]); t != "" {
					parts = append(parts, t)
				} else if m["type"] == "image" {
					parts = append(parts, "[image "+mediaRef(m["source"])+"]")
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func mediaRef(v any) string {
	m, _ := v.(map[string]any)
	if m == nil {
		return ""
	}
	if ref := str(m["$tokamak_blob"]); ref != "" {
		return "tokamak-blob:" + ref
	}
	if m["type"] == "url" {
		return str(m["url"])
	}
	if d := str(m["data"]); d != "" {
		return "data:" + str(m["media_type"]) + ";base64," + d
	}
	return ""
}

func chatMessages(v any) []Message {
	list, _ := v.([]any)
	var out []Message
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		msg := Message{Role: str(m["role"]), Content: m["content"], ToolCallID: str(m["tool_call_id"])}
		msg.ReasoningContent = str(m["reasoning_content"]) + str(m["reasoning"])
		calls, _ := m["tool_calls"].([]any)
		for _, c := range calls {
			cm, _ := c.(map[string]any)
			var tc ToolCall
			tc.ID, tc.Type = str(cm["id"]), "function"
			if fn, ok := cm["function"].(map[string]any); ok {
				tc.Function.Name = str(fn["name"])
				tc.Function.Arguments = argString(fn["arguments"])
			}
			msg.ToolCalls = append(msg.ToolCalls, tc)
		}
		out = append(out, msg)
	}
	return out
}

func responsesInput(v any) []Message {
	switch in := v.(type) {
	case string:
		return []Message{{Role: "user", Content: in}}
	case []any:
		var out []Message
		for _, raw := range in {
			m, _ := raw.(map[string]any)
			switch str(m["type"]) {
			case "function_call":
				var tc ToolCall
				tc.ID, tc.Type = str(m["call_id"]), "function"
				tc.Function.Name, tc.Function.Arguments = str(m["name"]), argString(m["arguments"])
				out = append(out, Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{tc}})
			case "function_call_output":
				out = append(out, Message{Role: "tool", ToolCallID: str(m["call_id"]), Content: toolResultText(m["output"])})
			case "reasoning":
				var parts []string
				summary, _ := m["summary"].([]any)
				for _, s := range summary {
					if sm, ok := s.(map[string]any); ok {
						parts = append(parts, str(sm["text"]))
					}
				}
				out = append(out, Message{Role: "assistant", Content: "", ReasoningContent: strings.Join(parts, "\n")})
			default:
				role := str(m["role"])
				if role == "" {
					role = "assistant"
				}
				var text []string
				switch c := m["content"].(type) {
				case string:
					text = append(text, c)
				case []any:
					for _, p := range c {
						if pm, ok := p.(map[string]any); ok {
							text = append(text, str(pm["text"]))
						}
					}
				}
				out = append(out, Message{Role: role, Content: strings.Join(text, "")})
			}
		}
		return out
	}
	return nil
}

func responsesTools(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, t := range list {
		m, _ := t.(map[string]any)
		if m["type"] == "function" && m["function"] == nil {
			out = append(out, map[string]any{"type": "function", "function": map[string]any{
				"name": m["name"], "description": m["description"], "parameters": m["parameters"]}})
			continue
		}
		out = append(out, m)
	}
	return out
}

func argString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func flatten(parts []any) any {
	if len(parts) == 1 {
		if m, ok := parts[0].(map[string]any); ok && m["type"] == "text" {
			return m["text"]
		}
	}
	return parts
}

func textOf(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				parts = append(parts, str(m["text"]))
			}
		}
		return strings.Join(parts, "\n")
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}
