package deposits_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"tokamak/billing/internal/domain/billing"
)

// EnsureProviderCustomer's error paths.
//
// The review asked whether this call can discard a database error: a Scan whose
// error is dropped, an advisory-lock Exec that silently did nothing, a commit
// whose failure is ignored. It cannot — every Scan, the lock Exec, the re-read
// and BOTH commits are checked, and the only discarded error in the function is
// the deferred `tx.Rollback`, which is correct (a rollback after a successful
// commit is a no-op that returns an error nobody can act on).
//
// Reading the code proves that today. These tests are what keep it true, because
// the failure modes are exactly the ones a refactor reintroduces silently:
//
//   - calling Stripe with an unusable transaction. The provider call happens
//     INSIDE the advisory lock, so a lock that was never taken means concurrent
//     first deposits both create a customer — the donor's duplicate-customer
//     race. A test cannot make Postgres fail the lock, but it CAN prove the
//     provider is not reached on any path that failed before it.
//   - returning success after a failed binding commit. The caller then hands a
//     customer id to Checkout that no wallet claims, and the next deposit for
//     that wallet creates a second customer.

// TestEnsureStripeCustomerNeverCallsTheProviderWithoutAWallet pins the first
// one. An unknown billing subject must refuse BEFORE the provider is contacted:
// a customer created for a wallet that does not exist is an orphan at Stripe
// that nothing will ever bind or clean up.
func TestEnsureStripeCustomerNeverCallsTheProviderWithoutAWallet(t *testing.T) {
	h := newHarness(t)
	calls := 0
	id, created, err := h.store.EnsureProviderCustomer(context.Background(), "org_00000000deadbeef", billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) {
			calls++
			return "cus_should_not_exist", nil
		}))
	if err == nil {
		t.Fatal("an unknown billing subject must be refused")
	}
	if calls != 0 {
		t.Errorf("the provider was called %d times for a wallet that does not exist", calls)
	}
	if id != "" || created {
		t.Errorf("a refused binding returned (%q, %v)", id, created)
	}
}

// TestEnsureStripeCustomerSurfacesAProviderFailure pins that a failed create is
// neither swallowed nor half-committed.
//
// "Half-committed" is the dangerous half: if the transaction committed anyway,
// the wallet would be bound to nothing while the advisory lock was released, and
// the next call would see no customer and create a second one.
func TestEnsureStripeCustomerSurfacesAProviderFailure(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBA01)
	boom := errors.New("stripe is down")

	if _, _, err := h.store.EnsureProviderCustomer(context.Background(), subject, billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) { return "", boom })); !errors.Is(err, boom) {
		t.Fatalf("the provider's error must reach the caller unchanged, got %v", err)
	}
	if w := h.wallet(t, subject); w.StripeCustomerID != "" {
		t.Errorf("the wallet was bound to %q despite a failed create", w.StripeCustomerID)
	}

	// An empty id from a "successful" create is also a refusal, and it must not
	// bind: an empty customer id would pass the NOT NULL column and then be sent
	// to Checkout as a blank customer.
	if _, _, err := h.store.EnsureProviderCustomer(context.Background(), subject, billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) { return "   ", nil })); err == nil {
		t.Error("an empty customer id must be refused")
	}
	if w := h.wallet(t, subject); w.StripeCustomerID != "" {
		t.Errorf("the wallet was bound to %q from an empty create", w.StripeCustomerID)
	}

	// And a real create afterwards still works, so the failures above did not
	// leave the wallet or the lock in a state that blocks recovery.
	id, created, err := h.store.EnsureProviderCustomer(context.Background(), subject, billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) { return "cus_recovered", nil }))
	if err != nil {
		t.Fatalf("binding after two failures: %v", err)
	}
	if !created || id != "cus_recovered" {
		t.Errorf("got (%q, %v), want (cus_recovered, true)", id, created)
	}
	if w := h.wallet(t, subject); w.StripeCustomerID != "cus_recovered" {
		t.Errorf("wallet customer = %q, want cus_recovered", w.StripeCustomerID)
	}
}

// TestEnsureStripeCustomerDoesNotRecreateABoundCustomer pins the fast path and
// the bind-once rule together.
//
// The second call must not reach the provider at all — that is what makes the
// deterministic idempotency key a second line of defence rather than the only
// one — and a caller that tries to bind a DIFFERENT customer must be refused
// rather than quietly ignored.
func TestEnsureStripeCustomerDoesNotRecreateABoundCustomer(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBA02)
	ctx := context.Background()

	if _, created, err := h.store.EnsureProviderCustomer(ctx, subject, billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) { return "cus_first", nil })); err != nil || !created {
		t.Fatalf("first binding: created=%v err=%v", created, err)
	}

	calls := 0
	id, created, err := h.store.EnsureProviderCustomer(ctx, subject, billing.ProviderStripe,
		bindWith(func(context.Context) (string, error) {
			calls++
			return "cus_second", nil
		}))
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if calls != 0 {
		t.Errorf("the provider was called %d times for an already-bound wallet", calls)
	}
	if id != "cus_first" || created {
		t.Errorf("got (%q, %v), want (cus_first, false)", id, created)
	}

	// The database refuses a rebind independently, so the Go path is not the only
	// thing protecting a customer that may already hold a payment method.
	if _, derr := h.pool(t).Exec(ctx,
		`UPDATE wallets SET stripe_customer_id = 'cus_other' WHERE org_public_id = $1`,
		subject); derr == nil {
		t.Error("the wallet trigger must refuse a customer rebind")
	}
}

// TestEnsureStripeCustomerRefusesAMissingCreateFunction pins the last guard. A
// nil closure would otherwise panic inside the advisory lock, which is the one
// place a panic is expensive: the transaction unwinds and every other
// customer-creation attempt for that wallet waits for it.
func TestEnsureStripeCustomerRefusesAMissingCreateFunction(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBA03)
	if _, _, err := h.store.EnsureProviderCustomer(context.Background(), subject, billing.ProviderStripe, billing.CustomerBinding{}); err == nil {
		t.Fatal("a nil create function must be refused")
	}
}

// bindWith is a Stripe-shaped customer binding around a create closure: a
// documented 24h window (so a retry is a replay and never parks) and a persisted
// request body the tests do not inspect.
func bindWith(create func(context.Context) (string, error)) billing.CustomerBinding {
	return billing.CustomerBinding{
		Create:         func(ctx context.Context, _ []byte) (string, error) { return create(ctx) },
		Request:        []byte(`{"test":true}`),
		IdempotencyKey: "wallet:test:customer:v1",
		Policy:         billing.IdempotencyPolicy{MaxKeyLen: 255, RetentionWindow: 24 * time.Hour},
	}
}
