package billing

import (
	"strings"
	"testing"
)

const (
	secretA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secretB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testBinding() DepositBinding {
	return DepositBinding{
		DepositID:    "11111111-2222-3333-4444-555555555555",
		SubjectID:    "org_00000000000000ab",
		GrossMinor:   2638,
		QuoteVersion: "launch-usd-v1",
	}
}

// TestBindingTagIsDeterministic is the property the Stripe idempotency key
// depends on, not merely a convenience.
//
// The tag travels in the session-create request BODY, and a Stripe idempotency
// key is bound to the body — so a re-drive of a crashed create must produce a
// byte-identical tag or Stripe rejects the call outright, which is the exact
// recovery path the persisted key exists to enable.
func TestBindingTagIsDeterministic(t *testing.T) {
	b, err := NewDepositBinder([]string{secretA})
	if err != nil {
		t.Fatal(err)
	}
	first := b.Sign(testBinding())
	if first == "" {
		t.Fatal("an enabled binder must produce a tag")
	}
	for i := 0; i < 5; i++ {
		if again := b.Sign(testBinding()); again != first {
			t.Fatalf("tag %d = %q, want %q: a non-deterministic tag breaks every re-drive",
				i, again, first)
		}
	}
	// A second binder built from the same secret agrees, so the tag survives a
	// process restart and a rolling deploy.
	other, err := NewDepositBinder([]string{secretA})
	if err != nil {
		t.Fatal(err)
	}
	if other.Sign(testBinding()) != first {
		t.Error("two binders with the same secret must agree")
	}
}

// TestBindingCoversEveryFieldOfTheTuple is the guard against a tag that
// authenticates less than it appears to.
//
// A tag over the deposit id alone would authenticate any amount charged against
// that deposit, and a tag that ignored the schedule would authenticate a
// re-quote. Each field is changed one at a time, so a field dropped from
// [DepositBinding.Message] fails here rather than in production.
func TestBindingCoversEveryFieldOfTheTuple(t *testing.T) {
	b, err := NewDepositBinder([]string{secretA})
	if err != nil {
		t.Fatal(err)
	}
	base := testBinding()
	tag := b.Sign(base)

	mutations := map[string]DepositBinding{}
	m := base
	m.DepositID = "99999999-2222-3333-4444-555555555555"
	mutations["deposit id"] = m
	m = base
	m.SubjectID = "org_00000000000000ff"
	mutations["subject id"] = m
	m = base
	m.GrossMinor = base.GrossMinor + 1
	mutations["gross"] = m
	m = base
	m.QuoteVersion = "launch-usd-v2"
	mutations["quote version"] = m

	for name, mutated := range mutations {
		if b.Verify(mutated, tag) {
			t.Errorf("the tag verified against a binding with a different %s", name)
		}
		if b.Sign(mutated) == tag {
			t.Errorf("changing the %s did not change the tag", name)
		}
	}
	if !b.Verify(base, tag) {
		t.Error("the tag must verify against the tuple it was minted for")
	}
}

// TestBindingMessageIsUnambiguous pins the length-prefixed encoding.
//
// A delimiter-joined message lets two different field splits produce one string,
// which for a MAC means one tag authenticating two different tuples. The pair
// below is exactly that collision: moving a character across a boundary.
func TestBindingMessageIsUnambiguous(t *testing.T) {
	left := DepositBinding{DepositID: "ab", SubjectID: "c", GrossMinor: 1, QuoteVersion: "s"}
	right := DepositBinding{DepositID: "a", SubjectID: "bc", GrossMinor: 1, QuoteVersion: "s"}
	if left.Message() == right.Message() {
		t.Fatalf("two distinct tuples encode identically: %q", left.Message())
	}
	// And the version is part of the message, so a future change to the tuple
	// cannot silently reinterpret old tags.
	if !strings.Contains(left.Message(), DepositBindingVersion) {
		t.Error("the message must carry the binding version")
	}
}

// TestBindingRotationVerifiesUnderEverySecret pins the two-step rotation.
//
// A fleet cannot swap a secret atomically. The first entry mints and every entry
// verifies, so the sequence is: append the new secret, deploy; promote it to
// first, deploy; drop the old one, deploy. Tags minted at any point in that
// sequence verify throughout.
func TestBindingRotationVerifiesUnderEverySecret(t *testing.T) {
	old, err := NewDepositBinder([]string{secretA})
	if err != nil {
		t.Fatal(err)
	}
	rotating, err := NewDepositBinder([]string{secretB, secretA})
	if err != nil {
		t.Fatal(err)
	}
	oldTag := old.Sign(testBinding())
	newTag := rotating.Sign(testBinding())
	if oldTag == newTag {
		t.Fatal("a rotation must actually change the minting key")
	}
	if !rotating.Verify(testBinding(), oldTag) {
		t.Error("a mid-rotation binder must still verify tags minted under the old secret")
	}
	if !rotating.Verify(testBinding(), newTag) {
		t.Error("a mid-rotation binder must verify its own tags")
	}
	if old.Verify(testBinding(), newTag) {
		t.Error("the old binder must not verify a tag it could not have minted")
	}
}

// TestBindingFailsClosed pins every refusal.
//
// The empty-tag case is the one that matters most: an object carrying no tag is
// exactly what a foreign product's object looks like, and "absent" must not read
// as "not required" the way an absent provider id legitimately does elsewhere in
// the verification.
func TestBindingFailsClosed(t *testing.T) {
	disabled, err := NewDepositBinder(nil)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled() {
		t.Fatal("a binder with no secrets must report itself disabled")
	}
	if disabled.Sign(testBinding()) != "" {
		t.Error("a disabled binder must not mint a tag")
	}
	if disabled.Verify(testBinding(), "anything") {
		t.Error("a disabled binder must verify nothing")
	}

	b, err := NewDepositBinder([]string{secretA})
	if err != nil {
		t.Fatal(err)
	}
	for _, presented := range []string{
		"",                       // absent
		"zzzz",                   // not hex
		"aabbcc",                 // hex, wrong length
		strings.Repeat("a", 64),  // right length, wrong value
		strings.Repeat("a", 128), // too long
	} {
		if b.Verify(testBinding(), presented) {
			t.Errorf("a tag of %q must not verify", presented)
		}
	}

	// A secret too short to rely on is a construction error, not a warning: a
	// deployment configured with one looks protected and is not.
	if _, err := NewDepositBinder([]string{"short"}); err == nil {
		t.Error("a short binding secret must be refused")
	}
	// Blank entries are dropped rather than treated as secrets — a trailing comma
	// is what a half-finished templating rotation leaves behind.
	dropped, err := NewDepositBinder([]string{"", "   "})
	if err != nil {
		t.Fatal(err)
	}
	if dropped.Enabled() {
		t.Error("blank entries must not enable a binder")
	}
}

// TestBindingOfReadsTheDepositRow pins that the mint site and the verify site
// derive the tuple from the same place — the immutable columns of the deposit,
// never from a payload.
func TestBindingOfReadsTheDepositRow(t *testing.T) {
	d := Deposit{
		DepositID: "dep-1",
		SubjectID: "org_00000000000000ab",
		Quote:     FeeQuote{GrossMinor: 2638, ScheduleID: "launch-usd-v1"},
	}
	got := BindingOf(d)
	want := DepositBinding{
		DepositID: "dep-1", SubjectID: "org_00000000000000ab",
		GrossMinor: 2638, QuoteVersion: "launch-usd-v1",
	}
	if got != want {
		t.Errorf("BindingOf = %+v, want %+v", got, want)
	}
}
