package guardrail

import (
	"strconv"
	"strings"
)

// Dialect is the wire format of a request or response.
type Dialect string

const (
	DialectChat      Dialect = "chat"
	DialectMessages  Dialect = "messages"
	DialectResponses Dialect = "responses"
	DialectText      Dialect = "text"
)

// DialectForPath maps a forward's upstream path to its dialect.
func DialectForPath(path string) Dialect {
	p := strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(p, "/messages") || strings.HasSuffix(p, "/messages/count_tokens"):
		return DialectMessages
	case strings.Contains(p, "/responses"):
		return DialectResponses
	default:
		return DialectChat
	}
}

// Trust levels of a span: who wrote the text.
const (
	TrustUser      = "user"
	TrustSystem    = "system"
	TrustTool      = "tool"
	TrustAssistant = "assistant"
)

// Span is one piece of scanned text and where it lives.
type Span struct {
	Path   string
	Text   string
	Trust  string
	Latest bool
	node   *node
}

// Keys whose string values are identifiers, enums or opaque payloads — never
// prose a person wrote. Everything else under the content roots is scanned:
// a missed field is how every surveyed gateway was bypassed, so the walker
// scans by default and skips by name.
var skipKeys = map[string]bool{
	"model": true, "role": true, "type": true, "id": true, "tool_use_id": true, "call_id": true,
	"tool_call_id": true, "name": true, "signature": true, "data": true, "media_type": true, "mime_type": true,
	"url": true, "image_url": true, "detail": true, "encrypted_content": true, "cache_control": true,
	"status": true, "object": true, "finish_reason": true, "stop_reason": true, "stop_sequence": true,
	"index": true, "file_id": true, "file_data": true, "filename": true, "logprobs": true, "citations": true,
	"annotations": true, "audio": true, "item_id": true, "response_id": true,
}

// Content blocks never scanned or rewritten: signed reasoning (rewriting it
// would invalidate the provider's signature) and binary media.
var skipTypes = map[string]bool{
	"thinking": true, "redacted_thinking": true, "reasoning": true, "image": true, "image_url": true,
	"input_image": true, "input_file": true, "input_audio": true, "file": true,
}

type walker struct {
	spans []Span
}

func (w *walker) walk(n *node, path, trust string, latest bool) {
	if n == nil {
		return
	}
	switch n.kind {
	case 's':
		if n.str == "" || (strings.HasPrefix(n.str, "data:") && len(n.str) > 256) {
			return
		}
		w.spans = append(w.spans, Span{Path: path, Text: n.str, Trust: trust, Latest: latest, node: n})
	case 'o':
		t := n.strOf("type")
		if skipTypes[t] {
			return
		}
		switch t {
		case "tool_result", "function_call_output", "custom_tool_call_output":
			trust = TrustTool
		case "document":
			if src := n.get("source"); src != nil && src.strOf("type") == "text" {
				if d := src.get("data"); d != nil && d.kind == 's' {
					w.spans = append(w.spans, Span{Path: path + ".source.data", Text: d.str, Trust: TrustTool, Latest: latest, node: d})
				}
			}
			return
		}
		for i, k := range n.keys {
			if skipKeys[k] {
				continue
			}
			w.walk(n.vals[i], path+"."+k, trust, latest)
		}
	case 'a':
		for i, it := range n.items {
			w.walk(it, path+"["+strconv.Itoa(i)+"]", trust, latest)
		}
	}
}

func roleTrust(role string) string {
	switch role {
	case "system", "developer":
		return TrustSystem
	case "assistant", "model":
		return TrustAssistant
	case "tool", "function":
		return TrustTool
	}
	return TrustUser
}

// extractRequest returns every scannable string in a request body.
func extractRequest(root *node) []Span {
	w := &walker{}
	if root == nil || root.kind != 'o' {
		return nil
	}
	for i, k := range root.keys {
		v := root.vals[i]
		switch k {
		case "messages", "input":
			if v.kind == 'a' {
				last := len(v.items) - 1
				for j, msg := range v.items {
					trust := TrustUser
					if msg.kind == 'o' {
						trust = roleTrust(msg.strOf("role"))
						switch msg.strOf("type") {
						case "function_call_output", "custom_tool_call_output":
							trust = TrustTool
						case "function_call", "custom_tool_call":
							trust = TrustAssistant
						}
					}
					w.walk(msg, k+"["+strconv.Itoa(j)+"]", trust, j == last)
				}
				continue
			}
			w.walk(v, k, TrustUser, true)
		case "system", "instructions":
			w.walk(v, k, TrustSystem, false)
		case "prompt":
			w.walk(v, k, TrustUser, true)
		}
	}
	return w.spans
}

// extractResponse returns every scannable string in a non-streaming answer.
func extractResponse(root *node) []Span {
	w := &walker{}
	if root == nil || root.kind != 'o' {
		return nil
	}
	for i, k := range root.keys {
		switch k {
		case "choices", "content", "output":
			w.walk(root.vals[i], k, TrustAssistant, true)
		}
	}
	return w.spans
}
