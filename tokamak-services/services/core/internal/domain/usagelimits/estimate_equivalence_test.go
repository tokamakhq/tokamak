package usagelimits

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// legacyEstimateJSONTokens is the original string → json.Marshal → []rune
// estimate, kept verbatim as the oracle for the single-pass counter.
func legacyEstimateJSONTokens(v any) int64 {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return legacyEstimateTextTokens(string(raw))
}

func legacyEstimateTextTokens(text string) int64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	chars := len([]rune(text))
	tokens := int64(chars / 4)
	if chars%4 != 0 {
		tokens++
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// checkEstimate compares every new entry point with the oracle on s. The
// character count is compared as well as the rounded token figure, so a
// divergence cannot hide inside the divide-by-four.
func checkEstimate(t testing.TB, s string) {
	t.Helper()
	want := legacyEstimateJSONTokens(s)
	raw, _ := json.Marshal(s)
	if got := jsonStringChars(s); got != utf8.RuneCount(raw) {
		t.Fatalf("chars(%q) = %d, json.Marshal has %d runes (%s)", s, got, utf8.RuneCount(raw), raw)
	}
	if got := jsonStringChars([]byte(s)); got != utf8.RuneCount(raw) {
		t.Fatalf("chars([]byte %q) = %d, json.Marshal has %d runes", s, got, utf8.RuneCount(raw))
	}
	if got := EstimateJSONTokens(s); got != want {
		t.Fatalf("EstimateJSONTokens(%q) = %d, want %d", s, got, want)
	}
	if got := EstimateJSONStringTokens(s); got != want {
		t.Fatalf("EstimateJSONStringTokens(%q) = %d, want %d", s, got, want)
	}
	if got := EstimateJSONStringTokens([]byte(s)); got != want {
		t.Fatalf("EstimateJSONStringTokens([]byte %q) = %d, want %d", s, got, want)
	}
}

func TestEstimateJSONStringTokensMatchesMarshal(t *testing.T) {
	n := 0
	// Every byte alone, and every byte pair: covers each ASCII escape class,
	// HTML escaping, DEL, lone continuation/lead bytes and every 2-byte
	// sequence, valid or not.
	for a := 0; a < 256; a++ {
		checkEstimate(t, string([]byte{byte(a)}))
		n++
		for b := 0; b < 256; b++ {
			checkEstimate(t, string([]byte{byte(a), byte(b)}))
			n++
		}
	}
	for _, s := range []string{
		"", " ", "   ", "\t\n", "a", "ab", "abc", "abcd", "abcde",
		"<>&", "\u2028", "\u2029", "a\u2028b\u2029c", "\u2027\u202a",
		"\ufffd", "\xef\xbf\xbd", "\xff", "\xc3", "\xc3\x28", "\xe2\x82", "\xe2\x82\xac", "\xf0\x9f\x9a", "\xf0\x9f\x9a\x80",
		"\xed\xa0\x80", "\xed\xbf\xbf", "\xc0\x80", "\xe0\x80\xaf", "\xf4\x90\x80\x80", "\xf5\x80\x80\x80", "\xf8\x88\x80\x80\x80",
		"\U0010ffff", "\u0085 \u00a0", "\x7f\x00\x1f\b\f\n\r\t\"\\/",
		"Größe 日本語 🚀🔥 <script>alert(\"x\")</script> & C:\\path",
		`{"model":"m","messages":[{"role":"user","content":"hi \u003c\u003e"}]}`,
		strings.Repeat("x", 4097), strings.Repeat("é", 1001), strings.Repeat("\xff", 333), strings.Repeat("<", 77),
	} {
		checkEstimate(t, s)
		n++
	}
	// Every code point boundary class, including surrogates and the
	// replacement character, as encoded runes.
	for r := rune(0); r <= utf8.MaxRune; r += 97 {
		checkEstimate(t, "x"+string(r)+"y")
		n++
	}
	for _, size := range estimateBenchSizes {
		checkEstimate(t, string(estimateFixtureBody(size)))
		n++
	}
	t.Logf("%d estimate comparisons", n)
}

// Non-string values keep the marshal path; the dispatch must not change them.
func TestEstimateJSONTokensNonStringUnchanged(t *testing.T) {
	type named string
	for _, v := range []any{nil, 1, 3.5, true, []string{"a<b", "\xff"}, map[string]any{"k": "\u2028"}, named("<x>"), []byte("raw\xff"), json.RawMessage(`{"a":1}`), func() {}} {
		if got, want := EstimateJSONTokens(v), legacyEstimateJSONTokens(v); got != want {
			t.Fatalf("EstimateJSONTokens(%#v) = %d, want %d", v, got, want)
		}
	}
}

func FuzzEstimateJSONStringTokensMatchesMarshal(f *testing.F) {
	for _, s := range []string{"", "a<b>&c", "\u2028\u2029", "\xff\xc3", "Größe 日本語 🚀", "\x00\x1f\x7f"} {
		f.Add([]byte(s))
	}
	f.Add(estimateFixtureBody(4 << 10))
	f.Fuzz(func(t *testing.T, b []byte) {
		checkEstimate(t, string(b))
	})
}
