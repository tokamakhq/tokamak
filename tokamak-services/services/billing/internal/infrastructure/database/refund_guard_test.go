package database

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"tokamak/billing/internal/domain/billing"
)

// B4b's schema guards, tested where no code path can bypass them.
//
// Same argument dispute_guard_test.go makes: an invariant the Go code happens to
// respect and the schema does not enforce is one a repair script at 3am will
// break. Every rule below has a Go implementation too; these tests prove the SQL
// half is real — and two of them are regression tests for rules the schema got
// backwards.

// seedRefundableDeposit builds the minimum a refund order can point at: a
// subject, a wallet, a credited deposit with a charge, and the purchased lot.
func seedRefundableDeposit(t *testing.T, db *sql.DB, quoted, subject, walletID, depositID, lotID string) {
	t.Helper()
	seedSubjects(t, db, quoted, subject)
	mustExec(t, db, fmt.Sprintf(
		`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`,
		quoted, walletID, subject))
	// The LOT first: `deposits.grant_id` has an FK onto it, so the other order
	// fails on the deposit insert rather than on anything under test.
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining, spend_priority)
VALUES ('%s','%s','%s','purchased','%s',100,100,100)`,
		quoted, lotID, walletID, subject, depositID))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode,
   credited_principal, credited_at, grant_id, stripe_charge_id)
VALUES ('%s','%s','%s','SUCCEEDED','launch-usd-v1','USD',10000,550,0,10550,100,false,
        100, now(), '%s', 'ch_b4b_guard')`,
		quoted, depositID, walletID, subject, lotID))
}

// insertRefundOrder writes a PENDING order — the state every refund starts from
// and, until the schema, the state one of them could not leave.
func insertRefundOrder(t *testing.T, db *sql.DB, quoted, orderID, depositID, walletID, subject, lotID string) {
	t.Helper()
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.refund_orders
  (refund_order_id, deposit_id, wallet_id, org_public_id, grant_id, state,
   amount, amount_minor, currency, provider_idempotency_key, provider_request,
   actor, reason)
VALUES ('%s','%s','%s','%s','%s','PENDING',
        100,10000,'USD','refund:%s:v1','{"AmountMinor":10000}',
        'oncall@tokamak','schema guard test')`,
		quoted, orderID, depositID, walletID, subject, lotID, orderID))
}

// TestPendingRefundOrderMayFail is the regression test for the CHECK that made
// cancelling a reservation impossible.
//
// the schema wrote the requested stamp as a biconditional —
// `(state = 'PENDING') = (requested_at IS NULL)` — whose second half claims every
// non-PENDING order carries a `requested_at`. An order cancelled before the
// provider was ever contacted has none, so `CancelRefundReservation` violated the
// CHECK, its whole transaction rolled back, and the reservation it exists to
// release stayed on the customer's credit.
func TestPendingRefundOrderMayFail(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4b00001"
		walletID = "b4b00001-0000-0000-0000-000000000001"
		deposit  = "b4b00001-0000-0000-0000-0000000000d1"
		lot      = "b4b00001-0000-0000-0000-0000000000a1"
		order    = "b4b00001-0000-0000-0000-0000000000f1"
	)
	seedRefundableDeposit(t, db, quoted, subject, walletID, deposit, lot)
	insertRefundOrder(t, db, quoted, order, deposit, walletID, subject, lot)

	if _, err := db.Exec(fmt.Sprintf(`
UPDATE %s.refund_orders
SET state = 'FAILED', failed_at = now(), failure_reason = 'cancelled before the provider was asked'
WHERE refund_order_id = '%s'`, quoted, order)); err != nil {
		t.Fatalf("PENDING -> FAILED with no requested_at must commit: %v", err)
	}

	// And the shape that is still forbidden: a PENDING order that claims it asked.
	insertRefundOrder(t, db, quoted, "b4b00001-0000-0000-0000-0000000000f2", deposit, walletID, subject, lot)
	if _, err := db.Exec(fmt.Sprintf(`
UPDATE %s.refund_orders SET requested_at = now()
WHERE refund_order_id = 'b4b00001-0000-0000-0000-0000000000f2'`, quoted)); err == nil {
		t.Fatal("a PENDING order carrying a requested_at must be refused")
	}
}

// TestRefundOrderCannotSkipTheProviderRequest pins the edge a RANK comparison let
// through.
//
// the schema called a transition legal when the new state's rank was strictly
// greater. PENDING (0) → SUCCEEDED (2) satisfies that, so the guard permitted a
// row to claim a settled refund for a request the provider never received — and
// with it a `refund_debit` for money that never left. The application cannot
// produce that write, which is exactly the argument for putting the rule where a
// hand-written UPDATE during an incident also meets it.
func TestRefundOrderCannotSkipTheProviderRequest(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4b00002"
		walletID = "b4b00002-0000-0000-0000-000000000001"
		deposit  = "b4b00002-0000-0000-0000-0000000000d1"
		lot      = "b4b00002-0000-0000-0000-0000000000a1"
		order    = "b4b00002-0000-0000-0000-0000000000f1"
		effect   = "b4b00002-0000-0000-0000-0000000000e1"
	)
	seedRefundableDeposit(t, db, quoted, subject, walletID, deposit, lot)
	insertRefundOrder(t, db, quoted, order, deposit, walletID, subject, lot)
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.ledger_effects
  (effect_id, wallet_id, org_public_id, effect_type, source_id, amount, currency)
VALUES ('%s','%s','%s','refund_debit','%s',-100,'USD')`,
		quoted, effect, walletID, subject, order))

	// Everything the OTHER constraints want is supplied, so the only rule left to
	// refuse this is the transition guard.
	_, err := db.Exec(fmt.Sprintf(`
UPDATE %s.refund_orders SET
  state = 'SUCCEEDED', requested_at = now(), settled_at = now(),
  effect_id = '%s', provider_refund_id = 're_b4b_guard_1',
  provider_refund_status = 'succeeded'
WHERE refund_order_id = '%s'`, quoted, effect, order))
	if err == nil {
		t.Fatal("PENDING -> SUCCEEDED must be refused: it claims a refund the provider never received")
	}
	if !strings.Contains(err.Error(), "not a legal transition") {
		t.Fatalf("the refusal should name the transition rule, got %v", err)
	}
}

// TestSucceededRefundOrderNamesASucceededProviderStatus pins the CHECK that ties
// our terminal to the provider's word.
//
// A refund can be created `pending` — an ACH return, a bank that takes days — and
// only a `succeeded` one has moved money. A SUCCEEDED order over a `pending`
// refund writes a `refund_debit` for money still in flight, and if that refund
// then fails the customer keeps the credit AND the money.
func TestSucceededRefundOrderNamesASucceededProviderStatus(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4b00003"
		walletID = "b4b00003-0000-0000-0000-000000000001"
		deposit  = "b4b00003-0000-0000-0000-0000000000d1"
		lot      = "b4b00003-0000-0000-0000-0000000000a1"
		order    = "b4b00003-0000-0000-0000-0000000000f1"
		effect   = "b4b00003-0000-0000-0000-0000000000e1"
	)
	seedRefundableDeposit(t, db, quoted, subject, walletID, deposit, lot)
	insertRefundOrder(t, db, quoted, order, deposit, walletID, subject, lot)
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.ledger_effects
  (effect_id, wallet_id, org_public_id, effect_type, source_id, amount, currency)
VALUES ('%s','%s','%s','refund_debit','%s',-100,'USD')`,
		quoted, effect, walletID, subject, order))
	mustExec(t, db, fmt.Sprintf(`
UPDATE %s.refund_orders SET state = 'PROVIDER_REQUESTED', requested_at = now(),
  provider_refund_id = 're_b4b_guard_2', provider_refund_status = 'pending'
WHERE refund_order_id = '%s'`, quoted, order))

	settle := func(status string) error {
		_, err := db.Exec(fmt.Sprintf(`
UPDATE %s.refund_orders SET state = 'SUCCEEDED', settled_at = now(), effect_id = '%s',
  provider_refund_status = '%s'
WHERE refund_order_id = '%s'`, quoted, effect, status, order))
		return err
	}
	if err := settle("pending"); err == nil {
		t.Fatal("SUCCEEDED over a `pending` provider refund must be refused")
	}
	// The same row settles once the provider's own word agrees, so the test is not
	// passing because of an unrelated constraint.
	if err := settle("succeeded"); err != nil {
		t.Fatalf("SUCCEEDED over a `succeeded` provider refund must commit: %v", err)
	}
}

// TestRefundOrderTransitionsAgreeWithSQL is the two-implementations conformance
// test the guard's Go mirror exists for.
//
// It walks all SIXTEEN ordered pairs rather than the four legal ones, because the
// interesting disagreement is an edge one side permits and the other does not —
// and that is invisible to a test that only checks the edges both sides expect.
func TestRefundOrderTransitionsAgreeWithSQL(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	for _, from := range billing.AllRefundOrderStates() {
		for _, to := range billing.AllRefundOrderStates() {
			var sqlLegal bool
			if err := db.QueryRow(fmt.Sprintf(
				`SELECT %s.billing_refund_order_transition_legal($1,$2)`, quoted),
				string(from), string(to)).Scan(&sqlLegal); err != nil {
				t.Fatalf("%s -> %s: %v", from, to, err)
			}
			goLegal := billing.CanTransitionRefundOrder(from, to)
			// The SQL function answers about a real MOVE; the Go mirror also accepts
			// the no-op, because every idempotent replay takes it and the trigger only
			// consults the function when the state actually changes.
			if from == to {
				if !goLegal {
					t.Errorf("%s -> %s must be legal in Go: an idempotent replay takes it", from, to)
				}
				continue
			}
			if goLegal != sqlLegal {
				t.Errorf("%s -> %s: Go says %v, SQL says %v", from, to, goLegal, sqlLegal)
			}
		}
	}
	// An unknown state is legal from nowhere and to nowhere, in both copies.
	if billing.CanTransitionRefundOrder("NOT_A_STATE", billing.RefundOrderFailed) {
		t.Error("an unknown state must not be a legal origin")
	}
	if billing.CanTransitionRefundOrder(billing.RefundOrderPending, "NOT_A_STATE") {
		t.Error("an unknown state must not be a legal destination")
	}
	var unknown bool
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT %s.billing_refund_order_transition_legal('PENDING','NOT_A_STATE')`, quoted)).
		Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	if unknown {
		t.Error("SQL must not treat an unknown destination as legal")
	}
}
