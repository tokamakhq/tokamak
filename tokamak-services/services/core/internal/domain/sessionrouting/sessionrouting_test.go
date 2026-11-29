package sessionrouting

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestKeysAreDeterministicScopedAndSecretBound(t *testing.T) {
	k := NewKeyer([]byte("secret-a"))
	first, second := k.Endpoint(9, "sess-1"), k.Endpoint(9, "sess-1")
	if first != second {
		t.Fatal("the same org and session must hash to the same endpoint key")
	}
	if NewKeyer([]byte("secret-a")).Endpoint(9, "sess-1") != k.Endpoint(9, "sess-1") {
		t.Fatal("two replicas with one secret must agree")
	}
	if k.Endpoint(9, "sess-1") == k.Endpoint(10, "sess-1") {
		t.Fatal("two organizations sending the same session id must not share a placement")
	}
	if NewKeyer([]byte("secret-b")).Endpoint(9, "sess-1") == k.Endpoint(9, "sess-1") {
		t.Fatal("a different secret must give a different key: nothing outside core can recompute it")
	}
	if !k.Endpoint(9, "").IsZero() {
		t.Fatal("no session is the zero key, so callers keep round-robin")
	}
	if k.Affinity(9, 1, "claude-sonnet", "s") == k.Affinity(9, 1, "claude-sonnet", "t") {
		t.Fatal("two sessions of one user must get separate affinity slots")
	}
	if k.Affinity(9, 1, "Claude-Sonnet", "s") != k.Affinity(9, 1, "claude-sonnet", "s") {
		t.Fatal("the model is case-folded, as the pool's old key was")
	}
	if k.Affinity(9, 1, "m", "s") == k.Affinity(10, 1, "m", "s") || k.Affinity(9, 1, "m", "s") == k.Affinity(9, 2, "m", "s") {
		t.Fatal("affinity is scoped to org and user")
	}
	if k.Affinity(9, 1, "m", "").IsZero() {
		t.Fatal("affinity without a session still keys on (org, user, model)")
	}
	if k.Endpoint(9, "s") == Key(k.Affinity(9, 0, "", "s")) {
		t.Fatal("endpoint and affinity keys are domain-separated")
	}
}

// Length-prefixed fields: moving a byte between fields changes the key.
func TestFieldsAreLengthPrefixed(t *testing.T) {
	k := NewKeyer([]byte("x"))
	if k.Affinity(1, 2, "ab", "c") == k.Affinity(1, 2, "a", "bc") {
		t.Fatal("ab|c and a|bc must not collide")
	}
	if k.Affinity(1, 23, "m", "s") == k.Affinity(12, 3, "m", "s") {
		t.Fatal("org 1 user 23 and org 12 user 3 must not collide")
	}
}

func TestKeyNeverExposesTheRawSession(t *testing.T) {
	raw := "0b0c7a4e-2c1e-4f6e-9f3d-1a2b3c4d5e6f"
	key := NewKeyer([]byte("x")).Endpoint(9, raw)
	for _, s := range []string{key.Hex(), key.Short()} {
		if strings.Contains(s, raw) || strings.Contains(s, "0b0c7a4e") {
			t.Fatalf("hashed key %q leaks the raw session", s)
		}
	}
	if len(key.Short()) != 12 {
		t.Fatalf("Short() = %q, want 12 hex digits", key.Short())
	}
}

func TestSecretFrom(t *testing.T) {
	derived := SecretFrom("model-provider-secret")
	if bytes.Equal(derived, []byte("model-provider-secret")) || len(derived) != 32 {
		t.Fatal("the provider secret is derived from, never used as is")
	}
	if !bytes.Equal(derived, SecretFrom("model-provider-secret")) {
		t.Fatal("the derivation is deterministic, so replicas agree")
	}
	if bytes.Equal(derived, SecretFrom("another-provider-secret")) {
		t.Fatal("a different provider secret gives a different routing secret")
	}
}

func TestDefaultIsReplaceable(t *testing.T) {
	prev := Default()
	t.Cleanup(func() { SetDefault(prev) })
	k := NewKeyer([]byte("boot"))
	SetDefault(k)
	if Default() != k {
		t.Fatal("SetDefault did not install the keyer")
	}
	SetDefault(nil)
	if Default() != k {
		t.Fatal("SetDefault(nil) must keep the current keyer")
	}
}

func TestPromptDigest(t *testing.T) {
	digest := func(body string) string {
		d, ok := PromptDigest([]byte(body))
		if !ok {
			return ""
		}
		return string(d)
	}
	base := `{"model":"m","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"a"},{"role":"user","content":"two"}]}`
	if digest(base) == "" {
		t.Fatal("chat body has a last user message")
	}
	if digest(base) != digest(`{"messages":[{"role":"user","content":"zzz"},{"role":"user","content":"two"}],"model":"other","stream":true}`) {
		t.Fatal("only the last user message is hashed")
	}
	if digest(base) == digest(`{"messages":[{"role":"user","content":"one"},{"role":"user","content":"three"}]}`) {
		t.Fatal("a new user turn must digest differently")
	}
	if digest(`{"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"}]}`) !=
		digest(`{"messages":[{"role":"user","content":"x"}]}`) {
		t.Fatal("trailing assistant turns are skipped")
	}
	if digest(`{"input":"hello"}`) == "" || digest(`{"input":"hello"}`) == digest(`{"input":"hello!"}`) {
		t.Fatal("a Responses string input is its own prompt id")
	}
	if digest(`{"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call_output","output":"x"}]}`) == "" {
		t.Fatal("a Responses item list has a last user item")
	}
	for _, bad := range []string{``, `[]`, `{}`, `{"messages":[]}`, `{"messages":[{"role":"assistant"}]}`,
		`{"messages":"x"}`, `{"messages":[{"role":"user"`, `{"messages":[{"role":"user","content":"x"}]`, `not json`, `{"input":5}`} {
		if digest(bad) != "" {
			t.Errorf("PromptDigest(%q) found a prompt", bad)
		}
	}
	if digest(`{"text":"\"messages\":[{\"role\":\"user\"}]","messages":[{"role":"user","content":"real \"q\" \\"}]}`) == "" {
		t.Fatal("strings with escapes and decoys are skipped correctly")
	}
}

// Malformed input never panics.
func FuzzPromptDigest(f *testing.F) {
	f.Add([]byte(`{"messages":[{"role":"user","content":"x"}]}`))
	f.Add([]byte(`{"input":"x"}`))
	f.Add([]byte(`{"messages":[{"role":"user","content":"\`))
	f.Fuzz(func(t *testing.T, b []byte) { PromptDigest(b) })
}

func TestRepeatDetector(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	d := NewRepeatDetector(3, time.Minute)
	d.SetClock(func() time.Time { return now })
	k := NewKeyer([]byte("x"))
	a := RepeatKey(k.Endpoint(1, "s"), []byte("p1"))
	b := RepeatKey(k.Endpoint(1, "s"), []byte("p2"))
	if d.Seen(a) {
		t.Fatal("first sighting is not a repeat")
	}
	if !d.Seen(a) {
		t.Fatal("second sighting within the window is a repeat")
	}
	if d.Seen(b) {
		t.Fatal("another prompt in the same session is not a repeat")
	}
	if d.Seen(RepeatKey(k.Endpoint(2, "s"), []byte("p1"))) {
		t.Fatal("the same prompt in another org's session is not a repeat")
	}
	now = now.Add(59 * time.Second)
	if !d.Seen(a) {
		t.Fatal("59 s later is still a repeat")
	}
	now = now.Add(61 * time.Second)
	if d.Seen(a) {
		t.Fatal("more than 60 s after the last sighting is not a repeat")
	}
	// Capacity: a fourth key evicts the least recently seen.
	c := RepeatKey(k.Endpoint(1, "s"), []byte("p3"))
	d.Seen(c)
	if d.Len() != 3 {
		t.Fatalf("detector holds %d, want its capacity 3", d.Len())
	}
	if d.Seen(Key{}) {
		t.Fatal("the zero key is never tracked")
	}
}
