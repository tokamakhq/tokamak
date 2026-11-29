package ledger

// Saved cards (plan P2): the projection of a wallet's Stripe payment methods.
//
// Stripe is the authority for whether a card exists; this file adds the two facts
// the provider does not hold for us — which wallet the card belongs to (resolved
// through `wallets.stripe_customer_id`, never through metadata) and which card
// the auto top-up job may charge (`is_default`, at most one per wallet by
// partial unique index).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

const paymentMethodColumns = `payment_method_id::text, wallet_id::text, org_public_id,
	stripe_payment_method_id, brand, last4, exp_month, exp_year, is_default, attached_at, detached_at,
	provider`

func scanPaymentMethod(row pgx.Row) (billing.PaymentMethod, error) {
	var (
		p        billing.PaymentMethod
		provider string
	)
	if err := row.Scan(&p.PaymentMethodID, &p.WalletID, &p.SubjectID,
		&p.ProviderPaymentMethodID, &p.Brand, &p.Last4, &p.ExpMonth, &p.ExpYear,
		&p.IsDefault, &p.AttachedAt, &p.DetachedAt, &provider); err != nil {
		return billing.PaymentMethod{}, err
	}
	pname, ok := billing.ParseProviderName(provider)
	if !ok {
		return billing.PaymentMethod{}, billing.ErrInternal(
			"payment method "+p.PaymentMethodID+" carries unknown provider "+provider, nil)
	}
	p.Provider = pname
	return p, nil
}

// requireProvider refuses an empty or unknown provider on a (provider, id)
// lookup or write (MP-2): the store never guesses which provider an id belongs
// to.
func requireProvider(provider billing.ProviderName, what string) error {
	if provider.Valid() {
		return nil
	}
	return billing.ErrInvalidRequest("a provider is required to address " + what + " (MP-2); got " +
		strconv.Quote(string(provider)))
}

// ReadSubjectByProviderCustomer resolves a provider customer id to OUR subject.
//
// Through the UNIQUE `wallets.stripe_customer_id` column, so the attribution is
// unforgeable in the same way a deposit's is: the id is one we bound, not one
// the payload asserted about itself.
func (s *Store) ReadSubjectByProviderCustomer(ctx context.Context, provider billing.ProviderName, customerID string) (string, error) {
	if strings.TrimSpace(customerID) == "" {
		return "", billing.ErrInvalidRequest("a customer id is required")
	}
	if err := requireProvider(provider, "a customer"); err != nil {
		return "", err
	}
	// Through the (provider, customer) binding we wrote (MP-2). The Stripe
	// mirror column is consulted too during the expand release, for a customer
	// an old replica bound before that schema change's backfill ran on its row.
	var subject string
	err := s.pool.QueryRow(ctx, `
SELECT w.org_public_id
FROM wallets w
WHERE EXISTS (SELECT 1 FROM wallet_provider_customers c
              WHERE c.wallet_id = w.wallet_id AND c.provider = $1 AND c.provider_customer_id = $2)
   OR ($1 = 'stripe' AND w.stripe_customer_id = $2)
LIMIT 1`, string(provider), customerID).Scan(&subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", walletNotFound("customer " + customerID)
	}
	if err != nil {
		return "", billing.ErrInternal("read wallet by customer", err)
	}
	return subject, nil
}

// UpsertPaymentMethod records a card the provider reports. Idempotent on the
// provider id; a repeat refreshes the display facts and reports created=false.
//
// The default promotion is decided under the WALLET LOCK, because two events for
// two cards arriving at once must not both find "no default" and both promote —
// the partial unique index would refuse the second and abort a settlement that
// was otherwise correct.
func (s *Store) UpsertPaymentMethod(ctx context.Context, cmd billing.UpsertPaymentMethodCommand) (billing.PaymentMethod, bool, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.PaymentMethod{}, false, err
	}
	if strings.TrimSpace(cmd.Card.ID) == "" {
		return billing.PaymentMethod{}, false, billing.ErrInvalidRequest("a provider payment method id is required")
	}
	// An adapter names its provider on every card it returns; the app checks it
	// against the adapter that answered (MP-4). Empty is refused, never inferred.
	if err := requireProvider(cmd.Card.Provider, "a payment method"); err != nil {
		return billing.PaymentMethod{}, false, err
	}
	var (
		out     billing.PaymentMethod
		created bool
	)
	_, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		out, created, err = t.upsertPaymentMethod(ctx, cmd)
		return err
	})
	if err != nil {
		return billing.PaymentMethod{}, false, err
	}
	return out, created, nil
}

func (t *txn) upsertPaymentMethod(ctx context.Context, cmd billing.UpsertPaymentMethodCommand) (billing.PaymentMethod, bool, error) {
	makeDefault := false
	if cmd.MakeDefaultIfFirst {
		var hasDefault bool
		if err := t.tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM payment_methods
               WHERE wallet_id = $1::uuid AND is_default AND detached_at IS NULL)`,
			t.wallet.WalletID).Scan(&hasDefault); err != nil {
			return billing.PaymentMethod{}, false, billing.ErrInternal("read default card", err)
		}
		makeDefault = !hasDefault
	}
	// `xmax = 0` is PostgreSQL's own answer to "did this upsert insert": a freshly
	// inserted row has no deleting transaction, an updated one carries the
	// updater's. Read it from the statement rather than inferred afterwards from
	// attached_at equalling this command's clock — two commands in one instant,
	// or a provider that reports the same created time twice, made that
	// inference lie.
	var inserted bool
	err := t.tx.QueryRow(ctx, `
INSERT INTO payment_methods
  (payment_method_id, wallet_id, org_public_id, stripe_payment_method_id,
   brand, last4, exp_month, exp_year, is_default, attached_at, created_at, updated_at, provider)
VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $10, $10, $11)
ON CONFLICT (provider, stripe_payment_method_id) DO UPDATE SET
  brand = excluded.brand, last4 = excluded.last4,
  exp_month = excluded.exp_month, exp_year = excluded.exp_year
WHERE payment_methods.wallet_id = excluded.wallet_id
RETURNING (xmax = 0)`,
		newUUID(), t.wallet.WalletID, t.wallet.OrgPublicID, cmd.Card.ID,
		cmd.Card.Brand, cmd.Card.Last4, cmd.Card.ExpMonth, cmd.Card.ExpYear,
		makeDefault, attachedAt(cmd), string(cmd.Card.Provider)).Scan(&inserted)
	// No row comes back only when the WHERE refused the update.
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return billing.PaymentMethod{}, false, translateCommitError(err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// The provider id exists on ANOTHER wallet. One Stripe payment method
		// belongs to one customer and one customer to one wallet, so this is a
		// provenance conflict of the deposit kind and is refused rather than
		// silently re-pointed.
		return billing.PaymentMethod{}, false, billing.ErrSelfServeConflict(
			"payment method " + cmd.Card.ID + " is recorded on a different wallet")
	}
	pm, err := scanPaymentMethod(t.tx.QueryRow(ctx,
		`SELECT `+paymentMethodColumns+` FROM payment_methods WHERE provider = $1 AND stripe_payment_method_id = $2`,
		string(cmd.Card.Provider), cmd.Card.ID))
	if err != nil {
		return billing.PaymentMethod{}, false, billing.ErrInternal("read upserted payment method", err)
	}
	return pm, inserted, nil
}

func attachedAt(cmd billing.UpsertPaymentMethodCommand) time.Time {
	if !cmd.Card.Created.IsZero() {
		return cmd.Card.Created.UTC()
	}
	return cmd.Now
}

// ListPaymentMethods returns the wallet's ATTACHED cards, oldest first.
func (s *Store) ListPaymentMethods(ctx context.Context, subjectID string) ([]billing.PaymentMethod, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT `+paymentMethodColumns+` FROM payment_methods
WHERE org_public_id = $1 AND detached_at IS NULL
ORDER BY attached_at ASC, payment_method_id ASC`, subjectID)
	if err != nil {
		return nil, billing.ErrInternal("list payment methods", err)
	}
	defer rows.Close()
	out := []billing.PaymentMethod{}
	for rows.Next() {
		pm, serr := scanPaymentMethod(rows)
		if serr != nil {
			return nil, billing.ErrInternal("scan payment method", serr)
		}
		out = append(out, pm)
	}
	return out, rows.Err()
}

// ReadPaymentMethod reads one card the subject owns. A foreign card is the SAME
// 404 as a missing one.
func (s *Store) ReadPaymentMethod(ctx context.Context, subjectID, paymentMethodID string) (billing.PaymentMethod, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.PaymentMethod{}, err
	}
	pm, err := scanPaymentMethod(s.pool.QueryRow(ctx, `
SELECT `+paymentMethodColumns+` FROM payment_methods
WHERE org_public_id = $1 AND payment_method_id = $2::uuid`, subjectID, paymentMethodID))
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return billing.PaymentMethod{}, billing.ErrPaymentMethodNotFound(paymentMethodID)
	}
	if err != nil {
		return billing.PaymentMethod{}, billing.ErrInternal("read payment method", err)
	}
	return pm, nil
}

// SetDefaultPaymentMethod makes one attached card the default, under the wallet
// lock so the partial unique index is never asked to arbitrate a race.
func (s *Store) SetDefaultPaymentMethod(ctx context.Context, subjectID, paymentMethodID string, now time.Time) (billing.PaymentMethod, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.PaymentMethod{}, err
	}
	var out billing.PaymentMethod
	_, err := s.withWallet(ctx, subjectID, func(ctx context.Context, t *txn) error {
		pm, err := scanPaymentMethod(t.tx.QueryRow(ctx, `
SELECT `+paymentMethodColumns+` FROM payment_methods
WHERE wallet_id = $1::uuid AND payment_method_id = $2::uuid FOR UPDATE`, t.wallet.WalletID, paymentMethodID))
		if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
			return billing.ErrPaymentMethodNotFound(paymentMethodID)
		}
		if err != nil {
			return billing.ErrInternal("lock payment method", err)
		}
		if !pm.Attached() {
			return billing.ErrSelfServeConflict("payment method " + paymentMethodID + " is detached")
		}
		if _, err := t.tx.Exec(ctx, `
UPDATE payment_methods SET is_default = false
WHERE wallet_id = $1::uuid AND is_default AND payment_method_id <> $2::uuid`,
			t.wallet.WalletID, paymentMethodID); err != nil {
			return translateCommitError(err)
		}
		if _, err := t.tx.Exec(ctx, `
UPDATE payment_methods SET is_default = true WHERE payment_method_id = $1::uuid`, paymentMethodID); err != nil {
			return translateCommitError(err)
		}
		out, err = scanPaymentMethod(t.tx.QueryRow(ctx,
			`SELECT `+paymentMethodColumns+` FROM payment_methods WHERE payment_method_id = $1::uuid`, paymentMethodID))
		if err != nil {
			return billing.ErrInternal("re-read payment method", err)
		}
		return nil
	})
	if err != nil {
		return billing.PaymentMethod{}, err
	}
	return out, nil
}

// cardLockNamespace serializes the card-configuration writes that must not
// interleave with a provider detach: every [Store.DetachPaymentMethod] of a
// subject, and the [Store.SetAutoTopup] that ENABLES its policy. It is an
// advisory lock, keyed by subject, and deliberately NOT the wallet row lock:
// the detach holds it across the provider's HTTP round trip, and no money
// operation (authorization, settlement, purchase claim, auto top-up claim)
// ever takes it. Lock order is always this lock first, then the wallet row.
const cardLockNamespace = "tokamak_billing:wallet_card_config"

func takeCardLock(ctx context.Context, tx pgx.Tx, subjectID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		cardLockNamespace, subjectID); err != nil {
		return billing.ErrInternal("take card configuration lock", err)
	}
	return nil
}

// withCardLockedWallet is [Store.withWallet] preceded, in the same
// transaction, by the subject's card lock — the fixed lock order.
func (s *Store) withCardLockedWallet(ctx context.Context, subjectID string, fn func(context.Context, *txn) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.ErrInternal("begin transaction", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := takeCardLock(ctx, tx, subjectID); err != nil {
		return err
	}
	if _, err := s.walletIn(ctx, tx, subjectID, fn); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return translateCommitError(err)
	}
	committed = true
	return nil
}

// DetachPaymentMethod marks a card detached, promotes the oldest remaining card
// when the detached one was the default, and REFUSES to detach the only card of
// a wallet whose auto top-up is enabled — a policy that would charge nothing is
// a policy the customer believes is protecting them and is not.
//
// # Three steps, one transaction, and no money lock across the provider call
//
//  1. Under the subject's card lock (cardLockNamespace) the rule is checked
//     against committed state, with NO row lock. Every other writer that could
//     break the rule between here and step 3 is serialized behind the same lock:
//     a second detach of this wallet waits, re-reads, and is refused before the
//     provider hears of it; an auto top-up ENABLE waits and then sees the card
//     gone.
//  2. The provider is asked, still holding only the card lock. The wallet row
//     is NOT locked, so authorizations, settlements and purchase claims for the
//     wallet proceed while the provider answers. Before this split the
//     call ran under `FOR UPDATE` on the wallet and a slow provider stalled the
//     organisation's inference admission for up to the detach timeout.
//  3. The projection is written under the wallet lock, briefly. A provider
//     failure in step 2 returns before anything was written, so the card stays
//     attached (detached_at is write-once and nothing else could undo it).
//
// Recovery is unchanged from the single-lock version: a crash or a failed local
// write AFTER the provider detached leaves the row attached for a card the
// provider no longer holds, and the provider's `payment_method.detached` webhook
// and the next list read's reconcile both mark it detached. Nothing here holds
// state between calls, so a retry simply starts again at step 1.
func (s *Store) DetachPaymentMethod(ctx context.Context, subjectID, paymentMethodID string, now time.Time,
	detach func(ctx context.Context, stripePaymentMethodID string) error) (billing.DetachResult, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.DetachResult{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.DetachResult{}, billing.ErrInternal("begin detach", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := takeCardLock(ctx, tx, subjectID); err != nil {
		return billing.DetachResult{}, err
	}

	// Step 1: the rule, against committed state, under the card lock only.
	var out billing.DetachResult
	pm, err := scanPaymentMethod(tx.QueryRow(ctx, `
SELECT `+paymentMethodColumns+` FROM payment_methods
WHERE org_public_id = $1 AND payment_method_id = $2::uuid`, subjectID, paymentMethodID))
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return billing.DetachResult{}, billing.ErrPaymentMethodNotFound(paymentMethodID)
	}
	if err != nil {
		return billing.DetachResult{}, billing.ErrInternal("read payment method", err)
	}
	if !pm.Attached() {
		// Already detached: idempotent, nothing promoted.
		out.Detached = pm
		return out, nil
	}
	var (
		autoTopup bool
		attached  int
	)
	if err := tx.QueryRow(ctx, `
SELECT w.auto_topup_enabled,
       (SELECT count(*) FROM payment_methods p WHERE p.wallet_id = w.wallet_id AND p.detached_at IS NULL)
FROM wallets w WHERE w.org_public_id = $1`, subjectID).Scan(&autoTopup, &attached); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return billing.DetachResult{}, walletNotFound(subjectID)
		}
		return billing.DetachResult{}, billing.ErrInternal("count attached cards", err)
	}
	if autoTopup && attached <= 1 {
		return billing.DetachResult{}, billing.ErrSelfServeConflict(
			"this is the only saved card and auto top-up is enabled; disable auto top-up " +
				"or add another card before removing it")
	}

	// Step 2: the provider, with no wallet lock held.
	if detach != nil {
		if err := detach(ctx, pm.ProviderPaymentMethodID); err != nil {
			return billing.DetachResult{}, err
		}
	}

	// Step 3: the projection, under the wallet lock. The provider has let the
	// card go, so it is recorded whatever happened meanwhile — the same stance
	// as the webhook's MarkPaymentMethodDetached.
	if _, err := s.walletIn(ctx, tx, subjectID, func(ctx context.Context, t *txn) error {
		cur, err := scanPaymentMethod(t.tx.QueryRow(ctx, `
SELECT `+paymentMethodColumns+` FROM payment_methods
WHERE wallet_id = $1::uuid AND payment_method_id = $2::uuid FOR UPDATE`, t.wallet.WalletID, paymentMethodID))
		if err != nil {
			return billing.ErrInternal("lock payment method", err)
		}
		if !cur.Attached() {
			// The webhook or a list reconcile recorded the detach while the
			// provider call was in flight. The webhook promotes; a reconcile
			// does too now, but make sure: a live auto top-up policy must not
			// be left naming no card.
			out.Detached = cur
			promoted, err := promoteDefaultIfNone(ctx, t)
			out.PromotedDefault = promoted
			return err
		}
		if _, err := t.tx.Exec(ctx, `
UPDATE payment_methods SET detached_at = $2, is_default = false WHERE payment_method_id = $1::uuid`,
			paymentMethodID, now); err != nil {
			return translateCommitError(err)
		}
		out.Detached, err = scanPaymentMethod(t.tx.QueryRow(ctx,
			`SELECT `+paymentMethodColumns+` FROM payment_methods WHERE payment_method_id = $1::uuid`, paymentMethodID))
		if err != nil {
			return billing.ErrInternal("re-read detached payment method", err)
		}
		// The default is judged on the row as it is NOW: a set-default that ran
		// while the provider answered may have moved it onto (or off) this card.
		if !cur.IsDefault {
			return nil
		}
		// The default moved off the wallet; promote the oldest remaining card so a
		// live auto top-up policy still names something to charge.
		next, err := scanPaymentMethod(t.tx.QueryRow(ctx, `
UPDATE payment_methods SET is_default = true
WHERE payment_method_id = (
  SELECT payment_method_id FROM payment_methods
  WHERE wallet_id = $1::uuid AND detached_at IS NULL
  ORDER BY attached_at ASC, payment_method_id ASC LIMIT 1)
RETURNING `+paymentMethodColumns, t.wallet.WalletID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return translateCommitError(err)
		}
		out.PromotedDefault = &next
		return nil
	}); err != nil {
		return billing.DetachResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.DetachResult{}, translateCommitError(err)
	}
	committed = true
	return out, nil
}

// promoteDefaultIfNone makes the oldest attached card the wallet's default
// when no attached card is. It never demotes or reorders an existing choice,
// so it is safe to run after any write that may have detached the default.
func promoteDefaultIfNone(ctx context.Context, t *txn) (*billing.PaymentMethod, error) {
	next, err := scanPaymentMethod(t.tx.QueryRow(ctx, `
UPDATE payment_methods SET is_default = true
WHERE payment_method_id = (
  SELECT payment_method_id FROM payment_methods
  WHERE wallet_id = $1::uuid AND detached_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM payment_methods d WHERE d.wallet_id = $1::uuid AND d.is_default AND d.detached_at IS NULL)
  ORDER BY attached_at ASC, payment_method_id ASC LIMIT 1)
RETURNING `+paymentMethodColumns, t.wallet.WalletID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, translateCommitError(err)
	}
	return &next, nil
}

// MarkPaymentMethodDetached is the webhook's write, by provider id. Idempotent;
// a card this service never recorded is reported as not found without error.
func (s *Store) MarkPaymentMethodDetached(ctx context.Context, provider billing.ProviderName, providerPaymentMethodID string, now time.Time) (billing.PaymentMethod, bool, error) {
	if err := requireProvider(provider, "a payment method"); err != nil {
		return billing.PaymentMethod{}, false, err
	}
	var subject, id string
	err := s.pool.QueryRow(ctx,
		`SELECT org_public_id, payment_method_id::text FROM payment_methods WHERE provider = $1 AND stripe_payment_method_id = $2`,
		string(provider), providerPaymentMethodID).Scan(&subject, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.PaymentMethod{}, false, nil
	}
	if err != nil {
		return billing.PaymentMethod{}, false, billing.ErrInternal("read payment method by provider id", err)
	}
	// The auto top-up last-card rule is NOT applied here: the provider has
	// already detached the card, so refusing to record it would leave the job
	// trying to charge a card that no longer exists. The policy simply has no
	// default until the customer adds one, and the job skips wallets with none.
	var out billing.PaymentMethod
	_, werr := s.withWallet(ctx, subject, func(ctx context.Context, t *txn) error {
		pm, err := scanPaymentMethod(t.tx.QueryRow(ctx, `
UPDATE payment_methods SET detached_at = coalesce(detached_at, $2), is_default = false
WHERE payment_method_id = $1::uuid RETURNING `+paymentMethodColumns, id, now))
		if err != nil {
			return translateCommitError(err)
		}
		out = pm
		if pm.DetachedAt != nil && !pm.DetachedAt.Equal(now) {
			return nil
		}
		_, err = t.tx.Exec(ctx, `
UPDATE payment_methods SET is_default = true
WHERE payment_method_id = (
  SELECT payment_method_id FROM payment_methods
  WHERE wallet_id = $1::uuid AND detached_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM payment_methods d WHERE d.wallet_id = $1::uuid AND d.is_default AND d.detached_at IS NULL)
  ORDER BY attached_at ASC, payment_method_id ASC LIMIT 1)`, t.wallet.WalletID)
		return err
	})
	if werr != nil {
		return billing.PaymentMethod{}, false, werr
	}
	return out, true, nil
}

// ReconcilePaymentMethods makes the table agree with the provider's list.
//
// Cards the provider holds are upserted; cards the provider no longer holds are
// marked detached — but ONLY among `knownBefore`, the attached provider ids the
// caller read from this table before asking the provider. The attached set
// afterwards is returned, so the read that triggered the reconcile answers
// from it.
//
// The snapshot is what makes the detach safe against the webhook. The
// provider's list is read outside the wallet lock (holding a row lock across an
// HTTP call is not something a read path should do), so this sequence is
// ordinary: the list is taken with card A absent, `setup_intent.succeeded`
// drains and upserts A attached, then this transaction runs. Detaching "every
// row not in the list" would detach A — finally, because the guard trigger
// makes detached_at write-once and the upsert's ON CONFLICT never clears it —
// and the card the provider still holds would be invisible here forever, with
// auto top-up silently declining to charge it. A row that was not attached
// when the snapshot was taken is newer than the list and is not this call's to
// judge; the next read reconciles it against a list that has seen it.
func (s *Store) ReconcilePaymentMethods(ctx context.Context, subjectID string, provider billing.ProviderName,
	cards []billing.ProviderPaymentMethod, knownBefore []string, now time.Time) ([]billing.PaymentMethod, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	if err := requireProvider(provider, "a payment method listing"); err != nil {
		return nil, err
	}
	if knownBefore == nil {
		knownBefore = []string{}
	}
	_, err := s.withWallet(ctx, subjectID, func(ctx context.Context, t *txn) error {
		present := make([]string, 0, len(cards))
		for _, c := range cards {
			if c.Provider == "" {
				c.Provider = provider
			}
			if c.Provider != provider {
				// One provider's list reconciles ONE provider's cards (plan §5.8).
				return billing.ErrInvalidRequest("card " + c.ID + " belongs to provider " + string(c.Provider) +
					" and was offered to a " + string(provider) + " reconciliation")
			}
			// PROMOTE HERE TOO, and the reason is a race the webhook cannot win.
			// A reconcile runs on every read of the card list, so a client that
			// polls after confirming a setup intent — which is exactly what the
			// web app does, because the row must never be trusted from the
			// browser — usually creates the row BEFORE `setup_intent.succeeded`
			// drains. The insert above is ON CONFLICT DO UPDATE over the display
			// columns only, so the later webhook (which does pass this flag)
			// cannot repair the flag it did not set. The wallet was then left
			// holding cards with no default, and auto top-up refuses to enable
			// without one — a dead end reachable by simply looking at the page.
			//
			// The store's own test is "does a non-detached default exist", so
			// this is idempotent: it promotes only when there is genuinely no
			// default, and never demotes or reorders an existing choice.
			if _, _, err := t.upsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
				SubjectID: subjectID, Card: c, MakeDefaultIfFirst: true, Now: now,
			}); err != nil {
				return err
			}
			present = append(present, c.ID)
		}
		if _, err := t.tx.Exec(ctx, `
UPDATE payment_methods SET detached_at = $2, is_default = false
WHERE wallet_id = $1::uuid AND detached_at IS NULL
  AND provider = $5
  AND stripe_payment_method_id = ANY($4::text[])
  AND NOT (stripe_payment_method_id = ANY($3::text[]))`,
			t.wallet.WalletID, now, present, knownBefore, string(provider)); err != nil {
			return translateCommitError(err)
		}
		// A card the provider dropped may have been the default (removed in
		// the provider's dashboard, or a detach whose provider call this
		// reconcile overtook); hand the default on, as the webhook does.
		_, err := promoteDefaultIfNone(ctx, t)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.ListPaymentMethods(ctx, subjectID)
}

// ClaimSetupIntent claims (subject, client key). `replayed` is true when the key
// was already claimed, in which case the stored claim is returned.
func (s *Store) ClaimSetupIntent(ctx context.Context, subjectID, clientOpKey string, provider billing.ProviderName,
	stripeIdempotencyKey string, now time.Time) (billing.SetupIntentClaim, bool, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.SetupIntentClaim{}, false, err
	}
	if err := requireProvider(provider, "a setup operation"); err != nil {
		return billing.SetupIntentClaim{}, false, err
	}
	var walletID string
	if err := s.pool.QueryRow(ctx,
		`SELECT wallet_id::text FROM wallets WHERE org_public_id = $1`, subjectID).Scan(&walletID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return billing.SetupIntentClaim{}, false, walletNotFound(subjectID)
		}
		return billing.SetupIntentClaim{}, false, billing.ErrInternal("read wallet for setup intent", err)
	}
	tag, err := s.pool.Exec(ctx, `
INSERT INTO setup_intent_operations
  (org_public_id, wallet_id, client_op_key, stripe_idempotency_key, created_at, updated_at, provider)
VALUES ($1, $2::uuid, $3, $4, $5, $5, $6)
ON CONFLICT (org_public_id, client_op_key) DO NOTHING`,
		subjectID, walletID, clientOpKey, stripeIdempotencyKey, now, string(provider))
	if err != nil {
		return billing.SetupIntentClaim{}, false, translateCommitError(err)
	}
	claim := billing.SetupIntentClaim{SubjectID: subjectID, WalletID: walletID, ClientOpKey: clientOpKey}
	var (
		setupIntentID *string
		request       []byte
		rowProvider   string
	)
	if err := s.pool.QueryRow(ctx, `
SELECT stripe_idempotency_key, stripe_setup_intent_id, provider, provider_request,
       coalesce(provider_idempotency_key_sent,''), attempts, created_at
FROM setup_intent_operations
WHERE org_public_id = $1 AND client_op_key = $2`, subjectID, clientOpKey).Scan(
		&claim.ProviderIdempotencyKey, &setupIntentID, &rowProvider, &request,
		&claim.ProviderIdempotencyKeySent, &claim.Attempts, &claim.CreatedAt); err != nil {
		return billing.SetupIntentClaim{}, false, billing.ErrInternal("read setup intent claim", err)
	}
	pname, ok := billing.ParseProviderName(rowProvider)
	if !ok {
		return billing.SetupIntentClaim{}, false, billing.ErrInternal(
			"setup operation "+clientOpKey+" carries unknown provider "+rowProvider, nil)
	}
	claim.Provider = pname
	claim.ProviderRequest = request
	if setupIntentID != nil {
		claim.SetupIntentID = *setupIntentID
	}
	return claim, tag.RowsAffected() == 0, nil
}

// PersistSetupRequest records the request body and the key as sent, once (MP-10).
// The guard trigger makes both write-once; the same bytes again are a no-op.
func (s *Store) PersistSetupRequest(ctx context.Context, subjectID, clientOpKey string, request []byte, keySent string) error {
	if !json.Valid(request) {
		return billing.ErrInternal("a setup request must be valid JSON", nil)
	}
	// WRITE-ONCE, enforced by the predicate rather than by a coalesce: the update
	// applies only when the columns are empty or already hold these bytes, so a
	// different body for a persisted claim is REFUSED (a retry must present the
	// first attempt's bytes) and a claim that does not exist is not "persisted".
	tag, err := s.pool.Exec(ctx, `
UPDATE setup_intent_operations SET
  provider_request              = $3::jsonb,
  provider_idempotency_key_sent = nullif($4,'')
WHERE org_public_id = $1 AND client_op_key = $2
  AND (provider_request IS NULL OR provider_request = $3::jsonb)
  AND (provider_idempotency_key_sent IS NULL OR provider_idempotency_key_sent = nullif($4,''))`,
		subjectID, clientOpKey, string(request), keySent)
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() == 0 {
		return &billing.ProtocolError{
			Code: billing.CodeOperatorReview, Status: http.StatusConflict,
			Message: "setup " + clientOpKey + " already persisted a different provider request, or does not exist; " +
				"a retry must present the persisted bytes",
			Rule: "MP-10", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	return nil
}

// RecordSetupAttempt counts one provider create presented for the claim.
func (s *Store) RecordSetupAttempt(ctx context.Context, subjectID, clientOpKey string) (int, error) {
	var attempts int
	if err := s.pool.QueryRow(ctx, `
UPDATE setup_intent_operations SET attempts = attempts + 1
WHERE org_public_id = $1 AND client_op_key = $2
RETURNING attempts`, subjectID, clientOpKey).Scan(&attempts); err != nil {
		return 0, translateCommitError(err)
	}
	return attempts, nil
}

// StampSetupIntent records the provider's answer, once.
func (s *Store) StampSetupIntent(ctx context.Context, subjectID, clientOpKey, setupIntentID string) error {
	if _, err := s.pool.Exec(ctx, `
UPDATE setup_intent_operations SET stripe_setup_intent_id = $3
WHERE org_public_id = $1 AND client_op_key = $2 AND stripe_setup_intent_id IS NULL`,
		subjectID, clientOpKey, setupIntentID); err != nil {
		return translateCommitError(err)
	}
	return nil
}
