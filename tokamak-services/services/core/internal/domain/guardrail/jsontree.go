package guardrail

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"
)

// node is one value of a parsed JSON document, carrying the byte span of its
// token in the source. Only what the guardrail needs is kept: object keys in
// order, array items, and the decoded text of strings. Every rewrite replaces
// whole string tokens by span, so the bytes between them — key order,
// whitespace, number spelling, unknown fields, duplicate keys — are never
// touched. Offsets are BYTE offsets throughout (no rune indexes anywhere).
type node struct {
	kind  byte // 'o' object, 'a' array, 's' string, 'x' anything else
	start int
	end   int
	keys  []string
	vals  []*node
	items []*node
	str   string
}

const maxJSONDepth = 512

var errJSONSyntax = errors.New("guardrail: malformed JSON")

// parseJSON parses one JSON value spanning the whole of raw (surrounding
// whitespace allowed).
func parseJSON(raw []byte) (*node, error) {
	p := &jsonParser{b: raw}
	p.ws()
	n, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.i != len(p.b) {
		return nil, errJSONSyntax
	}
	return n, nil
}

type jsonParser struct {
	b []byte
	i int
}

func (p *jsonParser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *jsonParser) value(depth int) (*node, error) {
	if depth > maxJSONDepth || p.i >= len(p.b) {
		return nil, errJSONSyntax
	}
	switch p.b[p.i] {
	case '{':
		return p.object(depth)
	case '[':
		return p.array(depth)
	case '"':
		return p.string()
	default:
		return p.scalar()
	}
}

func (p *jsonParser) object(depth int) (*node, error) {
	n := &node{kind: 'o', start: p.i}
	p.i++
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == '}' {
		p.i++
		n.end = p.i
		return n, nil
	}
	for {
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != '"' {
			return nil, errJSONSyntax
		}
		k, err := p.string()
		if err != nil {
			return nil, err
		}
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != ':' {
			return nil, errJSONSyntax
		}
		p.i++
		p.ws()
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		n.keys = append(n.keys, k.str)
		n.vals = append(n.vals, v)
		p.ws()
		if p.i >= len(p.b) {
			return nil, errJSONSyntax
		}
		if p.b[p.i] == ',' {
			p.i++
			continue
		}
		if p.b[p.i] == '}' {
			p.i++
			n.end = p.i
			return n, nil
		}
		return nil, errJSONSyntax
	}
}

func (p *jsonParser) array(depth int) (*node, error) {
	n := &node{kind: 'a', start: p.i}
	p.i++
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == ']' {
		p.i++
		n.end = p.i
		return n, nil
	}
	for {
		p.ws()
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		n.items = append(n.items, v)
		p.ws()
		if p.i >= len(p.b) {
			return nil, errJSONSyntax
		}
		if p.b[p.i] == ',' {
			p.i++
			continue
		}
		if p.b[p.i] == ']' {
			p.i++
			n.end = p.i
			return n, nil
		}
		return nil, errJSONSyntax
	}
}

func (p *jsonParser) string() (*node, error) {
	start := p.i
	p.i++
	escaped := false
	for p.i < len(p.b) {
		c := p.b[p.i]
		switch {
		case c == '\\':
			escaped = true
			p.i += 2
			continue
		case c == '"':
			p.i++
			n := &node{kind: 's', start: start, end: p.i}
			body := p.b[start+1 : p.i-1]
			if !escaped {
				if !utf8.Valid(body) {
					return nil, errJSONSyntax
				}
				n.str = string(body)
				return n, nil
			}
			var s string
			if err := json.Unmarshal(p.b[start:p.i], &s); err != nil {
				return nil, errJSONSyntax
			}
			n.str = s
			return n, nil
		case c < 0x20:
			return nil, errJSONSyntax
		}
		p.i++
	}
	return nil, errJSONSyntax
}

func (p *jsonParser) scalar() (*node, error) {
	start := p.i
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ',', '}', ']', ' ', '\t', '\n', '\r':
			goto done
		}
		p.i++
	}
done:
	tok := p.b[start:p.i]
	if len(tok) == 0 {
		return nil, errJSONSyntax
	}
	switch string(tok) {
	case "true", "false", "null":
	default:
		if _, err := strconv.ParseFloat(string(tok), 64); err != nil {
			return nil, errJSONSyntax
		}
	}
	return &node{kind: 'x', start: start, end: p.i}, nil
}

// get returns the value of the LAST occurrence of key in an object (the
// occurrence a last-wins decoder keeps); nil when absent or not an object.
func (n *node) get(key string) *node {
	if n == nil || n.kind != 'o' {
		return nil
	}
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i] == key {
			return n.vals[i]
		}
	}
	return nil
}

// strOf is the string value of key, "" when absent or not a string.
func (n *node) strOf(key string) string {
	if v := n.get(key); v != nil && v.kind == 's' {
		return v.str
	}
	return ""
}

// encodeJSONString renders s as a JSON string token without HTML escaping, so
// a rewritten value carries only the escapes JSON requires.
func encodeJSONString(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// tokenEdit replaces raw[start:end] (one whole string token) with the encoding
// of value.
type tokenEdit struct {
	start, end int
	value      string
}

// applyTokenEdits splices the edits into a copy of raw. Edits must not overlap;
// each covers exactly one string token, so the document stays valid JSON.
func applyTokenEdits(raw []byte, edits []tokenEdit) []byte {
	if len(edits) == 0 {
		return raw
	}
	sorted := append([]tokenEdit(nil), edits...)
	// insertion sort ascending by start — edit counts are small
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].start < sorted[j-1].start; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	out := make([]byte, 0, len(raw)+64)
	prev := 0
	for _, e := range sorted {
		if e.start < prev {
			continue
		}
		out = append(out, raw[prev:e.start]...)
		out = append(out, encodeJSONString(e.value)...)
		prev = e.end
	}
	return append(out, raw[prev:]...)
}
