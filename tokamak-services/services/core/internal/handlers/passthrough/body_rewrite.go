package passthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RewriteBody applies the ONLY two edits a forward is permitted to make to the
// caller's JSON body, and leaves every other byte exactly where it was.
//
//  1. `model` is replaced with the provider's own model id. The public id is
//     Tokamak's; the provider needs its own. Every top-level occurrence is
//     rewritten (JSON permits duplicate keys and this layer cannot know which
//     one the provider's decoder keeps), and an occurrence that already carries
//     the target value is left untouched.
//  2. When ensureStreamUsage is set, `stream_options.include_usage` is forced to
//     true. This is metering, not transformation: an OpenAI-dialect stream
//     reports usage only on request, and a generation with no usage frame cannot
//     be settled against evidence (AT-39 then releases it uncharged). The one
//     visible consequence for the caller is a final chunk with empty `choices`
//     carrying `usage`, which is the shape the dialect itself defines.
//
// Anything else — whitespace, key order, unknown fields, number formatting,
// duplicate keys — is preserved, which is the whole point of forwarding the raw
// bytes rather than a struct round-trip.
//
// The body must be a single JSON object. Anything else is an error, because a
// model cannot be substituted into a body this layer cannot read, and forwarding
// it unchanged would send the PUBLIC model id to a provider that does not know it.
func RewriteBody(raw []byte, model string, ensureStreamUsage bool) ([]byte, error) {
	if model == "" && !ensureStreamUsage {
		return raw, nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	open, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("body is not JSON: %w", err)
	}
	if d, ok := open.(json.Delim); !ok || d != '{' {
		return nil, errors.New("body is not a JSON object")
	}

	type edit struct {
		start, end  int64
		replacement []byte
	}
	var edits []edit
	streaming := false
	hasStreamOptions := false
	// One edit per top-level stream_options occurrence: JSON permits duplicate
	// keys, and this layer cannot know whether the provider's decoder keeps the
	// first or the last, so — exactly as for `model` — every occurrence is
	// forced, and none can carry an unmetered copy past the guarantee.
	var streamOptionEdits []edit

	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return nil, fmt.Errorf("malformed body: %w", keyErr)
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if valErr := dec.Decode(&value); valErr != nil {
			return nil, fmt.Errorf("malformed body: %w", valErr)
		}
		end := dec.InputOffset()
		start := end - int64(len(value))

		switch {
		case model != "" && strings.EqualFold(key, "model"):
			var current string
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &current) != nil {
				// A model that is not a string is the caller's mistake; repairing it
				// would forward a request the caller never sent.
				return nil, errors.New("model must be a JSON string")
			}
			if current == model {
				continue
			}
			quoted, _ := json.Marshal(model)
			edits = append(edits, edit{start: start, end: end, replacement: quoted})
		case ensureStreamUsage && strings.EqualFold(key, "stream"):
			// Any occurrence saying true counts: a first-key-wins decoder would
			// otherwise stream a body whose last `stream` said false.
			streaming = streaming || bytes.Equal(bytes.TrimSpace(value), []byte("true"))
		case ensureStreamUsage && strings.EqualFold(key, "stream_options"):
			hasStreamOptions = true
			merged, changed, optErr := forceIncludeUsage(value)
			if optErr != nil {
				return nil, optErr
			}
			if changed {
				streamOptionEdits = append(streamOptionEdits, edit{start: start, end: end, replacement: merged})
			}
		}
	}

	closing, closeErr := dec.Token()
	if closeErr != nil {
		return nil, fmt.Errorf("malformed body: %w", closeErr)
	}
	if d, ok := closing.(json.Delim); !ok || d != '}' {
		return nil, errors.New("malformed body: object not closed")
	}
	closeAt := dec.InputOffset() - 1
	if _, tailErr := dec.Token(); tailErr != io.EOF {
		return nil, errors.New("malformed body: trailing content after the object")
	}

	if streaming {
		if hasStreamOptions {
			edits = append(edits, streamOptionEdits...)
		} else {
			// A leading comma is always right: streaming is true only when a
			// `stream` key was seen, so the object is never empty here.
			insert := []byte(`,"stream_options":{"include_usage":true}`)
			edits = append(edits, edit{start: closeAt, end: closeAt, replacement: insert})
		}
	}
	if len(edits) == 0 {
		return raw, nil
	}

	// Apply from the end so earlier offsets stay valid.
	for i := 0; i < len(edits); i++ {
		for j := i + 1; j < len(edits); j++ {
			if edits[j].start > edits[i].start {
				edits[i], edits[j] = edits[j], edits[i]
			}
		}
	}
	out := make([]byte, 0, len(raw)+64)
	out = append(out, raw...)
	for _, e := range edits {
		tail := append([]byte(nil), out[e.end:]...)
		out = append(append(out[:e.start], e.replacement...), tail...)
	}
	return out, nil
}

// forceIncludeUsage returns the stream_options object with include_usage set to
// true. Members are re-emitted from their ORIGINAL bytes in their original
// order — keys, values, duplicates, unknown fields all survive — with every
// member whose key folds to include_usage (the folding a Go-style decoder
// applies, so `Include_Usage` or a Unicode look-alike cannot shadow the injected
// one) removed. Only whitespace inside the object is normalized. `null` counts
// as an absent object. Any other non-object is the caller's mistake and is
// refused rather than repaired.
func forceIncludeUsage(value json.RawMessage) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(value)
	if bytes.Equal(trimmed, []byte("null")) {
		return []byte(`{"include_usage":true}`), true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(value))
	dec.UseNumber()
	open, err := dec.Token()
	if err != nil {
		return nil, false, fmt.Errorf("malformed stream_options: %w", err)
	}
	if d, ok := open.(json.Delim); !ok || d != '{' {
		return nil, false, errors.New("stream_options must be a JSON object")
	}
	out := []byte(`{"include_usage":true`)
	alreadyTrue := false
	dropped := 0
	for dec.More() {
		// The key starts at the first byte after the separator; Token() only hands
		// back the decoded string, so its raw bytes are cut from the input.
		keyStart := dec.InputOffset()
		for keyStart < int64(len(value)) && (value[keyStart] == ',' || value[keyStart] == ' ' || value[keyStart] == '\t' || value[keyStart] == '\n' || value[keyStart] == '\r') {
			keyStart++
		}
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return nil, false, fmt.Errorf("malformed stream_options: %w", keyErr)
		}
		keyEnd := dec.InputOffset()
		key, _ := keyTok.(string)
		var member json.RawMessage
		if valErr := dec.Decode(&member); valErr != nil {
			return nil, false, fmt.Errorf("malformed stream_options: %w", valErr)
		}
		if strings.EqualFold(key, "include_usage") {
			dropped++
			alreadyTrue = bytes.Equal(bytes.TrimSpace(member), []byte("true"))
			continue
		}
		out = append(out, ',')
		out = append(out, value[keyStart:keyEnd]...)
		out = append(out, ':')
		out = append(out, member...)
	}
	if _, err := dec.Token(); err != nil {
		return nil, false, fmt.Errorf("malformed stream_options: %w", err)
	}
	if dropped == 1 && alreadyTrue {
		// Exactly one include_usage and it is already true: nothing to change.
		return nil, false, nil
	}
	return append(out, '}'), true, nil
}

// IsJSONObject reports whether raw is exactly one well-formed JSON object — the
// only body shape a forward can substitute a model into.
func IsJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// ModelOf is the caller's `model`, read from the raw body without decoding the
// rest of it. It is "" when the body is not an object or carries no string model.
// A caller holding the gin context uses ModelOfRequest, which parses once per
// request.
func ModelOf(raw []byte) string {
	return parseBodyShape(raw).Model
}
