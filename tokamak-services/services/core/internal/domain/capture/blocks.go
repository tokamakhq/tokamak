package capture

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// A coding agent resends its whole context on every turn: the system prompt,
// twenty-odd tool definitions and a messages array that only grows. The
// request is therefore stored as references to content-addressed blocks
// (docs §5.7): tools as one block, each system block and each message as its
// own, hashed over canonical JSON AFTER redaction. The bucket keeps each block
// once per organization; the record keeps the refs.

// BlockRef names a stored block.
type BlockRef = string

// SplitRequest is the request with its repeated prefix factored out.
type SplitRequest struct {
	// Fields is every top-level request field that is not factored out
	// (model, max_tokens, temperature, metadata, tool_choice, ...).
	Fields map[string]any `json:"fields"`
	// ToolsRef is the tools array as one block.
	ToolsRef BlockRef `json:"tools_ref,omitempty"`
	// SystemRefs are the system blocks; SystemString is set instead when the
	// caller sent system as a plain string (Anthropic allows both).
	SystemRefs   []BlockRef `json:"system_refs,omitempty"`
	SystemString bool       `json:"system_string,omitempty"`
	// MessagesKey is the array the conversation lives in: "messages" for
	// Messages and Chat Completions, "input" for Responses.
	MessagesKey string     `json:"messages_key,omitempty"`
	MessageRefs []BlockRef `json:"message_refs,omitempty"`
	// InputString is set when Responses input was a plain string (kept inline).
	InputString *string `json:"input_string,omitempty"`
}

// Blob is a hoisted image or document.
type Blob struct {
	SHA256    string
	MediaType string
	Data      []byte
}

// Canonical renders a decoded value as canonical JSON: sorted keys (Go's map
// encoding), no HTML escaping, numbers as decoded.
func Canonical(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// Hash is the hex sha256 of b.
func Hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Split factors a decoded request into refs, filling blocks with every block
// it references (sha → canonical JSON).
func Split(req map[string]any, blocks map[string][]byte) SplitRequest {
	out := SplitRequest{Fields: map[string]any{}}
	put := func(v any) BlockRef {
		b := Canonical(v)
		h := Hash(b)
		blocks[h] = b
		return h
	}
	for k, v := range req {
		switch k {
		case "tools":
			if arr, ok := v.([]any); ok && len(arr) > 0 {
				out.ToolsRef = put(v)
				continue
			}
		case "system", "instructions":
			switch sv := v.(type) {
			case string:
				out.SystemRefs = []BlockRef{put(sv)}
				out.SystemString = true
				if k == "instructions" {
					out.Fields["$system_key"] = "instructions"
				}
				continue
			case []any:
				for _, b := range sv {
					out.SystemRefs = append(out.SystemRefs, put(b))
				}
				continue
			}
		case "messages", "input":
			switch mv := v.(type) {
			case []any:
				out.MessagesKey = k
				for _, m := range mv {
					out.MessageRefs = append(out.MessageRefs, put(m))
				}
				continue
			case string:
				if k == "input" {
					s := mv
					out.InputString = &s
					out.MessagesKey = k
					continue
				}
			}
		}
		out.Fields[k] = v
	}
	return out
}

// Join rebuilds the request object from a split and its blocks. A missing
// block is replaced by {"$tokamak_missing_block": sha} rather than failing.
func Join(s SplitRequest, blocks map[string][]byte) map[string]any {
	out := map[string]any{}
	systemKey := "system"
	for k, v := range s.Fields {
		if k == "$system_key" {
			if sk, _ := v.(string); sk != "" {
				systemKey = sk
			}
			continue
		}
		out[k] = v
	}
	get := func(ref BlockRef) any {
		b, ok := blocks[ref]
		if !ok {
			return map[string]any{"$tokamak_missing_block": ref}
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			return map[string]any{"$tokamak_missing_block": ref}
		}
		return v
	}
	if s.ToolsRef != "" {
		out["tools"] = get(s.ToolsRef)
	}
	if len(s.SystemRefs) > 0 {
		if s.SystemString {
			out[systemKey] = get(s.SystemRefs[0])
		} else {
			arr := make([]any, 0, len(s.SystemRefs))
			for _, r := range s.SystemRefs {
				arr = append(arr, get(r))
			}
			out[systemKey] = arr
		}
	}
	if s.MessagesKey != "" {
		if s.InputString != nil {
			out[s.MessagesKey] = *s.InputString
		} else {
			arr := make([]any, 0, len(s.MessageRefs))
			for _, r := range s.MessageRefs {
				arr = append(arr, get(r))
			}
			out[s.MessagesKey] = arr
		}
	}
	return out
}

// HoistMedia replaces inline base64 images/documents in v with typed blob
// references (sidecar) or omission markers (drop), returning the blobs.
// Anthropic `source: {type: base64, media_type, data}` and OpenAI data URLs
// (`data:image/png;base64,...`) are recognised.
func HoistMedia(v any, mode Images) (any, []Blob) {
	if mode == ImagesInline {
		return v, nil
	}
	var blobs []Blob
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case map[string]any:
			if t["type"] == "base64" {
				if data, ok := t["data"].(string); ok && len(data) > 256 {
					mt, _ := t["media_type"].(string)
					return blobRef(data, mt, mode, &blobs)
				}
			}
			for k, val := range t {
				if s, ok := val.(string); ok && strings.HasPrefix(s, "data:") && strings.Contains(s[:min(len(s), 80)], ";base64,") && len(s) > 256 {
					i := strings.Index(s, ";base64,")
					t[k] = blobRef(s[i+8:], s[5:i], mode, &blobs)
					continue
				}
				t[k] = walk(val)
			}
			return t
		}
		return v
	}
	return walk(v), blobs
}

func blobRef(b64, mediaType string, mode Images, blobs *[]Blob) map[string]any {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		raw = []byte(b64)
	}
	if mode == ImagesDrop {
		return map[string]any{"$tokamak_blob": nil, "media_type": mediaType, "bytes": len(raw), "omitted": true}
	}
	h := Hash(raw)
	*blobs = append(*blobs, Blob{SHA256: h, MediaType: mediaType, Data: raw})
	return map[string]any{"$tokamak_blob": h, "media_type": mediaType, "bytes": len(raw)}
}
