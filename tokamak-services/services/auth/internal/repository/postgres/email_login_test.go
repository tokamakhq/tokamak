package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/emaillogin"
)

func TestEmailLoginChallengeLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, err := emaillogin.NewHasher("secret")
	if err != nil {
		t.Fatal(err)
	}
	usable := func(c emaillogin.Challenge) bool { return h.Usable(c, 3) }
	issue := func(email string) emaillogin.Issued {
		t.Helper()
		in, err := h.Issue(email, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateEmailLoginChallenge(ctx, in.Challenge); err != nil {
			t.Fatal(err)
		}
		return in
	}
	redeem := func(id string, g emaillogin.Guess) error {
		_, err := store.RedeemEmailLoginChallenge(ctx, id, usable, func(c emaillogin.Challenge) bool { return h.Matches(c, g) })
		return err
	}

	// Wrong guesses are counted and spend the challenge.
	a := issue("ann@example.com")
	for i := 0; i < 3; i++ {
		if err := redeem(a.Challenge.ID, emaillogin.Guess{Code: "x"}); !errors.Is(err, emaillogin.ErrInvalidCode) {
			t.Fatalf("wrong guess %d: %v", i, err)
		}
	}
	if err := redeem(a.Challenge.ID, emaillogin.Guess{Code: a.Code}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("spent challenge must refuse the right code: %v", err)
	}

	// A newer request supersedes the older live one (case-insensitively).
	b := issue("ann@example.com")
	c := issue("ANN@example.com")
	if err := redeem(b.Challenge.ID, emaillogin.Guess{Code: b.Code}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("superseded challenge: %v", err)
	}

	// The right link consumes it exactly once, even under concurrency.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if redeem(c.Challenge.ID, emaillogin.Guess{LinkSecret: c.LinkSecret}) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("a challenge must be redeemed exactly once, got %d", wins)
	}

	if err := redeem("unknown", emaillogin.Guess{Code: "123456"}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("unknown id: %v", err)
	}

	// Long-expired rows are pruned on the next request.
	if _, err := store.db.ExecContext(ctx, `UPDATE email_login_challenges SET expires_at = now() - interval '2 days' WHERE id = $1`, a.Challenge.ID); err != nil {
		t.Fatal(err)
	}
	issue("someone@example.com")
	var n int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM email_login_challenges WHERE id = $1`, a.Challenge.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired row should be pruned: n=%d err=%v", n, err)
	}
}
