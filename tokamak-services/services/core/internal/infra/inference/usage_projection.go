package inference

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// usageProjection strips unneeded JSON values while bytes arrive. It retains
// only the envelope and metering fields, so arbitrarily large output strings
// and arrays cannot evict usage or masquerade as top-level usage in a tail.
type usageProjection struct {
	out                                                    bytes.Buffer
	stack                                                  []projectionFrame
	token                                                  []byte
	inString, escape, keyToken, keepToken, scalar, invalid bool
	// images counts the direct members of the envelope's top-level `data`
	// array (the Images API's result list). The members themselves are not
	// kept: a base64 image is megabytes the projection must not retain.
	images int
	// undecodable records that the envelope already holds a string value
	// under its top-level `delta` key. wireEnvelope.Delta is an object, so
	// json.Unmarshal must fail with a type error, and envelope() answers nil
	// without running the decoder. This is the shape of every Responses
	// `*.delta` event, whose text is otherwise decoded only to be refused.
	undecodable bool
}
type projectionFrame struct {
	kind            byte
	role, key       string
	active, keyNext bool
}

func projectionRole(parent, key string) string {
	switch parent {
	case "envelope":
		switch key {
		case "response", "message":
			return "envelope"
		case "usage":
			return "usage"
		case "delta":
			return "delta"
		case "choices":
			return "choices"
		case "id", "model", "object", "type", "status", "stop_reason", "finish_reason":
			return "scalar"
		}
	case "choices":
		if key == "finish_reason" {
			return "scalar"
		}
	case "delta":
		if key == "stop_reason" {
			return "scalar"
		}
	case "usage":
		switch key {
		case "estimated", "input_tokens", "output_tokens", "prompt_tokens", "completion_tokens", "cache_read_input_tokens", "cache_creation_input_tokens":
			return "scalar"
		case "type", "seconds":
			// A transcription's duration usage: {"type": "duration", "seconds": n}.
			return "scalar"
		case "input_tokens_details", "prompt_tokens_details":
			return "details"
		case "cache_creation":
			return "cache_creation"
		}
	case "cache_creation":
		// Anthropic's per-TTL split of cache_creation_input_tokens.
		switch key {
		case "ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens":
			return "scalar"
		}
	case "details":
		if key == "cached_tokens" {
			return "scalar"
		}
	}
	return ""
}

func (p *usageProjection) valueRole() string {
	if len(p.stack) == 0 {
		return "envelope"
	}
	f := p.stack[len(p.stack)-1]
	if !f.active {
		return ""
	}
	if f.kind == '[' {
		return f.role
	}
	return projectionRole(f.role, f.key)
}
func (p *usageProjection) active() bool { return len(p.stack) == 0 || p.stack[len(p.stack)-1].active }
func (p *usageProjection) emit(b []byte) {
	if p.out.Len()+len(b) > usageTailBytes {
		p.invalid = true
		return
	}
	p.out.Write(b)
}
func (p *usageProjection) finishToken() {
	if p.keyToken {
		key, ok := decodeProjectionKey(p.token)
		if !ok {
			p.invalid = true
			return
		}
		p.stack[len(p.stack)-1].key = key
	}
	if p.keepToken {
		p.emit(p.token)
	}
	p.token = p.token[:0]
	p.scalar = false
}
func (p *usageProjection) Write(data []byte) {
	for i := 0; i < len(data); i++ {
		if p.invalid {
			return
		}
		b := data[i]
		if p.inString {
			// Inside a string that is neither kept nor a key, a byte other than
			// a quote, a backslash or a control character changes no state, so
			// the run of them (generated text, almost all of a stream) is
			// skipped in one tight loop instead of one state step per byte.
			if !p.keepToken && !p.keyToken && !p.escape {
				for i < len(data) && plainStringByte[data[i]] {
					i++
				}
				if i == len(data) {
					return
				}
				b = data[i]
			}
			if b < 0x20 {
				p.invalid = true
				return
			}
			if p.keepToken || p.keyToken {
				if len(p.token) >= 512 {
					p.invalid = true
					return
				}
				p.token = append(p.token, b)
			}
			if p.escape {
				p.escape = false
				continue
			}
			if b == '\\' {
				p.escape = true
				continue
			}
			if b == '"' {
				p.inString = false
				p.finishToken()
			}
			continue
		}
		if p.scalar {
			if !scalarDelimiter(b) {
				if p.keepToken {
					if len(p.token) > 64 {
						p.invalid = true
						return
					}
					p.token = append(p.token, b)
				}
				continue
			}
			p.finishToken()
		}
		switch b {
		case ' ', '\r', '\n', '\t':
			continue
		case '"':
			p.countImage()
			p.keyToken = len(p.stack) > 0 && p.stack[len(p.stack)-1].kind == '{' && p.stack[len(p.stack)-1].keyNext
			p.keepToken = p.active() && (p.keyToken || p.valueRole() != "")
			if p.keyToken && !p.active() {
				p.keyToken = false
			}
			if !p.keyToken && p.active() && !p.keepToken {
				p.emit([]byte("null"))
			}
			if p.keepToken && !p.keyToken && len(p.stack) == 1 {
				if f := p.stack[0]; f.kind == '{' && f.role == "envelope" && f.key == "delta" {
					p.undecodable = true
				}
			}
			p.inString = true
			if p.keepToken || p.keyToken {
				p.token = append(p.token[:0], b)
			}
		case '{', '[':
			p.countImage()
			role := p.valueRole()
			active := p.active() && role != ""
			if role == "" && p.imagesArrayNext(b) {
				role = "data"
			}
			if active {
				p.emit([]byte{b})
			} else if p.active() {
				p.emit([]byte("null"))
			}
			if len(p.stack) >= 128 {
				p.invalid = true
				return
			}
			p.stack = append(p.stack, projectionFrame{kind: b, role: role, active: active, keyNext: b == '{'})
		case '}', ']':
			if len(p.stack) == 0 {
				p.invalid = true
				return
			}
			if p.active() {
				p.emit([]byte{b})
			}
			p.stack = p.stack[:len(p.stack)-1]
		case ':':
			if len(p.stack) == 0 {
				p.invalid = true
				return
			}
			if p.active() {
				p.emit([]byte{b})
			}
			p.stack[len(p.stack)-1].keyNext = false
		case ',':
			if p.active() {
				p.emit([]byte{b})
			}
			if len(p.stack) > 0 {
				p.stack[len(p.stack)-1].keyNext = p.stack[len(p.stack)-1].kind == '{'
			}
		default:
			p.countImage()
			p.scalar = true
			p.keyToken = false
			p.keepToken = p.active() && p.valueRole() != ""
			if p.keepToken {
				p.token = append(p.token[:0], b)
			} else if p.active() {
				p.emit([]byte("null"))
			}
		}
	}
}

// plainStringByte marks the bytes that, inside a string literal, are neither
// its closing quote, an escape introducer nor a control character.
var plainStringByte = func() (t [256]bool) {
	for b := 0x20; b < 256; b++ {
		t[b] = b != '"' && b != '\\'
	}
	return t
}()

// scalarDelimiter reports whether b ends a bare scalar (number, true, false,
// null): JSON whitespace or a structural close/separator.
func scalarDelimiter(b byte) bool {
	switch b {
	case ' ', '\r', '\n', '\t', ',', '}', ']':
		return true
	}
	return false
}

// decodeProjectionKey decodes a complete object-key token (quotes included).
//
// It returns exactly what json.Unmarshal into a string returns. A key with no
// escape and valid UTF-8 decodes to its own bytes, which is the only form a
// real upstream sends, so that case is answered without a decoder; every other
// key (escapes, invalid UTF-8 needing U+FFFD replacement) still goes through
// json.Unmarshal. The keys the projection acts on are returned as constants, so
// the common case allocates nothing.
func decodeProjectionKey(token []byte) (string, bool) {
	if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
		inner := token[1 : len(token)-1]
		if bytes.IndexByte(inner, '\\') < 0 && bytes.IndexByte(inner, '"') < 0 && utf8.Valid(inner) && !hasControlByte(inner) {
			if known, ok := internProjectionKey(inner); ok {
				return known, true
			}
			return string(inner), true
		}
	}
	var key string
	if json.Unmarshal(token, &key) != nil {
		return "", false
	}
	return key, true
}

func hasControlByte(b []byte) bool {
	for _, c := range b {
		if c < 0x20 {
			return true
		}
	}
	return false
}

// internProjectionKey returns a constant for the keys streams repeat on every
// frame. It is only an allocation cache: a key missing here is still decoded
// correctly, as a fresh string.
func internProjectionKey(b []byte) (string, bool) {
	switch string(b) {
	case "response":
		return "response", true
	case "message":
		return "message", true
	case "usage":
		return "usage", true
	case "delta":
		return "delta", true
	case "choices":
		return "choices", true
	case "data":
		return "data", true
	case "id":
		return "id", true
	case "model":
		return "model", true
	case "object":
		return "object", true
	case "type":
		return "type", true
	case "status":
		return "status", true
	case "stop_reason":
		return "stop_reason", true
	case "finish_reason":
		return "finish_reason", true
	case "estimated":
		return "estimated", true
	case "input_tokens":
		return "input_tokens", true
	case "output_tokens":
		return "output_tokens", true
	case "prompt_tokens":
		return "prompt_tokens", true
	case "completion_tokens":
		return "completion_tokens", true
	case "total_tokens":
		return "total_tokens", true
	case "cache_read_input_tokens":
		return "cache_read_input_tokens", true
	case "cache_creation_input_tokens":
		return "cache_creation_input_tokens", true
	case "input_tokens_details":
		return "input_tokens_details", true
	case "prompt_tokens_details":
		return "prompt_tokens_details", true
	case "output_tokens_details":
		return "output_tokens_details", true
	case "completion_tokens_details":
		return "completion_tokens_details", true
	case "cache_creation":
		return "cache_creation", true
	case "ephemeral_5m_input_tokens":
		return "ephemeral_5m_input_tokens", true
	case "ephemeral_1h_input_tokens":
		return "ephemeral_1h_input_tokens", true
	case "cached_tokens":
		return "cached_tokens", true
	case "created":
		return "created", true
	case "created_at":
		return "created_at", true
	case "system_fingerprint":
		return "system_fingerprint", true
	case "index":
		return "index", true
	case "logprobs":
		return "logprobs", true
	case "sequence_number":
		return "sequence_number", true
	case "output":
		return "output", true
	case "error":
		return "error", true
	case "incomplete_details":
		return "incomplete_details", true
	case "content":
		return "content", true
	case "role":
		return "role", true
	case "stop_sequence":
		return "stop_sequence", true
	case "item_id":
		return "item_id", true
	case "output_index":
		return "output_index", true
	case "content_index":
		return "content_index", true
	case "content_block":
		return "content_block", true
	case "text":
		return "text", true
	case "service_tier":
		return "service_tier", true
	}
	return "", false
}

// reset empties the projection for the next SSE event while keeping the
// buffers it has already grown, so each event does not reallocate them.
func (p *usageProjection) reset() {
	out, stack, token := p.out, p.stack[:0], p.token[:0]
	out.Reset()
	*p = usageProjection{out: out, stack: stack, token: token}
}

// imagesArrayNext reports whether the value about to open is the envelope's
// top-level `data` array: the Images API's result list, which the projection
// does not keep but whose members it counts.
func (p *usageProjection) imagesArrayNext(b byte) bool {
	if b != '[' || len(p.stack) != 1 {
		return false
	}
	f := p.stack[0]
	return f.kind == '{' && f.role == "envelope" && f.key == "data"
}

// countImage counts a value that starts as a direct member of the top-level
// `data` array. Called at every value start; it is a no-op elsewhere.
func (p *usageProjection) countImage() {
	if len(p.stack) != 2 {
		return
	}
	f := p.stack[1]
	if f.kind == '[' && f.role == "data" && !f.active {
		p.images++
	}
}

func (p *usageProjection) envelope() *wireEnvelope {
	if p.invalid || p.inString || len(p.stack) > 0 || p.undecodable {
		return nil
	}
	var env wireEnvelope
	if json.Unmarshal(p.out.Bytes(), &env) != nil {
		return nil
	}
	return &env
}

// continuable distinguishes truncated JSON from a malformed completed prefix.
// SSE data lines may split an object, but cannot split a JSON string literal
// across their inserted newline. The projection and pending token are bounded.
func (p *usageProjection) continuable() bool {
	if p.invalid || p.inString || len(p.stack) == 0 {
		return false
	}
	candidate := append(append([]byte(nil), p.out.Bytes()...), p.token...)
	var value json.RawMessage
	err := json.Unmarshal(candidate, &value)
	return err != nil && err.Error() == "unexpected end of JSON input"
}
