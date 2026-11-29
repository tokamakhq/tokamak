package modelgate

import "bytes"

var modelKey = []byte("model")

// peekModel reads the top-level `model` string of a JSON object body without
// validating or decoding the rest of it.
//
// It exists for the replay path only: a request whose organization was just
// answered 404 for a model is looked up by the model it names, and json.Valid
// plus the shape parse were most of core's cost of answering such a request
// again (about 80% of a 50 KiB body's handling in BenchmarkUnknownModelFlood).
//
// It agrees with passthrough.ModelOf wherever it answers, and refuses (ok
// false) wherever the two could disagree, so the caller falls back to the
// full path:
//
//   - the last top-level member whose key matches "model" under
//     strings.EqualFold wins, as with the decoder walk;
//   - any key or model value containing an escape is refused (an escaped key
//     might spell "model"; an escaped value would need decoding);
//   - a `model` that is not a string (null, a number, an object) is refused;
//   - a body that is not one object, or has trailing bytes, is refused.
//
// What it does NOT do is validate the values it skips: a body that is
// malformed somewhere inside another member still yields its model. The
// replay therefore answers such a body with the recorded 404 where the full
// path would have answered 400. Both are refusals and neither forwards
// anything; the difference is documented on the gate.
func peekModel(raw []byte) (string, bool) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return "", false
	}
	var (
		model []byte
		found bool
	)
	for i++; ; {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			// Also an empty object or a trailing comma: no model to read.
			return "", false
		}
		end, escaped := stringEnd(raw, i)
		if end < 0 || escaped {
			return "", false
		}
		key := raw[i+1 : end-1]
		i = skipSpace(raw, end)
		if i >= len(raw) || raw[i] != ':' {
			return "", false
		}
		i = skipSpace(raw, i+1)
		if i >= len(raw) {
			return "", false
		}
		if bytes.EqualFold(key, modelKey) {
			if raw[i] != '"' {
				return "", false
			}
			vend, vesc := stringEnd(raw, i)
			if vend < 0 || vesc {
				return "", false
			}
			model, found = raw[i+1:vend-1], true
			for _, b := range model {
				if b < 0x20 {
					return "", false // not a valid JSON string
				}
			}
			i = vend
		} else {
			i = skipValue(raw, i)
			if i < 0 {
				return "", false
			}
		}
		i = skipSpace(raw, i)
		if i >= len(raw) {
			return "", false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] != '}' {
			return "", false
		}
		i++
		break
	}
	if skipSpace(raw, i) != len(raw) || !found {
		return "", false
	}
	return string(model), true
}

func skipSpace(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// stringEnd returns the index just past the closing quote of the string that
// opens at raw[i], and whether it contains a backslash escape; -1 when the
// string is unterminated.
func stringEnd(raw []byte, i int) (int, bool) {
	escaped := false
	j := i + 1
	for {
		k := bytes.IndexByte(raw[j:], '"')
		if k < 0 {
			return -1, escaped
		}
		q := j + k
		// Count the backslashes immediately before the quote: an odd run
		// escapes it.
		n := 0
		for p := q - 1; p > i && raw[p] == '\\'; p-- {
			n++
		}
		if !escaped && bytes.IndexByte(raw[j:q], '\\') >= 0 {
			escaped = true
		}
		if n%2 == 0 {
			return q + 1, escaped
		}
		j = q + 1
	}
}

// skipValue returns the index just past the value that starts at raw[i], or
// -1. Containers are skipped by bracket depth with strings stepped over whole;
// scalars run to the next delimiter. Nothing is validated.
func skipValue(raw []byte, i int) int {
	switch raw[i] {
	case '"':
		end, _ := stringEnd(raw, i)
		return end
	case '{', '[':
		depth := 0
		for i < len(raw) {
			switch raw[i] {
			case '"':
				end, _ := stringEnd(raw, i)
				if end < 0 {
					return -1
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return -1
	default:
		for i < len(raw) {
			switch raw[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i
			}
			i++
		}
		return i
	}
}
