package localpassword

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHashVerifiesOnlyTheRightPassword(t *testing.T) {
	h, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected PHC prefix: %s", h)
	}
	ok, err := Verify(h, "correct horse battery")
	if err != nil || !ok {
		t.Fatalf("right password refused: %v %v", ok, err)
	}
	ok, err = Verify(h, "correct horse batterY")
	if err != nil || ok {
		t.Fatalf("wrong password accepted: %v %v", ok, err)
	}
}

func TestHashesAreSalted(t *testing.T) {
	a, _ := Hash("same password here")
	b, _ := Hash("same password here")
	if a == b {
		t.Fatal("two hashes of one password must differ")
	}
}

func TestMalformedAndHostileHashesAreRefused(t *testing.T) {
	good, _ := Hash("whatever password")
	parts := strings.Split(good, "$")
	for name, stored := range map[string]string{
		"empty":         "",
		"bcrypt":        "$2a$10$abcdefghijklmnopqrstuv",
		"argon2i":       strings.Replace(good, "argon2id", "argon2i", 1),
		"bad version":   strings.Replace(good, "v=19", "v=16", 1),
		"huge memory":   strings.Join([]string{"", "argon2id", "v=19", "m=4194304,t=2,p=1", parts[4], parts[5]}, "$"),
		"zero time":     strings.Join([]string{"", "argon2id", "v=19", "m=19456,t=0,p=1", parts[4], parts[5]}, "$"),
		"bad salt":      strings.Join([]string{"", "argon2id", "v=19", "m=19456,t=2,p=1", "!!", parts[5]}, "$"),
		"short key":     strings.Join([]string{"", "argon2id", "v=19", "m=19456,t=2,p=1", parts[4], "AAAA"}, "$"),
		"extra segment": good + "$x",
	} {
		if ok, err := Verify(stored, "whatever password"); ok || !errors.Is(err, ErrMalformedHash) {
			t.Errorf("%s: got %v %v, want ErrMalformedHash", name, ok, err)
		}
	}
}

func TestLocked(t *testing.T) {
	now := time.Now()
	future, past := now.Add(time.Minute), now.Add(-time.Minute)
	if (Credential{}).Locked(now) {
		t.Fatal("no lock means not locked")
	}
	if !(Credential{LockedUntil: &future}).Locked(now) {
		t.Fatal("a future lock is in force")
	}
	if (Credential{LockedUntil: &past}).Locked(now) {
		t.Fatal("an expired lock is not in force")
	}
}
