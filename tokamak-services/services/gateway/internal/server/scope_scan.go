package server

import (
	"encoding/json"
	"strconv"

	"tokamak/contract"
)

// scopeFromJSON reads the scope claims out of a request body in one pass
// over its top-level keys. It used to decode the whole
// body, 50-118 KB for an agent's request, into map[string]any to read at
// most eight keys.
//
// It returns exactly what that decode did, including the behaviours a
// "cleaner" port would be tempted to fix, because these keys set the scope
// the gateway authorizes against (scope_scan_corpus_test.go pins each one
// against the old implementation):
//
//   - the body must be valid JSON as a whole (encoding/json's own validator,
//     so the nesting limit and every syntax rule are the same), and no number
//     anywhere in it may overflow a float64 — json.Unmarshal into `any`
//     failed on such a number, and a failed decode yields no scope;
//   - a top-level `null` decoded into a nil map (no scope, no error); any
//     other non-object failed;
//   - keys match exactly, after JSON unescaping; the last duplicate wins;
//   - a number counts only when its float64 value is integral (so 1e3 and
//     1.0 count, a negative number passes, precision is lost above 2^53, and
//     the conversion is the same float64 → int64 round trip);
//   - a string is trimmed and parsed as base-10 int64: a negative string is
//     0, and an overflowing digit string saturates at MaxInt64;
//   - anything else (bool, null, object, array) is 0 and falls through to
//     the next spelling.
func scopeFromJSON(body []byte) (requestScope, bool) {
	if !json.Valid(body) {
		return requestScope{}, false
	}
	i := skipJSONSpace(body, 0)
	if body[i] != '{' {
		if body[i] == 'n' { // null: a nil map, decoded without error
			return requestScope{Kind: contract.ScopeNone}, false
		}
		return requestScope{}, false
	}
	var values [len(scopeKeySpellings)][]byte
	if !scanTopLevel(body, i, func(key, value []byte) {
		if k := scopeKeyIndex(key); k >= 0 {
			values[k] = value
		}
	}) {
		return requestScope{}, false
	}
	first := func(from, to int) int64 {
		for k := from; k < to; k++ {
			if id := scopeValueInt64(values[k]); id != 0 {
				return id
			}
		}
		return 0
	}
	orgID := first(0, 4)
	teamID := first(4, 6)
	scope := requestScope{Kind: contract.ScopeNone, OrganizationID: orgID, ParentTeamID: teamID}
	switch {
	case teamID != 0:
		scope.Kind = contract.ScopeTeam
		scope.ID = teamID
	case orgID != 0:
		scope.Kind = contract.ScopeOrg
		scope.ID = orgID
	}
	return scope, scope.Kind != contract.ScopeNone || scope.OrganizationID != 0 || scope.ParentTeamID != 0
}

// scopeKeySpellings are tried in this order within each kind: organization
// (0-3), team (4-5).
var scopeKeySpellings = [...]string{
	"organization_id", "organizationId", "org_id", "orgId",
	"team_id", "teamId",
}

// scopeKeyIndex matches a raw, quoted key against the spellings, unescaping
// it first when it carries an escape (as the decoder would).
func scopeKeyIndex(quoted []byte) int {
	raw := quoted[1 : len(quoted)-1]
	escaped := false
	for _, c := range raw {
		if c == '\\' {
			escaped = true
			break
		}
	}
	key := string(raw)
	if escaped {
		if json.Unmarshal(quoted, &key) != nil {
			return -1
		}
	}
	for k, s := range scopeKeySpellings {
		if key == s {
			return k
		}
	}
	return -1
}

// scopeValueInt64 is the old anyInt64 over a raw JSON value: what the decoded
// float64 or string would have yielded.
func scopeValueInt64(value []byte) int64 {
	if len(value) == 0 {
		return 0
	}
	switch c := value[0]; {
	case c == '"':
		var s string
		if json.Unmarshal(value, &s) != nil {
			return 0
		}
		return parseInt64(s)
	case c == '-' || (c >= '0' && c <= '9'):
		v, err := strconv.ParseFloat(string(value), 64)
		if err != nil {
			return 0
		}
		if v == float64(int64(v)) {
			return int64(v)
		}
	}
	return 0
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanTopLevel walks the members of the object at b[i] (b is valid JSON),
// calling member with each raw quoted key and raw value. It checks every
// number in the whole object, nested ones included, and reports false when
// one would overflow a float64.
func scanTopLevel(b []byte, i int, member func(key, value []byte)) bool {
	i = skipJSONSpace(b, i+1) // past '{'
	for b[i] != '}' {
		kEnd := skipJSONString(b, i)
		key := b[i:kEnd]
		i = skipJSONSpace(b, kEnd)
		i = skipJSONSpace(b, i+1) // past ':'
		vEnd, ok := skipJSONValue(b, i)
		if !ok {
			return false
		}
		member(key, b[i:vEnd])
		i = skipJSONSpace(b, vEnd)
		if b[i] == ',' {
			i = skipJSONSpace(b, i+1)
		}
	}
	return true
}

// skipJSONString returns the index just past the string at b[i] == '"'.
func skipJSONString(b []byte, i int) int {
	for j := i + 1; ; j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
}

// skipJSONValue returns the index just past the value at b[i], checking
// every number inside it.
func skipJSONValue(b []byte, i int) (int, bool) {
	depth := 0
	for {
		switch c := b[i]; {
		case c == '"':
			i = skipJSONString(b, i)
		case c == '{' || c == '[':
			depth++
			i++
		case c == '}' || c == ']':
			depth--
			i++
		case c == '-' || (c >= '0' && c <= '9'):
			end := i + 1
			exponent := false
			for end < len(b) {
				d := b[end]
				if d == 'e' || d == 'E' {
					exponent = true
				} else if (d < '0' || d > '9') && d != '.' && d != '+' && d != '-' {
					break
				}
				end++
			}
			if !numberFitsFloat64(b[i:end], exponent) {
				return 0, false
			}
			i = end
		case c == 't' || c == 'n':
			i += 4
		case c == 'f':
			i += 5
		default: // whitespace, ',' and ':' between nested members
			i++
		}
		if depth == 0 {
			return i, true
		}
	}
}

// numberFitsFloat64 reports whether the decoder could have turned this
// number literal into a float64. Without an exponent, a literal needs over
// 300 digits to approach MaxFloat64 (about 1.8e308), so only those and
// exponent forms are parsed; underflow is not an error.
func numberFitsFloat64(lit []byte, exponent bool) bool {
	if !exponent && len(lit) <= 300 {
		return true
	}
	_, err := strconv.ParseFloat(string(lit), 64)
	return err == nil
}
