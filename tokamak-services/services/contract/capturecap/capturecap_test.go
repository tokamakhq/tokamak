package capturecap

import "testing"

func TestParse(t *testing.T) {
	for raw, want := range map[string]Cap{"": Inherit, "inherit": Inherit, " OFF ": Off, "metadata_only": MetadataOnly} {
		got, ok := Parse(raw)
		if !ok || got != want {
			t.Fatalf("Parse(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"full", "metadata", "none", "0"} {
		if _, ok := Parse(raw); ok {
			t.Fatalf("Parse(%q) accepted an unknown cap", raw)
		}
	}
}

func TestOrInherit(t *testing.T) {
	if Cap("").OrInherit() != Inherit || Off.OrInherit() != Off {
		t.Fatal("the zero value stores as inherit and nothing else changes")
	}
	if Cap("").Stored() != "inherit" || MetadataOnly.Stored() != "metadata_only" {
		t.Fatal("Stored is OrInherit as text")
	}
}

func TestClaimRoundTrip(t *testing.T) {
	if Inherit.Claim() != "" {
		t.Fatal("inherit is never minted")
	}
	for _, c := range []Cap{Inherit, MetadataOnly, Off} {
		if got := FromClaim(c.Claim()); got != c {
			t.Fatalf("FromClaim(%q.Claim()) = %q", c, got)
		}
	}
	if FromClaim("full") != Off {
		t.Fatal("an unknown claim value must fail closed to off")
	}
}
