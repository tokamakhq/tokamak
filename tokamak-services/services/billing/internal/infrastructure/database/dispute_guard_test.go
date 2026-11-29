package database

import (
	"database/sql"
	"fmt"
	"testing"
)

// B4a's schema guards, tested where no code path can bypass them.
//
// Same argument the schema header makes: an invariant
// the Go code happens to respect and the schema does not enforce is one a repair
// script at 3am will break. Every rule below has a Go implementation too; these
// tests prove the SQL half is real.

// seedDisputableDeposit builds the minimum a dispute can point at: a subject, a
// wallet, and a credited deposit with a charge bound to it.
func seedDisputableDeposit(t *testing.T, db *sql.DB, quoted, subject, walletID, depositID, chargeID string) {
	t.Helper()
	seedSubjects(t, db, quoted, subject)
	mustExec(t, db, fmt.Sprintf(
		`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`,
		quoted, walletID, subject))
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode,
   stripe_charge_id)
VALUES ('%s','%s','%s','CREATED','launch-usd-v1','USD',10000,550,0,10550,100,false,'%s')`,
		quoted, depositID, walletID, subject, chargeID))
}

func insertDispute(t *testing.T, db *sql.DB, quoted, disputeID, depositID, walletID, subject, chargeID, state string) {
	t.Helper()
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposit_disputes
  (dispute_id, deposit_id, wallet_id, org_public_id, stripe_charge_id, livemode,
   provider_status, amount_minor, currency, amount, state, opened_at)
VALUES ('%s','%s','%s','%s','%s',false,'needs_response',10550,'USD',105.50,'%s', now())`,
		quoted, disputeID, depositID, walletID, subject, chargeID, state))
}

// TestDisputeStateIsMonotoneInSQL pins the dispute state machine as a trigger.
//
// The three legal shapes are a no-op, a rank increase, and a swap inside the
// NEEDS_RESPONSE / UNDER_REVIEW pair. Everything else is refused — most
// importantly a redelivered `charge.dispute.created` after a WON verdict, which is
// the delivery that would otherwise reopen a settled chargeback and let a second
// debit land against it.
func TestDisputeStateIsMonotoneInSQL(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4a00001"
		walletID = "b4a00001-0000-0000-0000-000000000001"
		deposit  = "b4a00001-0000-0000-0000-0000000000d1"
		charge   = "ch_b4a_guard_1"
		dispute  = "du_b4a_guard_1"
	)
	seedDisputableDeposit(t, db, quoted, subject, walletID, deposit, charge)
	insertDispute(t, db, quoted, dispute, deposit, walletID, subject, charge, "NEEDS_RESPONSE")

	move := func(to string) error {
		var closed string
		switch to {
		case "WON", "LOST", "PREVENTED":
			closed = ", closed_at = now()"
		default:
			closed = ", closed_at = NULL"
		}
		_, err := db.Exec(fmt.Sprintf(
			`UPDATE %s.deposit_disputes SET state = '%s'%s WHERE dispute_id = '%s'`,
			quoted, to, closed, dispute))
		return err
	}

	// The legal swap inside the live-dispute pair, in both directions: Stripe moves
	// a dispute between them as evidence is submitted and re-requested.
	if err := move("UNDER_REVIEW"); err != nil {
		t.Fatalf("NEEDS_RESPONSE -> UNDER_REVIEW must be legal: %v", err)
	}
	if err := move("NEEDS_RESPONSE"); err != nil {
		t.Fatalf("UNDER_REVIEW -> NEEDS_RESPONSE must be legal: %v", err)
	}
	// Backwards to the inquiry phase is refused: an inquiry withdraws no money, so
	// accepting this would say a chargeback had un-happened.
	if err := move("WARNING"); err == nil {
		t.Error("NEEDS_RESPONSE -> WARNING must be refused")
	}
	if err := move("WON"); err != nil {
		t.Fatalf("NEEDS_RESPONSE -> WON must be legal: %v", err)
	}
	// And WON is absorbing. Both of these are the deliveries that would let a
	// settled chargeback move again.
	if err := move("NEEDS_RESPONSE"); err == nil {
		t.Error("WON -> NEEDS_RESPONSE must be refused: a redelivery must not reopen a settled dispute")
	}
	if err := move("LOST"); err == nil {
		t.Error("WON -> LOST must be refused: money cannot leave again under a dispute that reported it reinstated")
	}
}

// TestDisputeMoneyStampsAreWriteOnce pins the two stamps a second settlement must
// not be able to revise.
//
// A revised debit is a second withdrawal wearing the first one's id, and a revised
// compensation hands the customer their money back twice.
func TestDisputeMoneyStampsAreWriteOnce(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4a00002"
		walletID = "b4a00002-0000-0000-0000-000000000001"
		deposit  = "b4a00002-0000-0000-0000-0000000000d1"
		charge   = "ch_b4a_guard_2"
		dispute  = "du_b4a_guard_2"
	)
	seedDisputableDeposit(t, db, quoted, subject, walletID, deposit, charge)
	insertDispute(t, db, quoted, dispute, deposit, walletID, subject, charge, "NEEDS_RESPONSE")

	mustExec(t, db, fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET debit_settled_at = now(), debited_amount = 100,
		   platform_loss_amount = 5.50 WHERE dispute_id = '%s'`, quoted, dispute))
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET debited_amount = 90 WHERE dispute_id = '%s'`,
		quoted, dispute)); err == nil {
		t.Error("a settled debit must not be revisable")
	}
	// The AMOUNT the debit was computed from is history once the debit exists. A
	// provider that revises it afterwards is an unmodelable state, and the refusal
	// is the point: it pages instead of silently re-basing a debit.
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET amount = 200, amount_minor = 20000 WHERE dispute_id = '%s'`,
		quoted, dispute)); err == nil {
		t.Error("the disputed amount must be immutable once a debit has been applied")
	}
	// A compensation cannot exceed the debit it compensates (LG-13 restores the
	// EXACT revocation).
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET compensated_at = now(), compensated_amount = 150
		 WHERE dispute_id = '%s'`, quoted, dispute)); err == nil {
		t.Error("a compensation larger than its debit must be refused")
	}
	mustExec(t, db, fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET compensated_at = now(), compensated_amount = 100,
		   state = 'WON', closed_at = now() WHERE dispute_id = '%s'`, quoted, dispute))
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposit_disputes SET compensated_amount = 50 WHERE dispute_id = '%s'`,
		quoted, dispute)); err == nil {
		t.Error("a compensation must not be revisable")
	}
}

// TestDepositExposureCannotGoNegative pins the cap the reversal planner enforces
// in Go.
//
// Two writers, one number, is the drift bug this schema is built to avoid — so
// `reversible_exposure` is GENERATED and its non-negativity is a CHECK. A reversal
// beyond the exposure is a customer billed twice for one payment, and the
// constraint is what makes that unrepresentable rather than merely tested for.
func TestDepositExposureCannotGoNegative(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4a00003"
		walletID = "b4a00003-0000-0000-0000-000000000001"
		deposit  = "b4a00003-0000-0000-0000-0000000000d1"
		charge   = "ch_b4a_guard_3"
	)
	seedDisputableDeposit(t, db, quoted, subject, walletID, deposit, charge)
	// Credit it, which the settlement command does in one statement with the
	// effect. `SUCCEEDED iff credited` and `grant iff spendable` make every half
	// mandatory, which is why the lot is inserted too.
	const lot = "b4a00003-0000-0000-0000-0000000000a1"
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining, spend_priority)
VALUES ('%s','%s','%s','purchased','%s',100,100,100)`,
		quoted, lot, walletID, subject, deposit))
	mustExec(t, db, fmt.Sprintf(`
UPDATE %s.deposits SET payment_status = 'SUCCEEDED', credited_principal = 100,
  credited_at = now(), grant_id = '%s' WHERE deposit_id = '%s'`, quoted, lot, deposit))

	mustExec(t, db, fmt.Sprintf(
		`UPDATE %s.deposits SET reversed_total = 60 WHERE deposit_id = '%s'`, quoted, deposit))
	var exposure string
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT reversible_exposure::text FROM %s.deposits WHERE deposit_id = '%s'`,
		quoted, deposit)).Scan(&exposure); err != nil {
		t.Fatal(err)
	}
	if exposure != "40.000000000000" {
		t.Errorf("reversible_exposure = %s, want 40 (credited 100 − reversed 60)", exposure)
	}
	// Past the credited principal: refused.
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposits SET reversed_total = 160 WHERE deposit_id = '%s'`,
		quoted, deposit)); err == nil {
		t.Error("a reversal beyond the credited principal must be refused")
	}
	// Monotone: money taken back is history.
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposits SET reversed_total = 10 WHERE deposit_id = '%s'`,
		quoted, deposit)); err == nil {
		t.Error("reversed_total must not decrease")
	}
	// A compensation beyond the reversal it compensates: refused.
	if _, err := db.Exec(fmt.Sprintf(
		`UPDATE %s.deposits SET reversal_compensated_total = 70 WHERE deposit_id = '%s'`,
		quoted, deposit)); err == nil {
		t.Error("reversal_compensated_total must not exceed reversed_total")
	}
	// And the exposure comes BACK when the dispute is won.
	mustExec(t, db, fmt.Sprintf(
		`UPDATE %s.deposits SET reversal_compensated_total = 60 WHERE deposit_id = '%s'`,
		quoted, deposit))
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT reversible_exposure::text FROM %s.deposits WHERE deposit_id = '%s'`,
		quoted, deposit)).Scan(&exposure); err != nil {
		t.Fatal(err)
	}
	if exposure != "100.000000000000" {
		t.Errorf("reversible_exposure after compensation = %s, want 100", exposure)
	}
}

// TestOneActiveFreezeHoldPerKey pins the partial unique index that makes the
// freeze a SET rather than a counter.
//
// Two active holds under one key would let one release clear a hold somebody else
// placed; no re-acquisition after a release would make an escalating inquiry
// unfreezable. The index permits exactly one of the two.
func TestOneActiveFreezeHoldPerKey(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4a00004"
		walletID = "b4a00004-0000-0000-0000-000000000001"
	)
	seedSubjects(t, db, quoted, subject)
	mustExec(t, db, fmt.Sprintf(
		`INSERT INTO %s.wallets (wallet_id, org_public_id) VALUES ('%s','%s')`,
		quoted, walletID, subject))

	insert := func() error {
		_, err := db.Exec(fmt.Sprintf(`
INSERT INTO %s.wallet_freeze_holds (wallet_id, org_public_id, hold_kind, hold_key, reason)
VALUES ('%s','%s','dispute','du_hold_1','dispute du_hold_1')`, quoted, walletID, subject))
		return err
	}
	if err := insert(); err != nil {
		t.Fatalf("the first hold must be accepted: %v", err)
	}
	if err := insert(); err == nil {
		t.Error("a second ACTIVE hold under one key must be refused")
	}
	// Release it, and the same key may be held again — an inquiry that closed and
	// later escalated takes a FRESH hold with its own timeline.
	mustExec(t, db, fmt.Sprintf(`
UPDATE %s.wallet_freeze_holds SET released_at = now(), release_reason = 'closed'
WHERE hold_key = 'du_hold_1' AND released_at IS NULL`, quoted))
	if err := insert(); err != nil {
		t.Errorf("re-acquiring a released hold must be accepted: %v", err)
	}
	// A released hold is history: it cannot be un-released, and it cannot be
	// rewritten.
	if _, err := db.Exec(fmt.Sprintf(`
UPDATE %s.wallet_freeze_holds SET released_at = NULL, release_reason = NULL
WHERE hold_key = 'du_hold_1' AND released_at IS NOT NULL`, quoted)); err == nil {
		t.Error("un-releasing a freeze hold must be refused")
	}
	if _, err := db.Exec(fmt.Sprintf(`
DELETE FROM %s.wallet_freeze_holds WHERE hold_key = 'du_hold_1'`, quoted)); err == nil {
		t.Error("deleting a freeze hold must be refused: the history is the audit trail")
	}
}

// refuses asserts a statement is REJECTED, and names what was being attempted.
//
// It exists so the negative cases below read as a list of things the schema will
// not do, rather than as a list of `if err == nil` blocks — and so a guard that
// stopped guarding fails with the sentence a reader needs instead of "expected an
// error".
func refuses(t *testing.T, db *sql.DB, what, query string) {
	t.Helper()
	if _, err := db.Exec(query); err == nil {
		t.Errorf("the schema accepted %s; it must be refused", what)
	}
}

// TestDisputeIdentityAndAttributionAreImmutable is the refusal half of the guard,
// and it is a review finding: the guard's largest block had no test that it
// actually rejects anything.
//
// Re-pointing a dispute at another deposit or another wallet is how ONE
// chargeback's debit lands on somebody ELSE'S payment — and it is the failure that
// leaves every equation intact, so nothing downstream notices.
//
// The fixture seeds a SECOND deposit in the same wallet, so the update the guard
// must refuse is one whose composite foreign key is entirely satisfiable: the
// guard is the only thing standing between it and a cross-payment debit. The
// wallet-id case reaches the guard for a different reason worth stating — a
// referential-integrity check is an AFTER-row trigger and this guard is a
// BEFORE-row one, so the guard raises first and the refusal is genuinely its own
// rather than the FK's.
func TestDisputeIdentityAndAttributionAreImmutable(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject     = "org_00000000b4a00005"
		walletA     = "b4a00005-0000-0000-0000-000000000001"
		depositA    = "b4a00005-0000-0000-0000-0000000000d1"
		chargeA     = "ch_b4a_guard_5a"
		depositB    = "b4a00005-0000-0000-0000-0000000000d2"
		chargeB     = "ch_b4a_guard_5b"
		otherWallet = "b4a00005-0000-0000-0000-0000000000f1"
		dispute     = "du_b4a_guard_5"
	)
	seedDisputableDeposit(t, db, quoted, subject, walletA, depositA, chargeA)
	// A second deposit in the SAME wallet — one customer, two purchases — so the
	// composite key holds for the update the guard has to refuse.
	mustExec(t, db, fmt.Sprintf(`
INSERT INTO %s.deposits
  (deposit_id, wallet_id, org_public_id, payment_status, fee_schedule_id, quote_currency,
   principal_minor, fee_minor, tax_minor, gross_minor, principal_amount, livemode,
   stripe_charge_id)
VALUES ('%s','%s','%s','CREATED','launch-usd-v1','USD',10000,550,0,10550,100,false,'%s')`,
		quoted, depositB, walletA, subject, chargeB))
	insertDispute(t, db, quoted, dispute, depositA, walletA, subject, chargeA, "NEEDS_RESPONSE")

	set := func(assignments string) string {
		return fmt.Sprintf(`UPDATE %s.deposit_disputes SET %s WHERE dispute_id = '%s'`,
			quoted, assignments, dispute)
	}
	// The cross-payment debit, with its foreign key entirely in order.
	refuses(t, db, "re-pointing a dispute at another deposit",
		set(fmt.Sprintf(`deposit_id = '%s'`, depositB)))
	// And the wallet, which the BEFORE-row guard reaches ahead of the FK.
	refuses(t, db, "re-pointing a dispute at another wallet",
		set(fmt.Sprintf(`wallet_id = '%s'`, otherWallet)))
	// The CHARGE is how the dispute was attributed in the first place — through a
	// unique column of ours — so rewriting it rewrites the provenance.
	refuses(t, db, "rewriting the disputed charge", set(fmt.Sprintf(`stripe_charge_id = '%s'`, chargeB)))
	refuses(t, db, "renaming a dispute", set(`dispute_id = 'du_b4a_guard_5_renamed'`))
	// The band. A test dispute that could become a live one is a fake chargeback
	// that moves real money.
	refuses(t, db, "flipping a dispute's livemode", set(`livemode = true`))
	refuses(t, db, "changing a dispute's currency", set(`currency = 'EUR'`))
	// `opened_at` is what the age alert and the evidence deadline are measured
	// from; `created_at` is when WE first saw it.
	refuses(t, db, "moving a dispute's opened_at", set(`opened_at = now() - interval '30 days'`))
	refuses(t, db, "moving a dispute's created_at", set(`created_at = now() - interval '30 days'`))
	// And the subject rekey, which is BS-13 and a different trigger.
	refuses(t, db, "re-pointing a dispute at another billing subject",
		set(`org_public_id = 'org_00000000b4a00006'`))

	// NON-VACUOUS: the row is still there and still updatable through the fields
	// that are supposed to move. Without this the block above would pass just as
	// well against a table that rejected every UPDATE.
	mustExec(t, db, set(`state = 'UNDER_REVIEW', provider_status = 'under_review'`))
	var state, deposit string
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT state, deposit_id::text FROM %s.deposit_disputes WHERE dispute_id = '%s'`,
		quoted, dispute)).Scan(&state, &deposit); err != nil {
		t.Fatal(err)
	}
	if state != "UNDER_REVIEW" {
		t.Errorf("state = %q, want UNDER_REVIEW: the legal update did not land", state)
	}
	if deposit != depositA {
		t.Errorf("deposit_id = %q, want the original %q", deposit, depositA)
	}
}

// TestDisputeMoneyStampsMustAccountForTheWithdrawal is the refusal half of the
// three CHECK constraints that make a dispute row internally honest.
//
// Each of them had only POSITIVE coverage, which is the shape of test a broken
// constraint passes silently: every assertion was a row the schema should accept,
// so dropping the constraint entirely would not have failed the suite.
func TestDisputeMoneyStampsMustAccountForTheWithdrawal(t *testing.T) {
	db, _, quoted := openMigrationTestDB(t)
	const (
		subject  = "org_00000000b4a00007"
		walletID = "b4a00007-0000-0000-0000-000000000001"
		deposit  = "b4a00007-0000-0000-0000-0000000000d1"
		charge   = "ch_b4a_guard_7"
		dispute  = "du_b4a_guard_7"
	)
	seedDisputableDeposit(t, db, quoted, subject, walletID, deposit, charge)
	// The fixture's withdrawal is 105.50 — the GROSS, principal plus our fee.
	insertDispute(t, db, quoted, dispute, deposit, walletID, subject, charge, "NEEDS_RESPONSE")
	set := func(assignments string) string {
		return fmt.Sprintf(`UPDATE %s.deposit_disputes SET %s WHERE dispute_id = '%s'`,
			quoted, assignments, dispute)
	}

	// deposit_disputes_debit_decided — a money figure with no decision behind it is
	// a number nobody can trace back to a settlement.
	refuses(t, db, "a debited amount with no debit decision", set(`debited_amount = 50`))
	refuses(t, db, "a platform loss with no debit decision", set(`platform_loss_amount = 5.50`))

	// deposit_disputes_debit_accounts_for_amount — the constraint that used to be
	// `<=` and was too weak by exactly the amount that matters. A settled debit of
	// 50 against a withdrawal of 105.50 with no recorded loss passed the old form,
	// and the write-once guard then froze it: the missing 55.50 could never be
	// settled and appeared in no total.
	refuses(t, db, "a settled debit that does not account for the whole withdrawal",
		set(`debit_settled_at = now(), debited_amount = 50, platform_loss_amount = 0`))
	refuses(t, db, "a settled debit that accounts for MORE than the withdrawal",
		set(`debit_settled_at = now(), debited_amount = 100, platform_loss_amount = 50`))

	// deposit_disputes_closed_iff_terminal, in BOTH directions. A terminal verdict
	// with no closure stamp leaves the sweep and the ops queue disagreeing about
	// whether the dispute is over; a closure stamp on a live dispute claims a
	// verdict the provider has not reached.
	refuses(t, db, "a terminal verdict with no closure stamp", set(`state = 'WON'`))
	refuses(t, db, "a closure stamp on a live dispute", set(`closed_at = now()`))
	// WARNING_CLOSED is deliberately NOT terminal — an inquiry that closed can still
	// escalate — so stamping it closed is refused too, which is the row most likely
	// to be "fixed" by someone reading the state name.
	refuses(t, db, "a closure stamp on a closed inquiry",
		fmt.Sprintf(`UPDATE %s.deposit_disputes SET state = 'WARNING_CLOSED', closed_at = now()
		             WHERE dispute_id = '%s'`, quoted, dispute))

	// deposit_disputes_compensation_pair — a stamp and an amount that disagree
	// about whether a compensation happened.
	refuses(t, db, "a compensated amount with no compensation stamp", set(`compensated_amount = 10`))
	refuses(t, db, "a compensation stamp for nothing",
		set(`compensated_at = now(), compensated_amount = 0`))

	// NON-VACUOUS: the settlement the planner actually computes is accepted, and it
	// is accepted because the two halves sum to the withdrawal.
	mustExec(t, db, set(`debit_settled_at = now(), debited_amount = 100, platform_loss_amount = 5.50`))
	var debited, loss, amount string
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT debited_amount::text, platform_loss_amount::text, amount::text
		 FROM %s.deposit_disputes WHERE dispute_id = '%s'`, quoted, dispute)).
		Scan(&debited, &loss, &amount); err != nil {
		t.Fatal(err)
	}
	if debited != "100.000000000000" || loss != "5.500000000000" || amount != "105.500000000000" {
		t.Errorf("settled debit = %s + %s against %s; the legal settlement did not land",
			debited, loss, amount)
	}
}
