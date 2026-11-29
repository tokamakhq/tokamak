package database

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// The multi-provider billing columns (docs/plans/multi-provider-billing.md §6), tested
// where no code path can bypass them: the compatibility arms an OLD replica's
// writes rely on during the expand release, and the fail-closed shape of the
// composite uniques beside the global ones.

func providerColumn(t *testing.T, db *sql.DB, quoted, table, where string) string {
	t.Helper()
	var provider string
	if err := db.QueryRow(fmt.Sprintf(`SELECT provider FROM %s.%s WHERE %s`, quoted, table, where)).Scan(&provider); err != nil {
		t.Fatalf("read %s.provider: %v", table, err)
	}
	return provider
}

// TestProviderDefaultsToStripeForAnOldReplica pins the expand-release contract
// of the schema: a row inserted WITHOUT the column (an old replica's write) reads as
// Stripe's, and the CHECK admits exactly the two known names.
func TestProviderDefaultsToStripeForAnOldReplica(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000ab180001"
		walletID = "ab180001-0000-0000-0000-000000000001"
		deposit  = "ab180001-0000-0000-0000-0000000000d1"
		lot      = "ab180001-0000-0000-0000-0000000000a1"
	)
	// seedRefundableDeposit writes the deposit the way an old replica does: no
	// provider column named.
	seedRefundableDeposit(t, db, quoted, subject, walletID, deposit, lot)
	if got := providerColumn(t, db, quoted, "deposits", "deposit_id = '"+deposit+"'"); got != "stripe" {
		t.Fatalf("deposit inserted without a provider reads as %q, want stripe", got)
	}
	// The provider is immutable once written (the schema's guard clause).
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.deposits SET provider = 'airwallex' WHERE deposit_id = '%s'`,
		quoted, deposit)); err == nil || !strings.Contains(err.Error(), "provider is immutable") {
		t.Fatalf("re-pointing a deposit at another provider must be refused, got %v", err)
	}
	// And a name this schema does not know is refused at insert (the validated CHECK).
	if _, err := db.Exec(fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode, provider)
VALUES ('ab180001-0000-0000-0000-0000000000d2','%s','%s','CREATED','launch-usd-v1','USD',
        10000,550,0,10550,100,false,'paypal')`, quoted, walletID, subject)); err == nil {
		t.Fatal("an unknown provider name must be refused by the CHECK")
	}
}

// TestCompositeUniquesFailClosedBesideTheGlobalOnes pins the schema §5: an Airwallex
// id that happens to equal a Stripe id is refused at insert as a duplicate by
// the GLOBAL unique that stays until the contract release — never attributed to
// the other provider's row — while two different ids at two providers coexist.
func TestCompositeUniquesFailClosedBesideTheGlobalOnes(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000ab190001"
		walletID = "ab190001-0000-0000-0000-000000000001"
	)
	seedSubjects(t, db, quoted, subject)
	mustExec(t, db, fmt.Sprintf(`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`,
		quoted, walletID, subject))
	insert := func(id, provider, intent string) error {
		_, err := db.Exec(fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode, provider,
   stripe_payment_intent_id)
VALUES ('%s','%s','%s','CHECKOUT_CREATED','launch-usd-v1','USD',
        10000,550,0,10550,100,false,'%s','%s')`, quoted, id, walletID, subject, provider, intent))
		return err
	}
	if err := insert("ab190001-0000-0000-0000-0000000000d1", "stripe", "pi_shared"); err != nil {
		t.Fatal(err)
	}
	if err := insert("ab190001-0000-0000-0000-0000000000d2", "airwallex", "pi_shared"); err == nil {
		t.Fatal("the same intent id at another provider must be refused by the global unique, never attributed")
	}
	if err := insert("ab190001-0000-0000-0000-0000000000d3", "airwallex", "int_other"); err != nil {
		t.Fatalf("a different id at another provider must coexist: %v", err)
	}
	// The composite index exists and is what the (provider, id) lookup uses.
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 'uq_deposits_provider_payment'`,
		strings.Trim(quoted, `"`)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("uq_deposits_provider_payment present = %d (%v), want 1", n, err)
	}
}

// TestRefundStateIsDerivedForAnOldReplicasStripeWrite pins the schema §7/§8: an old
// replica writes only the raw word, the trigger derives the mapped state, and
// the moved CHECK refuses SUCCEEDED unless the mapped state is `succeeded` — and
// a non-Stripe row is never touched by the derivation.
func TestRefundStateIsDerivedForAnOldReplicasStripeWrite(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000ab190002"
		walletID = "ab190002-0000-0000-0000-000000000001"
		deposit  = "ab190002-0000-0000-0000-0000000000d1"
		lot      = "ab190002-0000-0000-0000-0000000000a1"
		order    = "ab190002-0000-0000-0000-0000000000f1"
		effect   = "ab190002-0000-0000-0000-0000000000e1"
	)
	seedRefundableDeposit(t, db, quoted, subject, walletID, deposit, lot)
	insertRefundOrder(t, db, quoted, order, deposit, walletID, subject, lot)
	state := func() string {
		var s sql.NullString
		if err := db.QueryRow(fmt.Sprintf(`SELECT refund_state FROM %s.refund_orders WHERE refund_order_id = '%s'`,
			quoted, order)).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s.String
	}
	if got := state(); got != "" {
		t.Fatalf("a PENDING order with no provider word has refund_state %q, want NULL", got)
	}
	// The old replica's BindProviderRefund shape: raw word only.
	mustExec(t, db, fmt.Sprintf(`
UPDATE %s.refund_orders SET state = 'PROVIDER_REQUESTED', requested_at = now(),
  provider_refund_id = 're_old_replica', provider_refund_status = 'pending'
WHERE refund_order_id = '%s'`, quoted, order))
	if got := state(); got != "pending" {
		t.Fatalf("derived refund_state = %q, want pending", got)
	}
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.ledger_effects
  (effect_id, wallet_id, org_public_id, effect_type, source_id, amount, currency)
VALUES ('%s','%s','%s','refund_debit','%s',-100,'USD')`, quoted, effect, walletID, subject, order))
	// `cancelled` is normalised; the CHECK then refuses SUCCEEDED over it.
	if _, err := db.Exec(fmt.Sprintf(`
UPDATE %s.refund_orders SET state = 'SUCCEEDED', settled_at = now(), effect_id = '%s',
  provider_refund_status = 'cancelled' WHERE refund_order_id = '%s'`, quoted, effect, order)); err == nil {
		t.Fatal("SUCCEEDED over a cancelled refund must be refused by the moved CHECK")
	}
	mustExec(t, db, fmt.Sprintf(`
UPDATE %s.refund_orders SET state = 'SUCCEEDED', settled_at = now(), effect_id = '%s',
  provider_refund_status = 'succeeded' WHERE refund_order_id = '%s'`, quoted, effect, order))
	if got := state(); got != "succeeded" {
		t.Fatalf("derived refund_state after settlement = %q, want succeeded", got)
	}

	// A NON-Stripe row is the adapter's to map: the trigger leaves whatever the
	// new replica wrote, even when the raw word changes without the mapped one.
	const (
		deposit2 = "ab190002-0000-0000-0000-0000000000d2"
		lot2     = "ab190002-0000-0000-0000-0000000000a2"
		order2   = "ab190002-0000-0000-0000-0000000000f2"
	)
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining, spend_priority)
VALUES ('%s','%s','%s','purchased','%s',100,100,100)`, quoted, lot2, walletID, subject, deposit2))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode,
   credited_principal, credited_at, grant_id, stripe_charge_id, provider)
VALUES ('%s','%s','%s','SUCCEEDED','launch-usd-v1','USD',10000,550,0,10550,100,false,
        100, now(), '%s', 'att_awx_1', 'airwallex')`, quoted, deposit2, walletID, subject, lot2))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.refund_orders
  (refund_order_id, deposit_id, wallet_id, org_public_id, grant_id, state,
   amount, amount_minor, currency, provider_idempotency_key, provider_request,
   actor, reason, provider, provider_refund_status, refund_state)
VALUES ('%s','%s','%s','%s','%s','PENDING',
        100,10000,'USD','refund:%s:v1','{"AmountMinor":10000}',
        'oncall@tokamak','schema guard test','airwallex','RECEIVED','pending')`,
		quoted, order2, deposit2, walletID, subject, lot2, order2))
	// RECEIVED -> ACCEPTED changes the raw word and not the mapped one.
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.refund_orders SET provider_refund_status = 'ACCEPTED'
WHERE refund_order_id = '%s'`, quoted, order2))
	var awx sql.NullString
	if err := db.QueryRow(fmt.Sprintf(`SELECT refund_state FROM %s.refund_orders WHERE refund_order_id = '%s'`,
		quoted, order2)).Scan(&awx); err != nil {
		t.Fatal(err)
	}
	if awx.String != "pending" {
		t.Fatalf("an Airwallex row's mapped state was touched by the Stripe derivation: %q", awx.String)
	}
}

// TestWalletCustomerSyncMirrorsAnOldReplicasBind pins the schema §9's four cases for
// the sync trigger on `wallets.stripe_customer_id`, and the backfill.
func TestWalletCustomerSyncMirrorsAnOldReplicasBind(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subjectA = "org_00000000ab200001"
		walletA  = "ab200001-0000-0000-0000-000000000001"
		subjectB = "org_00000000ab200002"
		walletB  = "ab200002-0000-0000-0000-000000000001"
		subjectC = "org_00000000ab200003"
		walletC  = "ab200003-0000-0000-0000-000000000001"
	)
	seedSubjects(t, db, quoted, subjectA, subjectB, subjectC)
	for _, w := range [][2]string{{walletA, subjectA}, {walletB, subjectB}, {walletC, subjectC}} {
		mustExec(t, db, fmt.Sprintf(`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`,
			quoted, w[0], w[1]))
	}
	binding := func(wallet string) (state, customer string, found bool) {
		var cust sql.NullString
		err := db.QueryRow(fmt.Sprintf(`SELECT state, provider_customer_id FROM %s.wallet_provider_customers
WHERE wallet_id = '%s' AND provider = 'stripe'`, quoted, wallet)).Scan(&state, &cust)
		if err == sql.ErrNoRows {
			return "", "", false
		}
		if err != nil {
			t.Fatal(err)
		}
		return state, cust.String, true
	}

	// Case 1 — ABSENT: an old replica's first bind inserts the row as bound.
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.wallets SET stripe_customer_id = 'cus_a' WHERE wallet_id = '%s'`, quoted, walletA))
	if st, cu, ok := binding(walletA); !ok || st != "bound" || cu != "cus_a" {
		t.Fatalf("absent case: (%q, %q, %v), want (bound, cus_a, true)", st, cu, ok)
	}

	// Case 2 — PRESENT AND UNBOUND: a new replica persisted the operation and
	// crashed; the old replica's result completes it.
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.wallet_provider_customers (wallet_id, provider, state, provider_request, provider_idempotency_key, attempts)
VALUES ('%s','stripe','creating','{"WalletID":"%s"}','wallet:%s:customer:v1',1)`, quoted, walletB, walletB, walletB))
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.wallets SET stripe_customer_id = 'cus_b' WHERE wallet_id = '%s'`, quoted, walletB))
	if st, cu, _ := binding(walletB); st != "bound" || cu != "cus_b" {
		t.Fatalf("unbound case: (%q, %q), want (bound, cus_b)", st, cu)
	}

	// Case 3 — PRESENT AND BOUND TO THE SAME ID: the new replica's dual write; a
	// no-op on the trigger's side.
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.wallet_provider_customers (wallet_id, provider, provider_customer_id, state, attempts, bound_at)
VALUES ('%s','stripe','cus_c','bound',0, now())`, quoted, walletC))
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.wallets SET stripe_customer_id = 'cus_c' WHERE wallet_id = '%s'`, quoted, walletC))
	if st, cu, _ := binding(walletC); st != "bound" || cu != "cus_c" {
		t.Fatalf("same-id case: (%q, %q), want (bound, cus_c)", st, cu)
	}

	// Case 4 — PRESENT AND BOUND TO A DIFFERENT ID: the old replica's write is
	// refused. A fresh wallet whose new-table row names one customer while the
	// mirror column is still empty.
	const (
		subjectD = "org_00000000ab200004"
		walletD  = "ab200004-0000-0000-0000-000000000001"
	)
	seedSubjects(t, db, quoted, subjectD)
	mustExec(t, db, fmt.Sprintf(`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`, quoted, walletD, subjectD))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.wallet_provider_customers (wallet_id, provider, provider_customer_id, state, attempts, bound_at)
VALUES ('%s','stripe','cus_d_new','bound',0, now())`, quoted, walletD))
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.wallets SET stripe_customer_id = 'cus_d_old' WHERE wallet_id = '%s'`,
		quoted, walletD)); err == nil || !strings.Contains(err.Error(), "refusing to mirror") {
		t.Fatalf("a mirror write that disagrees with the bound customer must be refused, got %v", err)
	}

	// The write-once guard on the new table: a bound row never rebinds, never
	// leaves `bound`, and the attempt count never decreases.
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.wallet_provider_customers SET provider_customer_id = 'cus_x'
WHERE wallet_id = '%s' AND provider = 'stripe'`, quoted, walletA)); err == nil {
		t.Fatal("rebinding a bound customer must be refused")
	}
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.wallet_provider_customers SET attempts = 0
WHERE wallet_id = '%s' AND provider = 'stripe'`, quoted, walletB)); err == nil {
		t.Fatal("decreasing the attempt count must be refused")
	}
	// One customer id belongs to one wallet, per provider.
	if _, err := db.Exec(fmt.Sprintf(`
INSERT INTO %s.wallet_provider_customers (wallet_id, provider, provider_customer_id, state, attempts, bound_at)
VALUES ('%s','airwallex','cus_a','bound',0, now())`, quoted, walletB)); err != nil {
		t.Fatalf("the same id at ANOTHER provider is a different customer: %v", err)
	}
	if _, err := db.Exec(fmt.Sprintf(`
INSERT INTO %s.wallet_provider_customers (wallet_id, provider, provider_customer_id, state, attempts, bound_at)
VALUES ('%s','stripe','cus_a','bound',0, now())`, quoted, walletD)); err == nil {
		t.Fatal("one provider customer must not bind two wallets")
	}
}

// TestSetupAndPurchaseOperationRequestColumnsAreWriteOnce pins the schema §11's new
// guard clauses for the persisted request material.
func TestSetupAndPurchaseOperationRequestColumnsAreWriteOnce(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000ab200005"
		walletID = "ab200005-0000-0000-0000-000000000001"
		deposit  = "ab200005-0000-0000-0000-0000000000d1"
		opID     = "ab200005-0000-0000-0000-0000000000c1"
	)
	seedSubjects(t, db, quoted, subject)
	mustExec(t, db, fmt.Sprintf(`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`, quoted, walletID, subject))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode, provider)
VALUES ('%s','%s','%s','CREATED','launch-usd-v1','USD',10000,550,0,10550,100,false,'airwallex')`,
		quoted, deposit, walletID, subject))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.purchase_operations
  (purchase_operation_id, org_public_id, wallet_id, client_op_key, request_hash, deposit_id,
   stripe_idempotency_key, provider_request, provider)
VALUES ('%s','%s','%s','op-1',repeat('a',64),'%s','deposit-payment-intent:%s','{"a":1}','airwallex')`,
		quoted, opID, subject, walletID, deposit, deposit))
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.purchase_operations SET provider_confirm_request = '{"confirm":1}',
  provider_confirm_idempotency_key_sent = 'awx1-abc' WHERE purchase_operation_id = '%s'`, quoted, opID))
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.purchase_operations SET provider_confirm_request = '{"confirm":2}'
WHERE purchase_operation_id = '%s'`, quoted, opID)); err == nil {
		t.Fatal("a persisted confirm request must be write-once")
	}
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.purchase_operations SET provider = 'stripe'
WHERE purchase_operation_id = '%s'`, quoted, opID)); err == nil {
		t.Fatal("a purchase operation's provider must be immutable")
	}

	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.setup_intent_operations (org_public_id, wallet_id, client_op_key, stripe_idempotency_key, provider)
VALUES ('%s','%s','setup-1','setup-intent:%s:abc','airwallex')`, quoted, subject, walletID, walletID))
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.setup_intent_operations SET provider_request = '{"s":1}', attempts = 1
WHERE org_public_id = '%s' AND client_op_key = 'setup-1'`, quoted, subject))
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.setup_intent_operations SET provider_request = '{"s":2}'
WHERE org_public_id = '%s' AND client_op_key = 'setup-1'`, quoted, subject)); err == nil {
		t.Fatal("a persisted setup request must be write-once")
	}
	if _, err := db.Exec(fmt.Sprintf(`UPDATE %s.setup_intent_operations SET attempts = 0
WHERE org_public_id = '%s' AND client_op_key = 'setup-1'`, quoted, subject)); err == nil {
		t.Fatal("a setup operation's attempt count must not decrease")
	}
	mustExec(t, db, fmt.Sprintf(`UPDATE %s.setup_intent_operations SET attempts = 2, stripe_setup_intent_id = 'cst_1'
WHERE org_public_id = '%s' AND client_op_key = 'setup-1'`, quoted, subject))
}
