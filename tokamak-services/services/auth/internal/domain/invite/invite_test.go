package invite

import (
	"errors"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	t.Run("lowercases and trims", func(t *testing.T) {
		got, err := NormalizeEmail("  USER@EXAMPLE.COM  ")
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		if got != "user@example.com" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("rejects malformed", func(t *testing.T) {
		if _, err := NormalizeEmail("not-an-email"); !errors.Is(err, ErrInvalidEmail) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("rejects empty", func(t *testing.T) {
		if _, err := NormalizeEmail("  "); !errors.Is(err, ErrInvalidEmail) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestCreateRequestInputValidate(t *testing.T) {
	in := CreateRequestInput{Email: " NEW@corp.test ", Notes: "  please  "}
	if err := in.Validate(); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if in.Email != "new@corp.test" {
		t.Fatalf("email: %q", in.Email)
	}
	if in.Notes != "please" {
		t.Fatalf("notes: %q", in.Notes)
	}
}

func TestStatusIsValid(t *testing.T) {
	for _, s := range []Status{StatusPending, StatusApproved, StatusRejected, StatusUsed} {
		if !s.IsValid() {
			t.Fatalf("%q must be valid", s)
		}
	}
	if Status("nope").IsValid() {
		t.Fatal("unknown status must be invalid")
	}
}
