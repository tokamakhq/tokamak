package clientidentity

import "testing"

func TestJanAgentIsItsOwnLabelAndBareJanIsNot(t *testing.T) {
	for _, raw := range []string{"jan-agent", " Jan-Agent ", "JAN-AGENT"} {
		if got := Normalize(raw); got != "jan-agent" {
			t.Errorf("Normalize(%q) = %q, want jan-agent", raw, got)
		}
	}
	// Bare "jan" would also claim a future Jan Desktop label; the underscore
	// spelling has no known sender.
	for _, raw := range []string{"jan", "Jan", "jan-desktop", "jan_agent", "jan agent"} {
		if got := Normalize(raw); got != "unknown" {
			t.Errorf("Normalize(%q) = %q, want unknown", raw, got)
		}
	}
}

func TestEveryAliasNormalizesToAFixedPointLabel(t *testing.T) {
	aliases := Aliases()
	if len(aliases) == 0 {
		t.Fatal("empty alias table")
	}
	for alias, label := range aliases {
		if got := Normalize(alias); got != label {
			t.Errorf("Normalize(%q) = %q, want %q", alias, got, label)
		}
		if got := Normalize(label); got != label {
			t.Errorf("label %q is not an alias of itself (Normalize = %q)", label, got)
		}
	}
	aliases["mutated"] = "x"
	if Normalize("mutated") != "unknown" {
		t.Fatal("Aliases leaked the table")
	}
}

func TestRemovedClientsAreUnknown(t *testing.T) {
	for _, client := range []string{"cline", "cline-cli", "goose", "tokamak-goose", " CLINE ", "Goose"} {
		if got := Normalize(client); got != "unknown" {
			t.Errorf("Normalize(%q) = %q, want unknown", client, got)
		}
	}
}
