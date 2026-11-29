package emaillogin

import (
	"strings"
	"testing"
	"time"
)

func TestIssueAndMatch(t *testing.T) {
	h, err := NewHasher("secret")
	if err != nil {
		t.Fatal(err)
	}
	issued, err := h.Issue("ann@example.com", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c := issued.Challenge
	if len(issued.Code) != CodeDigits || strings.Trim(issued.Code, "0123456789") != "" {
		t.Fatalf("code %q is not %d digits", issued.Code, CodeDigits)
	}
	if strings.Contains(string(c.CodeHash), issued.Code) || len(c.CodeHash) != 32 || len(c.LinkHash) != 32 {
		t.Fatal("only keyed hashes may be stored")
	}
	if !h.Matches(c, Guess{Code: issued.Code}) || !h.Matches(c, Guess{LinkSecret: issued.LinkSecret}) {
		t.Fatal("the issued code and link must match")
	}
	wrong := "000000"
	if issued.Code == wrong {
		wrong = "111111"
	}
	if h.Matches(c, Guess{Code: wrong}) || h.Matches(c, Guess{LinkSecret: "nope"}) {
		t.Fatal("a wrong guess must not match")
	}
	if h.Matches(c, Guess{LinkSecret: issued.Code}) || h.Matches(c, Guess{Code: issued.LinkSecret}) {
		t.Fatal("the code and the link secret are not interchangeable")
	}
	other, _ := NewHasher("other")
	if other.Matches(c, Guess{Code: issued.Code}) {
		t.Fatal("hashes are keyed by the service secret")
	}
}

func TestUsable(t *testing.T) {
	h, _ := NewHasher("secret")
	issued, _ := h.Issue("a@b.co", time.Minute)
	c := issued.Challenge
	if !h.Usable(c, 5) {
		t.Fatal("a fresh challenge is usable")
	}
	c.Attempts = 5
	if h.Usable(c, 5) {
		t.Fatal("attempts spent")
	}
	c.Attempts = 0
	now := time.Now()
	c.ConsumedAt = &now
	if h.Usable(c, 5) {
		t.Fatal("consumed")
	}
	c.ConsumedAt = nil
	h.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if h.Usable(c, 5) {
		t.Fatal("expired")
	}
}

func TestGuessShape(t *testing.T) {
	if g := (Guess{Code: " 123-456 "}).Normalize(); g.Code != "123456" || !g.WellFormed() {
		t.Fatalf("typed separators are tolerated: %+v", g)
	}
	for _, bad := range []string{"", "12345", "1234567", "12a456"} {
		if (Guess{Code: bad}).Normalize().WellFormed() {
			t.Errorf("%q should be malformed", bad)
		}
	}
	if (Guess{LinkSecret: strings.Repeat("x", 200)}).WellFormed() {
		t.Error("oversized link secret should be malformed")
	}
	if first, second := DecoyID(), DecoyID(); NewHasherMust(t) == nil || first == "" || first == second {
		t.Error("decoy ids are random")
	}
}

func NewHasherMust(t *testing.T) *Hasher {
	t.Helper()
	h, err := NewHasher("x")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestCodesAreUniformEnough(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c, err := randomCode()
		if err != nil || len(c) != CodeDigits {
			t.Fatalf("bad code %q %v", c, err)
		}
		seen[c] = true
	}
	if len(seen) < 190 {
		t.Fatalf("codes repeat too often: %d distinct of 200", len(seen))
	}
}
