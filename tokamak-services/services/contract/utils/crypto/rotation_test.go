package crypto

import "testing"

func TestRotationAndRollback(t *testing.T) {
	old, next := "old-test-key", "new-test-key"
	legacy, err := EncryptString(old, "fixture-provider-key")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := Reencrypt(next, old, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptWithPrevious(old, "", rotated); err == nil {
		t.Fatal("old key unexpectedly decrypted new record")
	}
	if got, err := DecryptWithPrevious(old, next, rotated); err != nil || got != "fixture-provider-key" {
		t.Fatal("rollback keyring lost readability")
	}
	rolledBack, err := Reencrypt(old, next, rotated)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecryptWithPrevious(old, "", rolledBack); err != nil || got != "fixture-provider-key" {
		t.Fatal("rollback verification failed")
	}
	if _, err := Reencrypt(next, old, rotated+"corrupt"); err == nil {
		t.Fatal("corrupt record accepted")
	}
}
