package mcpgrant

import (
	"errors"
	"slices"
	"testing"
)

func TestNormalizeIdentityDomains(t *testing.T) {
	got, err := NormalizeIdentityDomains([]string{" @Corp.TEST ", "example.com"})
	if err != nil || !slices.Equal(got, []string{"corp.test", "example.com"}) {
		t.Fatalf("normalize: %v %v", got, err)
	}
	if got, err := NormalizeIdentityDomains(nil); err != nil || len(got) != 0 {
		t.Fatalf("empty clears: %v %v", got, err)
	}
	for _, bad := range [][]string{
		{"example.com"}, {"example.com", "EXAMPLE.com"}, {"example.com", "localhost"}, {"example.com", "x@corp.test"}, {"example.com", "-bad.ai"},
		{"example.com", "*.corp.test"}, {"example.com", ""},
		{"a.ai", "b.ai", "c.ai", "d.ai", "e.ai", "f.ai", "g.ai", "h.ai", "i.ai", "j.ai", "k.ai"},
	} {
		if _, err := NormalizeIdentityDomains(bad); !errors.Is(err, ErrIdentityDomains) {
			t.Fatalf("%v accepted", bad)
		}
	}
}

func TestIdentityCandidates(t *testing.T) {
	domains := []string{"example.com", "corp.test", "acme.vn"}
	if got := IdentityCandidates("casey@corp.test", domains); !slices.Equal(got, []string{"casey@corp.test", "casey@example.com", "casey@acme.vn"}) {
		t.Fatalf("candidates: %v", got)
	}
	for _, email := range []string{"casey@gmail.com", "casey", "@corp.test"} {
		if got := IdentityCandidates(email, domains); !slices.Equal(got, []string{email}) {
			t.Fatalf("%q widened to %v", email, got)
		}
	}
	if got := IdentityCandidates("casey@corp.test", nil); !slices.Equal(got, []string{"casey@corp.test"}) {
		t.Fatalf("no domains widened to %v", got)
	}
}
