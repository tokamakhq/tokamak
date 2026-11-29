package agentattr

import (
	"errors"
	"strings"
	"testing"
)

func TestParseTypeAcceptsCatalogAndUnassigned(t *testing.T) {
	for raw, want := range map[string]Type{"": "", " Claude_Code ": TypeClaudeCode, "codex": TypeCodex, "OPENCODE": TypeOpenCode, "custom": TypeCustom} {
		got, ok := ParseType(raw)
		if !ok || got != want {
			t.Fatalf("ParseType(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"cursor", "claude code", "custom:abc", "none"} {
		if _, ok := ParseType(raw); ok {
			t.Fatalf("ParseType(%q) accepted a value outside the catalog", raw)
		}
	}
}

func TestNormalizeBuiltinRefusesLabel(t *testing.T) {
	typ, label, id, err := Normalize("codex", "")
	if err != nil || typ != TypeCodex || label != "" || id != "codex" {
		t.Fatalf("Normalize(codex) = (%q, %q, %q, %v)", typ, label, id, err)
	}
	if _, _, _, err := Normalize("codex", "Codex"); !errors.Is(err, ErrLabelNotAllowed) {
		t.Fatalf("a label on a built-in type must be refused, got %v", err)
	}
	if _, _, _, err := Normalize("", "stray"); !errors.Is(err, ErrLabelNotAllowed) {
		t.Fatalf("a label with no type must be refused, got %v", err)
	}
}

func TestNormalizeCustomFoldsWhitespaceAndKeepsCase(t *testing.T) {
	_, label, id, err := Normalize("custom", "  Support \t assistant  ")
	if err != nil {
		t.Fatal(err)
	}
	if label != "Support assistant" {
		t.Fatalf("label = %q, want whitespace-folded original casing", label)
	}
	if !ValidIdentity(id) || !strings.HasPrefix(id, "custom:") {
		t.Fatalf("identity %q is not a custom identity", id)
	}
}

func TestIdentityGroupsEquivalentSpellingsAndSeparatesBuiltins(t *testing.T) {
	a := Identity(TypeCustom, "Support Assistant")
	b := Identity(TypeCustom, "support   assistant")
	c := Identity(TypeCustom, "ｓupport assistant") // fullwidth s folds under NFKC
	if a != b || a != c {
		t.Fatalf("equivalent spellings must share one identity: %q %q %q", a, b, c)
	}
	if Identity(TypeCustom, "Codex") == Identity(TypeCodex, "") {
		t.Fatal("a custom agent named Codex must stay distinct from the built-in type")
	}
	if Identity(TypeCustom, "Research bot") == a {
		t.Fatal("different names must not collide")
	}
	if Identity("", "") != "" {
		t.Fatal("unassigned has no identity")
	}
}

func TestNormalizeLabelBounds(t *testing.T) {
	if _, err := NormalizeLabel(""); !errors.Is(err, ErrLabelRequired) {
		t.Fatalf("empty label: %v", err)
	}
	if _, err := NormalizeLabel(strings.Repeat("a", MaxLabelRunes+1)); !errors.Is(err, ErrLabelInvalid) {
		t.Fatalf("over-long label: %v", err)
	}
	if _, err := NormalizeLabel("bad\x00name"); !errors.Is(err, ErrLabelInvalid) {
		t.Fatalf("control character: %v", err)
	}
	if got, err := NormalizeLabel(strings.Repeat("é", MaxLabelRunes)); err != nil || len([]rune(got)) != MaxLabelRunes {
		t.Fatalf("rune-counted bound: %q %v", got, err)
	}
}

func TestValidIdentityShape(t *testing.T) {
	for _, ok := range []string{"claude_code", "codex", "opencode", "custom:0123456789abcdef"} {
		if !ValidIdentity(ok) {
			t.Fatalf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "none", "custom", "custom:", "custom:XYZ", "custom:0123456789abcdef0", "claude_code; drop"} {
		if ValidIdentity(bad) {
			t.Fatalf("%q should be invalid", bad)
		}
	}
	if TypeOfIdentity("custom:0123456789abcdef") != TypeCustom || TypeOfIdentity("codex") != TypeCodex || TypeOfIdentity("nope") != "" {
		t.Fatal("TypeOfIdentity mapping")
	}
	if DisplayName(TypeClaudeCode, "") != "Claude Code" || DisplayName(TypeCustom, "X") != "X" {
		t.Fatal("DisplayName mapping")
	}
}
