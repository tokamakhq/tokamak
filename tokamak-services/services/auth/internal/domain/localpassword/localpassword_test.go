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

func TestParseHashAcceptsOnlyCanonicalPHC(t *testing.T) {
	h, err := Hash("a password value")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := ParseHash(h); err != nil || p.Memory != argonMemoryKiB || p.Iterations != argonTime || len(p.Key) != argonKeyLen {
		t.Fatalf("a hash this package made parses: %+v %v", p, err)
	}
	parts := strings.Split(h, "$")
	for name, bad := range map[string]string{
		"prefix only":       "$argon2id$",
		"prefix and junk":   "$argon2id$garbage",
		"missing key":       strings.Join(parts[:5], "$"),
		"trailing space":    h + " ",
		"trailing field":    h + "$extra",
		"bad version":       strings.Replace(h, "v=19", "v=16", 1),
		"version suffix":    strings.Replace(h, "v=19", "v=19z", 1),
		"zero memory":       strings.Replace(h, "m=19456", "m=0", 1),
		"huge memory":       strings.Replace(h, "m=19456", "m=99999999", 1),
		"params suffix":     strings.Replace(h, "p=1", "p=1,x=2", 1),
		"bad salt":          strings.Join([]string{"", "argon2id", parts[2], parts[3], "!!", parts[5]}, "$"),
		"short key":         strings.Join([]string{"", "argon2id", parts[2], parts[3], parts[4], "AAAA"}, "$"),
		"padded base64 key": h + "=",
	} {
		if _, err := ParseHash(bad); !errors.Is(err, ErrMalformedHash) {
			t.Errorf("%s: %q must be refused, got %v", name, bad, err)
		}
		if ok, err := Verify(bad, "a password value"); ok || !errors.Is(err, ErrMalformedHash) {
			t.Errorf("%s: Verify must refuse it too: %v %v", name, ok, err)
		}
	}
}

func TestDummyHashIsComputedLazily(t *testing.T) {
	// Importing the package did not compute it (tests in this package that
	// ran earlier may have, so only the contract after first use is checked
	// when it is already set).
	before := dummyHash
	BurnTime("anything")
	if dummyHash == "" {
		t.Fatal("the dummy hash exists after first use")
	}
	if before != "" && before != dummyHash {
		t.Fatal("the dummy hash is computed once")
	}
	if _, err := ParseHash(dummyHash); err != nil {
		t.Fatalf("the dummy hash is a valid PHC string: %v", err)
	}
}

func TestParseHashBoundsTheEncodedInput(t *testing.T) {
	h, err := Hash("a password value")
	if err != nil {
		t.Fatal(err)
	}
	salt := func(n int) []byte { return []byte(strings.Repeat("s", n)) }
	key := []byte(strings.Repeat("k", 32))
	for name, tc := range map[string]struct {
		stored string
		ok     bool
	}{
		"largest salt and key": {encode(argonMemoryKiB, argonTime, argonThreads, salt(maxSaltLen), []byte(strings.Repeat("k", maxKeyLen))), true},
		"salt too long":        {encode(argonMemoryKiB, argonTime, argonThreads, salt(maxSaltLen+1), key), false},
		"salt too short":       {encode(argonMemoryKiB, argonTime, argonThreads, salt(minSaltLen-1), key), false},
		"key too long":         {encode(argonMemoryKiB, argonTime, argonThreads, salt(16), []byte(strings.Repeat("k", maxKeyLen+1))), false},
		"over 512 bytes":       {h + strings.Repeat("A", maxEncodedHash), false},
		"huge canonical salt":  {encode(argonMemoryKiB, argonTime, argonThreads, salt(10000), key), false},
		"real hash":            {h, true},
	} {
		_, err := ParseHash(tc.stored)
		if tc.ok != (err == nil) {
			t.Errorf("%s: ok=%v err=%v", name, tc.ok, err)
		}
		if !tc.ok && !errors.Is(err, ErrMalformedHash) {
			t.Errorf("%s: want ErrMalformedHash, got %v", name, err)
		}
	}
	if len(encode(argonMemoryKiB, maxTime, maxThreads, salt(maxSaltLen), []byte(strings.Repeat("k", maxKeyLen)))) > maxEncodedHash {
		t.Fatal("the largest valid hash must fit the encoded bound")
	}
}
