package capture

import (
	"regexp"
)

// secretShapes are the credential shapes agents most often paste into tool
// results. Best-effort by design (docs §9): the redactor runs before block
// hashing and before any export, so a secret never survives into a shared
// block or a dataset. Order matters — the PEM block first, then the specific
// token formats before the generic ones.
var secretShapes = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`)},
	{"anthropic_key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{20,}`)},
	{"openai_key", regexp.MustCompile(`sk-(?:proj-|svcacct-)?[A-Za-z0-9_\-]{20,}`)},
	{"github_token", regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})`)},
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"aws_secret_key", regexp.MustCompile(`(?i)aws_secret_access_key\s*[:=]\s*["']?[A-Za-z0-9/+=]{40}`)},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"google_api_key", regexp.MustCompile(`AIza[0-9A-Za-z\-_]{35}`)},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
}

// RedactorVersion is recorded on every record the redactor ran over.
const RedactorVersion = "v1"

// RedactString replaces every secret shape in s with [REDACTED:<kind>] and
// returns the count.
func RedactString(s string) (string, int) {
	n := 0
	for _, shape := range secretShapes {
		s = shape.re.ReplaceAllStringFunc(s, func(string) string {
			n++
			return "[REDACTED:" + shape.kind + "]"
		})
	}
	return s, n
}

// RedactValue walks a decoded JSON value and redacts every string leaf in
// place, except the opaque provider bytes that must round-trip unchanged: the
// signature of a thinking block and the data of a redacted_thinking block.
// Those keys are skipped ONLY on those block types — a "signature" or "data"
// field anywhere else (a tool input, say) is redacted like any other string.
func RedactValue(v any) (any, int) {
	switch t := v.(type) {
	case string:
		return RedactString(t)
	case []any:
		total := 0
		for i := range t {
			var n int
			t[i], n = RedactValue(t[i])
			total += n
		}
		return t, total
	case map[string]any:
		total := 0
		for k, val := range t {
			if (k == "signature" && t["type"] == "thinking") || (k == "data" && t["type"] == "redacted_thinking") {
				continue
			}
			var n int
			t[k], n = RedactValue(val)
			total += n
		}
		return t, total
	}
	return v, 0
}
