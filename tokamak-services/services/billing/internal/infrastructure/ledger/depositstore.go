package ledger

// Deposit reads, monotone transitions, the settlement effect, the reconcile
// sweep's queries and the manual close.
//
// billing.DepositStore is implemented across four files in this package —
// feeschedules.go, customers.go, purchases.go and this one — and it lives in the
// `ledger` package rather than beside it for one reason: [Store.SettleDeposit]
// has to credit the ledger and stamp the deposit row in ONE transaction, so it
// needs `withWallet` and `txn`. A second package would have meant either
// exporting the wallet-lock primitive — inviting exactly the ad-hoc SQL path
// LG-20 forbids — or accepting two transactions and a window where the money is
// credited and the deposit denies it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ─────────────────────────────────────────────────────────────────────────────
// Deposit reads and transitions
// ─────────────────────────────────────────────────────────────────────────────

// depositColumns is the projection every deposit read uses, in one place so a
// new column cannot be added to one scan and forgotten in another.
const depositColumns = `deposit_id::text, wallet_id::text, org_public_id,
	payment_status, payment_status_at,
	coalesce(payment_failure_code,''), coalesce(payment_failure_message,''),
	credited_principal::text, credited_at, debt_repaid_amount::text,
	coalesce(grant_id::text,''), refunded_total::text,
	reversed_total::text, reversal_compensated_total::text, reversible_exposure::text,
	fee_schedule_id, quote_currency, principal_minor, fee_minor, tax_minor, gross_minor,
	principal_amount::text, quoted_at,
	-- The minor-unit scale is DERIVED from the quote's own schedule rather than
	-- stored on the deposit. It is a property of the currency, so a per-deposit
	-- copy could claim USD with three decimal places — and the alternative,
	-- defaulting to 2 in Go, is silently correct for USD and silently wrong for
	-- the first currency that is not. The subquery is a primary-key lookup on a
	-- table with a handful of rows.
	(SELECT f.minor_unit_scale FROM fee_schedules f
	   WHERE f.fee_schedule_id = deposits.fee_schedule_id),
	credit_expires_at, credit_refundable_until,
	livemode, coalesce(stripe_customer_id,''), coalesce(stripe_checkout_session_id,''),
	coalesce(stripe_payment_intent_id,''), coalesce(stripe_charge_id,''),
	coalesce(stripe_balance_transaction_id,''),
	coalesce(callback_token_hash,''), callback_token_expires_at,
	reconcile_attempts, next_reconcile_at, last_reconciled_at, coalesce(last_error,''),
	manually_closed_at, coalesce(manual_close_reason,''), coalesce(manual_close_actor,''),
	parked_at, coalesce(park_reason,''),
	deposit_kind, coalesce(stripe_receipt_url,''), coalesce(card_brand,''), coalesce(card_last4,''),
	created_at, updated_at, provider`

func scanDeposit(row pgx.Row) (billing.Deposit, error) {
	var (
		d                                        billing.Deposit
		credited, debtRepaid, refunded, exposure string
		reversed, compensated                    string
		principalAmount                          string
		status, kind, provider                   string
		minorScale                               int16
	)
	err := row.Scan(
		&d.DepositID, &d.WalletID, &d.SubjectID,
		&status, &d.PaymentStatusAt,
		&d.FailureCode, &d.FailureMessage,
		&credited, &d.CreditedAt, &debtRepaid,
		&d.GrantID, &refunded, &reversed, &compensated, &exposure,
		&d.Quote.ScheduleID, &d.Quote.Currency, &d.Quote.PrincipalMinor, &d.Quote.FeeMinor,
		&d.Quote.TaxMinor, &d.Quote.GrossMinor,
		&principalAmount, &d.Quote.QuotedAt, &minorScale,
		&d.CreditExpiresAt, &d.CreditRefundableUntil,
		&d.Livemode, &d.ProviderCustomerID, &d.ProviderSessionID,
		&d.ProviderPaymentID, &d.ProviderChargeID, &d.ProviderSettlementID,
		&d.CallbackTokenHash, &d.CallbackTokenExpiresAt,
		&d.ReconcileAttempts, &d.NextReconcileAt, &d.LastReconciledAt, &d.LastError,
		&d.ManuallyClosedAt, &d.ManualCloseReason, &d.ManualCloseActor,
		&d.ParkedAt, &d.ParkReason,
		&kind, &d.ProviderReceiptURL, &d.CardBrand, &d.CardLast4,
		&d.CreatedAt, &d.UpdatedAt, &provider,
	)
	if err != nil {
		return billing.Deposit{}, err
	}
	d.Quote.MinorUnitScale = int(minorScale)
	// The provider is READ, never guessed (MP-4). A name this binary does not know
	// is a schema newer than the code, and routing it anywhere would ask the
	// wrong company about the object.
	pname, ok := billing.ParseProviderName(provider)
	if !ok {
		return billing.Deposit{}, billing.ErrInternal(
			"deposit "+d.DepositID+" carries unknown provider "+provider, nil)
	}
	d.Provider = pname
	d.Kind = billing.DepositKind(kind)
	if !d.Kind.Valid() {
		// Same reasoning as an unknown status: a kind this binary does not know is
		// a schema newer than the code, and guessing which provider object anchors
		// the deposit is how the wrong one gets re-read.
		return billing.Deposit{}, billing.ErrInternal(
			"deposit "+d.DepositID+" carries unknown kind "+kind, nil)
	}
	d.PaymentStatus = billing.PaymentStatus(status)
	if !d.PaymentStatus.Valid() {
		// A status this binary does not know is a schema newer than the code, and
		// there is no safe reading of it: treating it as nonterminal sweeps it
		// forever, treating it as terminal abandons a payment. Refuse.
		return billing.Deposit{}, billing.ErrInternal(
			"deposit "+d.DepositID+" carries unknown payment status "+status, nil)
	}
	// Money columns are cast to text in SQL and parsed exactly, never scanned
	// into a float. `principal_amount` is the ledger's view of the quote and is
	// what the settlement command credits, so a lossy scan here would be a
	// wrong credit.
	for _, f := range []struct {
		dst *money.Amount
		src string
		col string
	}{
		{&d.CreditedPrincipal, credited, "credited_principal"},
		{&d.DebtRepaidAmount, debtRepaid, "debt_repaid_amount"},
		{&d.RefundedTotal, refunded, "refunded_total"},
		{&d.ReversedTotal, reversed, "reversed_total"},
		{&d.ReversalCompensatedTotal, compensated, "reversal_compensated_total"},
		{&d.ReversibleExposure, exposure, "reversible_exposure"},
		{&d.Quote.PrincipalAmount, principalAmount, "principal_amount"},
	} {
		v, perr := money.Parse(f.src)
		if perr != nil {
			return billing.Deposit{}, billing.ErrInternal(
				fmt.Sprintf("deposit %s.%s = %q is not an exact decimal", d.DepositID, f.col, f.src), perr)
		}
		*f.dst = v
	}
	return d, nil
}

// ReadDeposit returns one deposit, or CodeDepositNotFound.
func (s *Store) ReadDeposit(ctx context.Context, depositID string) (billing.Deposit, error) {
	if strings.TrimSpace(depositID) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest("a deposit id is required")
	}
	d, err := scanDeposit(s.pool.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE deposit_id = $1::uuid`, depositID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Deposit{}, billing.ErrDepositNotFound(depositID)
	}
	if err != nil {
		if isInvalidUUID(err) {
			// A malformed id is a client error, not a 500. Answering 404 also
			// avoids telling a caller that its id was syntactically wrong versus
			// merely unknown.
			return billing.Deposit{}, billing.ErrDepositNotFound(depositID)
		}
		return billing.Deposit{}, billing.ErrInternal("read deposit", err)
	}
	return d, nil
}

// ReadDepositByCheckoutSession resolves a deposit through the UNIQUE session id.
//
// This is the AUTHORITATIVE resolution the settlement command uses. The
// metadata on a Stripe object is only ever a cross-check: metadata is
// caller-writable and, in the donor's case, was the identity index — which
// forced query escaping and a case-sensitivity re-check to defend. Resolving
// through our own unique column has neither problem.
func (s *Store) ReadDepositByCheckoutSession(ctx context.Context, provider billing.ProviderName, sessionID string) (billing.Deposit, error) {
	if strings.TrimSpace(sessionID) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest("a checkout session id is required")
	}
	if !provider.Valid() {
		return billing.Deposit{}, billing.ErrInvalidRequest("a provider is required to look a session up (MP-2)")
	}
	// (provider, id), never id alone (MP-2).
	d, err := scanDeposit(s.pool.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE provider = $1 AND stripe_checkout_session_id = $2`,
		string(provider), sessionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Deposit{}, billing.ErrDepositNotFound("for checkout session " + sessionID)
	}
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("read deposit by session", err)
	}
	return d, nil
}

// ReadDepositByPaymentIntent resolves a deposit through the UNIQUE payment
// intent id. Needed because a `payment_intent.*` event carries no session.
func (s *Store) ReadDepositByPaymentIntent(ctx context.Context, provider billing.ProviderName, intentID string) (billing.Deposit, error) {
	if !provider.Valid() {
		return billing.Deposit{}, billing.ErrInvalidRequest("a provider is required to look an intent up (MP-2)")
	}
	if strings.TrimSpace(intentID) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest("a payment intent id is required")
	}
	d, err := scanDeposit(s.pool.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE provider = $1 AND stripe_payment_intent_id = $2`,
		string(provider), intentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Deposit{}, billing.ErrDepositNotFound("for payment intent " + intentID)
	}
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("read deposit by payment intent", err)
	}
	return d, nil
}

// AdvanceDeposit applies a monotone transition and stamps provider ids.
//
// The monotone predicate lives in the WHERE clause as well as in the trigger,
// and the duplication is the design. The trigger RAISEs, which aborts the
// transaction — correct for a bug, wrong for the ordinary case of a stale
// webhook arriving after a newer one, which is not an error and happens
// constantly. The predicate makes that case a zero-row update the caller reads
// as "already past this", while the trigger stays as the guarantee no code path
// can bypass.
func (s *Store) AdvanceDeposit(ctx context.Context, cmd billing.AdvanceDepositCommand) (billing.Deposit, error) {
	if !cmd.To.Valid() {
		return billing.Deposit{}, billing.ErrInvalidRequest("unknown target payment status " + string(cmd.To))
	}
	if cmd.To == billing.PaymentSucceeded {
		// SUCCEEDED is reachable ONLY through the settlement command, because
		// the schema's `deposits_succeeded_iff_credited` makes "the provider
		// paid and no wallet was credited" unrepresentable — that pair is money
		// Stripe holds that nobody has.
		//
		// Refused HERE rather than left to the CHECK, because a CHECK violation
		// aborts the whole transaction and surfaces as a driver error a caller has
		// to interpret. This names the rule and the alternative.
		return billing.Deposit{}, billing.ErrInternal(
			"deposit "+cmd.DepositID+" cannot be advanced to SUCCEEDED by a status write: a settled "+
				"payment is recorded by the settlement command, which credits the ledger in the same "+
				"transaction (deposits_succeeded_iff_credited)", nil)
	}
	now := cmd.Now
	if now.IsZero() {
		now = s.now()
	}
	d, err := scanDeposit(s.pool.QueryRow(ctx, `
UPDATE deposits SET
  payment_status = $2,
  -- The failure reason is CLEARED on any move to a non-failure status, and this
  -- is load-bearing rather than tidy.
  --
  -- deposits_failure_reason only permits a failure code alongside a FAILED or
  -- CANCELLED status, so carrying a stale one into SUCCEEDED aborts the whole
  -- statement on a CHECK violation. The transition that hits it is the one the
  -- rank ordering exists to PERMIT: a card is declined, the customer retries,
  -- the retry settles. Keeping the code would have refused that credit forever
  -- — the customer charged, no credit issued, and no retry able to recover
  -- because the payload never changes.
  payment_failure_code = CASE WHEN $2 IN ('FAILED','CANCELLED')
    THEN coalesce(nullif($3,''), payment_failure_code) ELSE NULL END,
  payment_failure_message = CASE WHEN $2 IN ('FAILED','CANCELLED')
    THEN coalesce(nullif($4,''), payment_failure_message) ELSE NULL END,
  stripe_customer_id             = coalesce(stripe_customer_id, nullif($5,'')),
  stripe_checkout_session_id     = coalesce(stripe_checkout_session_id, nullif($6,'')),
  stripe_payment_intent_id       = coalesce(stripe_payment_intent_id, nullif($7,'')),
  -- No charge or balance-transaction id: those belong to a VERIFIED settled
  -- payment and are bound only by SettleDeposit. See AdvanceDepositCommand.
  -- payment_status_at is deliberately NOT set here either. The guard trigger owns
  -- it (greatest(previous, clock_timestamp()) on a real transition, untouched on
  -- a no-op), so there is exactly one writer and no way for a losing racer to
  -- stamp it backwards.
  -- ClearPark (AdvanceDepositCommand): lifted only on evidence — an operator's
  -- verified candidate intent being bound, or the provider's own terminal verdict.
  parked_at   = CASE WHEN $10::boolean THEN NULL ELSE parked_at END,
  park_reason = CASE WHEN $10::boolean THEN NULL ELSE park_reason END,
  last_reconciled_at = $8
WHERE deposit_id = $1::uuid
  -- The monotone rule, mirroring billing.CanTransition and the trigger.
  AND (payment_status = $2
       OR billing_payment_status_rank($2) > billing_payment_status_rank(payment_status)
       OR (billing_payment_status_rank($2) = 2 AND billing_payment_status_rank(payment_status) = 2))
  -- The optional compare-and-set. An empty $9 means the caller did not ask
  -- for one.
  AND ($9 = '' OR payment_status = $9)
  -- PaymentIDMustAgree (AdvanceDepositCommand): the bind is atomic with the
  -- rest of the update, so a candidate that loses to an intent bound first
  -- changes nothing — the coalesce above would otherwise keep the first id
  -- while the status and the park still moved.
  AND (NOT $11::boolean OR stripe_payment_intent_id IS NULL OR stripe_payment_intent_id = nullif($7,''))
RETURNING `+depositColumns,
		cmd.DepositID, string(cmd.To), cmd.FailureCode, cmd.FailureMessage,
		cmd.ProviderCustomerID, cmd.ProviderSessionID, cmd.ProviderPaymentID,
		now, string(cmd.From), cmd.ClearPark, cmd.PaymentIDMustAgree))
	if errors.Is(err, pgx.ErrNoRows) {
		// Zero rows means either "no such deposit" or "the transition was
		// refused". They are distinguished by reading the row, so the caller gets
		// the truthful state rather than a bare conflict — the same choice the
		// authorization protocol makes for a terminal mismatch (AZ-14).
		current, rerr := s.ReadDeposit(ctx, cmd.DepositID)
		if rerr != nil {
			return billing.Deposit{}, rerr
		}
		if cmd.PaymentIDMustAgree && current.ProviderPaymentID != "" && current.ProviderPaymentID != cmd.ProviderPaymentID {
			// Bound elsewhere: nothing was written. Two verified intents for one
			// deposit may be two payments, and the one this row does not carry has
			// to be found and refunded by hand, never silently forgotten
			// (B3-provenance, the same rule the session path applies).
			return current, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "payment intent " + cmd.ProviderPaymentID + " verified as deposit " + cmd.DepositID + "'s, but the deposit is bound to " +
					"payment intent " + current.ProviderPaymentID + ", which was accepted first. Two verified intents for one " +
					"deposit means either two payments, of which we would be crediting one, or one payment reachable two " +
					"ways; find " + cmd.ProviderPaymentID + " at the provider and refund it if it was paid. Nothing was changed.",
				Rule: "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		return current, billing.ErrDepositTransition(cmd.DepositID, current.PaymentStatus, cmd.To)
	}
	if err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	return d, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// The settlement effect
// ─────────────────────────────────────────────────────────────────────────────

// SettleDeposit is the settlement command's effect: credit the ledger and stamp
// the deposit, in ONE transaction.
//
// Everything it credits comes from the deposit ROW, read under the wallet lock —
// the principal from the immutable quote, the lot terms from the snapshot taken
// at CREATED. Nothing comes from the caller's evidence, which is recorded and
// compared but never used as an amount. That is AT-37f's reasoning applied here:
// a caller that can supply the credited figure can supply a different one, and
// verifying against the quote is pointless if the credit then uses the caller's
// number.
//
// The lot terms specifically must come from the snapshot rather than from `now`:
// a webhook redelivered three days later must mint a lot with the 24h refund
// window the customer was quoted, not one measured from the redelivery.
func (s *Store) SettleDeposit(ctx context.Context, cmd billing.SettleDepositCommand) (billing.SettleDepositResult, error) {
	if strings.TrimSpace(cmd.DepositID) == "" {
		return billing.SettleDepositResult{}, billing.ErrInvalidRequest("a deposit id is required")
	}
	// Read outside the lock only to learn WHICH wallet to lock. Everything the
	// arithmetic depends on is re-read inside it.
	head, err := s.ReadDeposit(ctx, cmd.DepositID)
	if err != nil {
		return billing.SettleDepositResult{}, err
	}

	var out billing.SettleDepositResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		dep, derr := scanDeposit(t.tx.QueryRow(ctx,
			`SELECT `+depositColumns+` FROM deposits WHERE deposit_id = $1::uuid FOR UPDATE`, cmd.DepositID))
		if derr != nil {
			return billing.ErrInternal("lock deposit", derr)
		}
		if dep.WalletID != t.wallet.WalletID {
			// Unreachable through the composite FK, asserted because the
			// consequence would be crediting one subject for another's payment.
			return billing.ErrInvariant("BS-8",
				"deposit "+dep.DepositID+" names a different wallet than the locked one")
		}

		// PROVENANCE, re-checked against the row we just locked.
		//
		// Every caller compares the same thing before getting here, and every one
		// of those comparisons is against a view of the deposit read BEFORE the
		// lock. That is exactly one race wide, and the race is reachable by two
		// operators recovering the same parked deposit at once: both read it
		// unbound, both verify their own paid session's product binding, the first
		// settles and binds its session, and the second arrives here holding a view
		// in which nothing was bound. Its credit is then a duplicate, and the
		// duplicate branch used to validate the quote and the debt split — neither
		// of which mentions provider objects — and report success.
		//
		// The result was the worst possible answer to the second operator: a
		// "recovered" verdict for a session that was never bound and whose money
		// was never accounted for. Two real payments existed and the system claimed
		// one of them twice. This is the whole class of defect the PR exists to
		// close, so the last comparison has to happen where nothing can pass it:
		// under the lock, before the credit, before the stamp, and before the
		// late-id fill that would otherwise write the loser's charge onto the
		// winner's deposit.
		if perr := dep.ProvenanceConflict(cmd.Verified); perr != nil {
			return perr
		}

		credit, cerr := t.applyDepositCredit(ctx, CreditDepositCommand{
			SubjectID:       dep.SubjectID,
			DepositID:       dep.DepositID,
			Principal:       dep.Quote.PrincipalAmount,
			ExpiresAt:       dep.CreditExpiresAt,
			RefundableUntil: dep.CreditRefundableUntil,
			Now:             t.now,
		})
		if cerr != nil {
			return cerr
		}
		out.DebtRepaid, out.Spendable = credit.DebtRepaid, credit.Spendable
		out.GrantID, out.Duplicate = credit.GrantID, credit.Duplicate

		// LG-11's split must ACCOUNT FOR THE WHOLE PRINCIPAL, asserted before
		// anything is stamped.
		//
		// The two halves are what the customer's money became: debt repaid plus
		// spendable credit. If they do not add up to the quoted principal, some
		// part of a payment went nowhere — and every downstream check would still
		// pass, because each half is individually bounded and the deposit row is
		// about to record a figure that agrees with the quote regardless. That is
		// the shape of a discrepancy nobody finds: the wallet balances, the deposit
		// balances, and the customer is short.
		//
		// Checked here rather than trusted from `applyDepositCredit` because this
		// is the transaction that commits both, and an assertion inside the
		// operation it is checking is an assertion about itself.
		split, serr := money.Add(credit.DebtRepaid, credit.Spendable)
		if serr != nil {
			return billing.ErrInternal("deposit "+dep.DepositID+" credit split overflowed", serr)
		}
		if split != dep.Quote.PrincipalAmount {
			return billing.ErrInvariant("LG-11",
				"deposit "+dep.DepositID+" credit split "+credit.DebtRepaid.String()+" repaid + "+
					credit.Spendable.String()+" spendable = "+split.String()+
					", which is not the quoted principal "+dep.Quote.PrincipalAmount.String())
		}

		// The row stamp. Conditional on `credited_principal = 0` so a replay
		// writes nothing here either — the trigger would RAISE on a second
		// stamp, and a RAISE would abort a transaction that is otherwise a
		// correct no-op.
		//
		// This is the crash-between-claim-and-effect story in one statement: the
		// credit and the stamp share this transaction, so there is no window in
		// which the ledger holds money the deposit denies.
		var grantArg any
		if credit.GrantID != "" {
			grantArg = credit.GrantID
		}
		tag, uerr := t.tx.Exec(ctx, `
UPDATE deposits SET
  payment_status     = 'SUCCEEDED',
  -- Any earlier failure reason is CLEARED. A settled payment may well have
  -- failed first — a declined card, then a successful retry — and
  -- deposits_failure_reason forbids a failure code beside a SUCCEEDED status,
  -- so leaving it would abort this transaction and refuse a credit for money
  -- the customer has already paid.
  payment_failure_code    = NULL,
  payment_failure_message = NULL,
  credited_principal = $2::numeric,
  debt_repaid_amount = $3::numeric,
  grant_id           = $4::uuid,
  credited_at        = $5,
  -- The park is cleared HERE, in the same statement as the credit, and it has to
  -- be: deposits_park_not_credited forbids a parked deposit from carrying a
  -- credited principal, so a settlement that left the park behind would abort.
  --
  -- That constraint is doing real work rather than being worked around. It makes
  -- "the operator's evidence was good" and "the park is over" the same event, so
  -- there is no window in which a deposit is credited and still queued for a
  -- human — and no way to leave the parked state except by accounting for the
  -- money.
  parked_at          = NULL,
  park_reason        = NULL,
  stripe_customer_id            = coalesce(stripe_customer_id, nullif($6,'')),
  stripe_checkout_session_id    = coalesce(stripe_checkout_session_id, nullif($7,'')),
  stripe_payment_intent_id      = coalesce(stripe_payment_intent_id, nullif($8,'')),
  stripe_charge_id              = coalesce(stripe_charge_id, nullif($9,'')),
  stripe_balance_transaction_id = coalesce(stripe_balance_transaction_id, nullif($10,'')),
  -- P2: the receipt facts, from the verified charge. Write-once like the ids.
  stripe_receipt_url = coalesce(stripe_receipt_url, nullif($11,'')),
  card_brand         = coalesce(card_brand, nullif($12,'')),
  card_last4         = coalesce(card_last4, nullif($13,'')),
  last_reconciled_at = $5,
  last_error         = NULL
WHERE deposit_id = $1::uuid AND credited_principal = 0`,
			dep.DepositID,
			dep.Quote.PrincipalAmount.String(), credit.DebtRepaid.String(), grantArg, t.now,
			cmd.Verified.CustomerID, cmd.Verified.CheckoutSessionID, cmd.Verified.PaymentIntentID,
			cmd.Verified.ChargeID, cmd.Verified.BalanceTransactionID,
			cmd.Verified.ReceiptURL, cmd.Verified.CardBrand, cmd.Verified.CardLast4)
		if uerr != nil {
			return translateCommitError(uerr)
		}
		if tag.RowsAffected() == 0 && !credit.Duplicate {
			// The ledger says this deposit was NOT credited before, and the row
			// says it was. That is the one combination the shared transaction
			// makes impossible, so it means the invariant is already broken.
			return billing.ErrInvariant("LG-9",
				"deposit "+dep.DepositID+" is marked credited but has no ledger effect")
		}
		// A replay still needs to stamp any provider id that arrived late (the
		// balance-transaction id typically does — it exists only once the charge
		// settles). The columns are write-once in the trigger, so this fills gaps
		// and never overwrites.
		if tag.RowsAffected() == 0 {
			if _, ferr := t.tx.Exec(ctx, `
UPDATE deposits SET
  stripe_charge_id              = coalesce(stripe_charge_id, nullif($2,'')),
  stripe_balance_transaction_id = coalesce(stripe_balance_transaction_id, nullif($3,'')),
  stripe_receipt_url = coalesce(stripe_receipt_url, nullif($5,'')),
  card_brand         = coalesce(card_brand, nullif($6,'')),
  card_last4         = coalesce(card_last4, nullif($7,'')),
  last_reconciled_at = $4
WHERE deposit_id = $1::uuid`,
				dep.DepositID, cmd.Verified.ChargeID, cmd.Verified.BalanceTransactionID, t.now,
				cmd.Verified.ReceiptURL, cmd.Verified.CardBrand, cmd.Verified.CardLast4); ferr != nil {
				return translateCommitError(ferr)
			}
		}
		final, ferr := scanDeposit(t.tx.QueryRow(ctx,
			`SELECT `+depositColumns+` FROM deposits WHERE deposit_id = $1::uuid`, cmd.DepositID))
		if ferr != nil {
			return billing.ErrInternal("re-read settled deposit", ferr)
		}
		// A DUPLICATE is a success only if the stored figures are the ones this
		// call would have written.
		//
		// The zero-row branch above is the exactly-once guarantee surfacing, and
		// until now it was taken on trust: the row said "already credited" and the
		// call returned success without ever looking at WHAT was credited. So a row
		// carrying a principal that disagreed with its own quote, or a debt split
		// that disagreed with the ledger's, would be reported as a clean replay
		// forever — which is precisely how a discrepancy survives every subsequent
		// retry, every dashboard and every invariant checker that looks at one side
		// only.
		//
		// Both comparisons matter and they catch different things. Against the
		// QUOTE: the row's credited principal must be the amount the customer was
		// quoted (the schema now pins this too, but a CHECK cannot say which
		// direction was wrong when it fires). Against the LEDGER's split: the
		// stored `debt_repaid_amount` is LG-23's authoritative snapshot that B4b's
		// refund eligibility reads, so a stored value that disagrees with what the
		// ledger actually repaid would silently change whether a refund is allowed.
		//
		// It fails the transaction rather than logging. A settlement that cannot
		// confirm its own prior effect must not report success: the caller's next
		// move is either a retry (harmless, the effect is unique) or an operator
		// looking at a paged alert, and both are better than a false 200.
		if tag.RowsAffected() == 0 {
			if final.CreditedPrincipal != final.Quote.PrincipalAmount {
				return billing.ErrInvariant("LG-9",
					"deposit "+dep.DepositID+" was already credited "+final.CreditedPrincipal.String()+
						", which is not its quoted principal "+final.Quote.PrincipalAmount.String()+
						"; refusing to report a settlement that cannot confirm its own effect")
			}
			if final.DebtRepaidAmount != credit.DebtRepaid {
				return billing.ErrInvariant("LG-23",
					"deposit "+dep.DepositID+" records "+final.DebtRepaidAmount.String()+
						" of debt repaid but the ledger's split for this credit is "+
						credit.DebtRepaid.String()+"; the refund-eligibility snapshot and the "+
						"ledger disagree")
			}
		}
		out.Deposit = final
		return nil
	})
	if err != nil {
		return billing.SettleDepositResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// The reconcile sweep's queries
// ─────────────────────────────────────────────────────────────────────────────

// ListNonterminalDeposits is both sweeps in one query.
//
// `DueBefore` zero is the FULL sweep — every nonterminal deposit regardless of
// its backoff — and a non-zero value is the short, responsive scan. Plan §5 B3
// asks for both, and the reason to keep them one query is that a bug in the
// eligibility predicate would otherwise have to be found twice.
//
// The name is now half a lie: with `NegativeTerminalSince` set it also returns
// deposits that ARE terminal, inside the late-settlement grace window. It keeps
// the name because it keeps the job — "what does the sweep still have to ask the
// provider about" — and splitting it into two queries would put the eligibility
// rule in two places, which is the thing the paragraph above refuses.
func (s *Store) ListNonterminalDeposits(ctx context.Context, q billing.DepositSweepQuery) ([]billing.Deposit, error) {
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	// The ordering is chosen by the caller because the two callers want opposite
	// things, and a per-deposit exponential backoff makes them opposed rather
	// than merely different: the oldest deposit has failed the most times, so it
	// has the LARGEST next_reconcile_at and sorts LAST in sweep order.
	//
	// Both branches are constant strings selected by a boolean — no caller-
	// supplied SQL reaches the ORDER BY.
	order := `ORDER BY next_reconcile_at ASC, created_at ASC`
	if q.OldestFirst {
		order = `ORDER BY created_at ASC, deposit_id ASC`
	}
	rows, err := s.pool.Query(ctx, `
SELECT `+depositColumns+`
FROM deposits
WHERE manually_closed_at IS NULL
  -- Parked deposits are out of every AUTOMATIC path: the machine already
  -- admitted it has no safe action left, so visiting them again re-makes the
  -- same unsafe decision and re-fires the same alert. The ops listing passes
  -- true, because a parked deposit an operator cannot see is one nobody will
  -- ever resolve.
  AND ($7::boolean OR parked_at IS NULL)
  AND (
    -- The nonterminal set: the provider has not had its last word.
    (payment_status NOT IN ('SUCCEEDED','FAILED','CANCELLED')
     AND ($1::timestamptz IS NULL OR next_reconcile_at <= $1))
    -- The GRACE set: the provider refused, recently, and nothing was credited.
    --
    -- The monotone rank permits FAILED/CANCELLED -> SUCCEEDED because a declined
    -- card can be retried and an expired session can settle through an async
    -- method. Before this disjunct existed, the only thing that could act on
    -- that permission was a webhook — so a lost success notification after an
    -- out-of-order failure meant Stripe had the money and no process would ever
    -- ask again.
    --
    -- Unlike the branch above, this one ALWAYS respects next_reconcile_at,
    -- including in a full sweep. A full sweep that ignored it would re-read
    -- every failed payment on every pass, and the cost of the window would then
    -- scale with the number of declined cards rather than with the number of
    -- live payments.
    OR ($5::timestamptz IS NOT NULL
        AND payment_status IN ('FAILED','CANCELLED')
        AND credited_principal = 0
        AND payment_status_at >= $5
        AND ($6::timestamptz IS NULL OR next_reconcile_at <= $6))
  )
  AND ($2::timestamptz IS NULL OR created_at >= $2)
  -- The age cutoff, in SQL and therefore BEFORE the limit. Applied in Go
  -- afterwards it would filter rows the limit had already discarded, so
  -- "show me everything older than six hours" over a backlog of young
  -- deposits answered with an empty list — which reads as "nothing is stuck".
  AND ($3::timestamptz IS NULL OR created_at <= $3)
`+order+`
LIMIT $4`, nullTime(q.DueBefore), nullTime(q.CreatedAfter), nullTime(q.CreatedBefore), limit,
		nullTime(q.NegativeTerminalSince), nullTime(q.Now), q.IncludeParked)
	if err != nil {
		return nil, billing.ErrInternal("list nonterminal deposits", err)
	}
	defer rows.Close()
	var out []billing.Deposit
	for rows.Next() {
		d, serr := scanDeposit(rows)
		if serr != nil {
			return nil, billing.ErrInternal("scan nonterminal deposit", serr)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDepositsBySubject is the caller-facing purchase history.
//
// Every predicate here is the subject's. There is no state filter, no age
// filter and no ordering choice: a customer's history is all of it, newest
// first, and the one thing a caller may vary is how much of it arrives at a
// time. That is not a smaller version of the ops query — the ops query selects
// on what the SWEEP still owes the provider, which is the complement of a
// completed purchase.
//
// The subject goes in as a bound parameter and is the FIRST predicate, so
// idx_deposits_org (org_public_id, created_at DESC) serves the scan and no plan
// exists in which a page is assembled from rows another org owns and then
// filtered. `deposit_id` breaks ties inside a timestamp because created_at is
// not unique, and a keyset whose tail is ambiguous repeats or skips a row.
func (s *Store) ListDepositsBySubject(ctx context.Context, q billing.DepositHistoryQuery) ([]billing.Deposit, error) {
	subject := strings.TrimSpace(q.SubjectID)
	if subject == "" {
		// Not a 500 and not an empty list: an unscoped history query is a caller
		// bug that must never be answered, because the answer would be every
		// org's purchases.
		return nil, billing.ErrInvalidRequest("a subject is required to list deposits")
	}
	limit := q.PageSize()

	var cursorAt any
	var cursorID any
	if !q.Before.IsZero() && strings.TrimSpace(q.BeforeID) != "" {
		cursorAt = q.Before
		cursorID = strings.TrimSpace(q.BeforeID)
	}

	rows, err := s.pool.Query(ctx, `
SELECT `+depositColumns+`
FROM deposits
WHERE org_public_id = $1
  AND ($2::timestamptz IS NULL
       OR (created_at, deposit_id) < ($2::timestamptz, $3::uuid))
ORDER BY created_at DESC, deposit_id DESC
LIMIT $4`, subject, cursorAt, cursorID, limit)
	if err != nil {
		if isInvalidUUID(err) {
			// A malformed cursor is the caller's, and rejecting it beats silently
			// restarting the page from the newest row — which reads as "your
			// history repeated itself".
			return nil, billing.ErrInvalidRequest("the deposit history cursor is not a deposit id")
		}
		return nil, billing.ErrInternal("list deposits by subject", err)
	}
	defer rows.Close()

	out := make([]billing.Deposit, 0, limit)
	for rows.Next() {
		d, serr := scanDeposit(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RecordReconcileOutcome advances the per-deposit backoff.
//
// It writes `last_error` even on success (as NULL), so a deposit that recovered
// does not keep displaying the failure that is no longer happening.
func (s *Store) RecordReconcileOutcome(ctx context.Context, depositID string, attempts int, nextAt time.Time, lastErr string) error {
	if _, err := s.pool.Exec(ctx, `
UPDATE deposits SET
  reconcile_attempts = $2,
  next_reconcile_at  = $3,
  last_reconciled_at = now(),
  last_error         = nullif($4,'')
WHERE deposit_id = $1::uuid`, depositID, attempts, nextAt, lastErr); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// CloseDepositManually is the audited operator verdict.
//
// It refuses a CREDITED deposit. A credited deposit is already resolved, and
// letting an operator "close" one would put a human note on a settled payment
// and stop a sweep that had nothing left to do — the confusing outcome, not the
// dangerous one, but there is no reason to permit it.
//
// It does NOT touch `payment_status`: the status keeps recording the provider's
// last word.
func (s *Store) CloseDepositManually(ctx context.Context, cmd billing.CloseDepositCommand) (billing.Deposit, error) {
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest("a manual close requires an actor and a reason")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("begin manual close", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	d, err := scanDeposit(tx.QueryRow(ctx, `
UPDATE deposits SET
  manually_closed_at  = $2,
  manual_close_reason = $3,
  manual_close_actor  = $4
WHERE deposit_id = $1::uuid
  AND manually_closed_at IS NULL
  AND credited_principal = 0
RETURNING `+depositColumns, cmd.DepositID, cmd.Now, cmd.Reason, cmd.Actor))
	if errors.Is(err, pgx.ErrNoRows) {
		current, rerr := s.ReadDeposit(ctx, cmd.DepositID)
		if rerr != nil {
			return billing.Deposit{}, rerr
		}
		return current, &billing.ProtocolError{
			Code: billing.CodeDepositTerminal, Status: http.StatusConflict,
			Message: "deposit " + cmd.DepositID + " cannot be closed manually: it is " +
				current.DisplayStatus(),
			Alert: billingcontract.AlertWarn,
		}
	}
	if err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, on_behalf_of)
VALUES ('deposit_manual_close', $1, $2, $3, $4::jsonb, $5)`,
		cmd.DepositID, cmd.Actor, cmd.Reason,
		mustJSON(map[string]any{
			"payment_status":     string(d.PaymentStatus),
			"reconcile_attempts": d.ReconcileAttempts,
			"last_error":         d.LastError,
		}), nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	committed = true
	return d, nil
}

// ParkDeposit takes a deposit out of every automatic path.
//
// The `parked_at IS NULL` predicate makes the write happen ONCE: the caller
// learns whether THIS call parked it, so the page fires when the state is
// entered rather than on every sweep that rediscovers it. That distinction is
// the whole point of parking being a state — the previous behaviour (refuse,
// log, leave it in the queue) alerted every fifteen minutes about a condition
// only a human could change, which is how an alert stops being read.
func (s *Store) ParkDeposit(ctx context.Context, cmd billing.ParkDepositCommand) (billing.Deposit, bool, error) {
	if strings.TrimSpace(cmd.Reason) == "" {
		return billing.Deposit{}, false, billing.ErrInvalidRequest("a park requires a reason")
	}
	d, err := scanDeposit(s.pool.QueryRow(ctx, `
UPDATE deposits SET
  parked_at   = $2,
  park_reason = $3,
  last_error  = $3
WHERE deposit_id = $1::uuid
  AND parked_at IS NULL
  -- A credited deposit is resolved; there is nothing for an operator to decide
  -- and the CHECK would refuse the row anyway.
  AND credited_principal = 0
RETURNING `+depositColumns, cmd.DepositID, cmd.Now, truncateError(cmd.Reason)))
	if errors.Is(err, pgx.ErrNoRows) {
		current, rerr := s.ReadDeposit(ctx, cmd.DepositID)
		if rerr != nil {
			return billing.Deposit{}, false, rerr
		}
		// Already parked, or credited in the meantime. Neither is an error: the
		// first is the ordinary second visit, the second is the happy ending.
		return current, false, nil
	}
	if err != nil {
		return billing.Deposit{}, false, translateCommitError(err)
	}
	return d, true, nil
}

// RecordOperatorReconcile audits the operator's re-read REQUEST.
//
// It writes the audit row and nothing else. It deliberately does NOT un-park,
// because every automatic park
// happens to a deposit with no recorded checkout session, so un-parking to
// attempt a read would refuse for exactly the reason the deposit was parked and
// then hand the row back to a sweep that re-parks and re-pages it — an operator
// action that changes nothing except the alert count.
//
// The park is left in place until the EVIDENCE changes. The only thing that can
// change it is a verified provider session, and the settlement binds that
// session, clears the park and credits the ledger in one transaction — so the
// deposit either leaves the parked state with its money accounted for, or does
// not leave it at all.
//
// The audit is written BEFORE the provider is asked, so a failed attempt — a
// mistyped session id, somebody else's payment offered by mistake — is on record
// too. On this verb the failures are the interesting half.
func (s *Store) RecordOperatorReconcile(ctx context.Context, cmd billing.OperatorReconcileCommand) (billing.Deposit, error) {
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest(
			"an operator reconcile requires an actor and a reason")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("begin operator reconcile", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	dep, derr := scanDeposit(tx.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE deposit_id = $1::uuid`, cmd.DepositID))
	if errors.Is(derr, pgx.ErrNoRows) {
		return billing.Deposit{}, billing.ErrDepositNotFound(cmd.DepositID)
	}
	if derr != nil {
		if isInvalidUUID(derr) {
			return billing.Deposit{}, billing.ErrDepositNotFound(cmd.DepositID)
		}
		return billing.Deposit{}, billing.ErrInternal("read deposit for operator reconcile", derr)
	}
	if dep.ManuallyClosedAt != nil {
		return dep, &billing.ProtocolError{
			Code: billing.CodeDepositTerminal, Status: http.StatusConflict,
			Message: "deposit " + cmd.DepositID + " was closed by an operator; a closed deposit is " +
				"a finished one, and re-opening it is a decision this verb does not make",
			Alert: billingcontract.AlertWarn,
		}
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, on_behalf_of)
VALUES ('deposit_reconcile', $1, $2, $3, $4::jsonb, $5)`,
		cmd.DepositID, cmd.Actor, cmd.Reason,
		mustJSON(map[string]any{
			"payment_status":       string(dep.PaymentStatus),
			"parked":               dep.ParkedAt != nil,
			"park_reason":          dep.ParkReason,
			"bound_session_id":     dep.ProviderSessionID,
			"candidate_session_id": cmd.CandidateSessionID,
			"bound_payment_id":     dep.ProviderPaymentID,
			"candidate_payment_id": cmd.CandidatePaymentIntentID,
			"reconcile_attempts":   dep.ReconcileAttempts,
			"credited_principal":   dep.CreditedPrincipal.String(),
		}), nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.Deposit{}, translateCommitError(err)
	}
	committed = true
	return dep, nil
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// isInvalidUUID reports whether a pgx error is Postgres's malformed-uuid
// complaint (SQLSTATE 22P02, invalid_text_representation).
func isInvalidUUID(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22P02"
}
