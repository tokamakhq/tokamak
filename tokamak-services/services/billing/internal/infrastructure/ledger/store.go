// Package ledger is the Postgres implementation of billing.Store.
//
// Everything here is built on ONE primitive, [Store.withWallet]: a single
// transaction that takes the wallet row `FOR UPDATE`, hands a [txn] to the
// operation, re-derives the wallet's materialized aggregates from the rows the
// operation touched, and asserts LG-1 through LG-4 before commit.
//
// LG-20 requires exactly this shape — "all mutations go through a closed set of
// typed operations over ONE wallet-lock + idempotency primitive; there is no
// ad-hoc SQL path into a financial table" — and LG-21 requires the assertion to
// run INSIDE the transaction: the identity is a runtime precondition, not a
// nightly report, so a violation aborts the transaction that would have caused
// it. The alternative the ADR explicitly rules out is one giant SQL function:
// that would put the money algebra in a place no unit test can reach and no
// reviewer can diff against the ADR.
//
// The cost is deliberate and is written down in ADR-0003's Consequences: a hot
// wallet serialises on its lock. That is the trade for never having to
// reconcile a race.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/dbutil"
)

// Store implements billing.Store.
type Store struct {
	pool *pgxpool.Pool
	// retention is AZ-11's policy, validated at construction so an inverted
	// pair cannot reach a request (AZ-I10 requires the rejection at boot).
	retention billing.RetentionPolicy
	// now is injected so tests can pin the clock without sleeping. Money code
	// that reads time.Now() directly cannot be tested for a replay horizon at
	// all.
	now func() time.Time
}

// Config configures the store.
type Config struct {
	DSN       string
	Schema    string
	Retention billing.RetentionPolicy
	// MaxConns bounds the pool. Billing answers admission decisions on the
	// inference hot path, so the pool is sized for concurrency rather than for
	// a background job.
	MaxConns int32
	Now      func() time.Time
}

// Open builds a Store. It fails closed on an invalid retention policy: AZ-I10
// requires lowering tombstone_retention below replay_horizon to be rejected at
// boot, because past that point a reaped tombstone lets a delayed Authorize
// create a new authorization over an operation that was already compensated.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Schema == "" {
		return nil, errors.New("ledger: schema is required")
	}
	if !dbutil.PgIdentRE.MatchString(cfg.Schema) {
		return nil, fmt.Errorf("ledger: invalid postgres identifier %q", cfg.Schema)
	}
	if err := cfg.Retention.Validate(); err != nil {
		return nil, err
	}
	// A pool that could not be bound to the configured schema is REFUSED, never
	// opened unbound. Every statement in this package names its tables
	// unqualified, so an unbound pool would resolve them against `public` — and
	// the money tables that were not there would be created there by the next
	// migration run rather than found.
	bound, berr := dbutil.WithSearchPath(cfg.DSN, cfg.Schema)
	if berr != nil {
		return nil, fmt.Errorf("ledger: %w", berr)
	}
	poolCfg, err := pgxpool.ParseConfig(bound)
	if err != nil {
		return nil, fmt.Errorf("ledger: parse dsn: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("ledger: open pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ledger: ping: %w", err)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Store{pool: pool, retention: cfg.Retention, now: nowFn}, nil
}

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

// Retention exposes the validated policy so the HTTP layer can answer with the
// same horizon the guards used.
func (s *Store) Retention() billing.RetentionPolicy { return s.retention }

// Now exposes the store's injected clock, so a background worker built on this
// store cannot end up sampling a different one. A sweep that read time.Now()
// while the store read a pinned test clock would be untestable for exactly the
// backoff behaviour it exists to implement.
func (s *Store) Now() time.Time { return s.now() }

// CoordinationPool exposes the pool for NON-FINANCIAL coordination state.
//
// It exists for exactly one caller — the `shedlock` lease table, which holds no
// money and is not covered by LG-20's closed set of typed operations. Anything
// that touches `wallets`, `credit_grants`, `ledger_effects`, `debt_*`,
// `credit_authorizations`, `deposits`, `purchase_operations` or `payment_events`
// goes through a typed method on this type instead; LG-20 forbids an ad-hoc SQL
// path into a financial table, and an exported pool is the most convenient
// possible version of one.
func (s *Store) CoordinationPool() *pgxpool.Pool { return s.pool }

// LiveDelegationRevocations returns the jtis of delegation tokens that have
// been revoked and could still verify.
//
// NON-FINANCIAL, like CoordinationPool above: `delegation_revocations` holds no
// money and is not part of LG-20's closed set of typed financial operations. It
// is a typed method rather than another pool export because the caller needs
// one answer, not a connection.
//
// The `expires_at > now()` filter is load-bearing, not tidiness. A jti stops
// mattering once no token carrying it could still verify, and the mint TTL is
// capped at 300 seconds, so this bounds the result to a set small enough for
// the caller to hold in memory and refresh on a timer — which it must, because
// the gateway mints a new jti per request and a per-jti cache would never hit.
func (s *Store) LiveDelegationRevocations(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT jti FROM delegation_revocations WHERE expires_at > now()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var jti string
		if err := rows.Scan(&jti); err != nil {
			return nil, err
		}
		out = append(out, jti)
	}
	return out, rows.Err()
}

// txn is the handle an operation gets inside the wallet lock. It carries the
// transaction and the locked wallet, and it accumulates the aggregate deltas
// the operation caused so [Store.withWallet] can write them once.
//
// Accumulating deltas rather than letting each step UPDATE the wallet is what
// makes the invariant assertion meaningful: the check runs against ONE
// post-image, so a sequence of individually-plausible updates cannot pass by
// being checked between each other's effects.
type txn struct {
	tx     pgx.Tx
	wallet *billing.Wallet
	now    time.Time

	dLedger    money.Amount
	dGrantRem  money.Amount
	dDebt      money.Amount
	dResAuth   money.Amount
	dResRefund money.Amount
	dPurchased money.Amount
	dSpend     money.Amount
	bumpFreeze bool
	// freezeReasonMoved marks a wallet-row write that changed only which hold owns
	// the freeze (B4a). It is dirty WITHOUT being an epoch bump: no lease's answer
	// changes when a still-frozen wallet re-points its reason, but the row was
	// written, so `version` and `updated_at` must move or a cached copy would keep
	// claiming a reason that is no longer true.
	freezeReasonMoved bool
}

// dirty reports whether this transaction moved any wallet aggregate. It is
// enumerated field by field rather than tracked by a flag each mutation has to
// remember to set: a forgotten flag would silently skip the flush and lose a
// real movement, whereas a forgotten FIELD here is a compile-time-visible
// omission next to the struct it belongs to.
func (t *txn) dirty() bool {
	return t.bumpFreeze || t.freezeReasonMoved ||
		!t.dLedger.IsZero() || !t.dGrantRem.IsZero() || !t.dDebt.IsZero() ||
		!t.dResAuth.IsZero() || !t.dResRefund.IsZero() ||
		!t.dPurchased.IsZero() || !t.dSpend.IsZero()
}

// walletColumnTemplate is the projection every wallet read uses, kept in one
// place so a new column cannot be added to the scan in one query and forgotten
// in another.
//
// `%[1]s` is the table QUALIFIER, and it exists because the status read joins
// `wallets` to `billing_subjects` — two tables that both carry `updated_at` and
// `created_at`, so an unqualified projection is an ambiguous-column error the
// moment a second table enters the FROM clause. Keeping one template rather than
// a second hand-written list is what stops the two drifting: a column added
// below appears in both forms or in neither.
const walletColumnTemplate = `%[1]swallet_id, %[1]sorg_public_id, coalesce(%[1]sstripe_customer_id,''),
	%[1]sactivation_state, %[1]sactivation_epoch, %[1]sactivation_effective_at,
	%[1]sfrozen_at, coalesce(%[1]sfrozen_reason,''), %[1]sfreeze_epoch, %[1]sversion,
	%[1]sledger_balance::text, %[1]sgrant_remaining_total::text, %[1]soutstanding_debt::text,
	%[1]sreserved_authorizations::text, %[1]sreserved_refunds::text,
	%[1]spurchased_principal::text, %[1]slifetime_settled_spend::text,
	%[1]stombstoned_at, coalesce(%[1]stombstone_reason,''),
	%[1]sauto_topup_enabled, coalesce(%[1]sauto_topup_threshold::text,'0'),
	coalesce(%[1]sauto_topup_amount::text,'0'), %[1]sauto_topup_failures,
	coalesce(%[1]sauto_topup_disabled_reason,''), %[1]sauto_topup_last_at,
	coalesce(%[1]sauto_topup_last_deposit_id::text,''), %[1]supdated_at`

// walletRowColumns is the unqualified projection, for the single-table reads.
var walletRowColumns = fmt.Sprintf(walletColumnTemplate, "")

// qualifyWalletColumns renders the projection against a table alias.
func qualifyWalletColumns(alias string) string {
	return fmt.Sprintf(walletColumnTemplate, alias+".")
}

// scanWallet reads a wallet row.
//
// Every money column is cast to `text` in SQL and parsed by money.Parse rather
// than scanned into a float or a big.Rat. numeric(24,12) renders as a fixed
// 12-digit decimal string, money.Parse accepts exactly that, and the round trip
// is therefore exact by construction — whereas a float64 scan would lose
// precision silently on the very values this service exists to be exact about.
func scanWallet(row pgx.Row) (billing.Wallet, error) { return scanWalletWithExtra(row) }

// scanWalletWithExtra scans the wallet projection followed by `extra`
// destinations, for a query that selects additional columns after it.
//
// The extras come AFTER the wallet columns because that is the only order in
// which one shared scan can serve both shapes: the wallet projection is a fixed
// prefix, so a caller appending a column to its SELECT appends a destination
// here and nothing about the shared part moves.
func scanWalletWithExtra(row pgx.Row, extra ...any) (billing.Wallet, error) {
	var (
		w                                                        billing.Wallet
		ledger, grantRem, debt, resAuth, resRefund, purch, spend string
		topupThreshold, topupAmount                              string
	)
	dst := []any{
		&w.WalletID, &w.OrgPublicID, &w.StripeCustomerID,
		&w.ActivationState, &w.ActivationEpoch, &w.ActivationEffectiveAt,
		&w.FrozenAt, &w.FrozenReason, &w.FreezeEpoch, &w.Version,
		&ledger, &grantRem, &debt, &resAuth, &resRefund, &purch, &spend,
		&w.TombstonedAt, &w.TombstoneReason,
		&w.AutoTopupEnabled, &topupThreshold, &topupAmount, &w.AutoTopupFailures,
		&w.AutoTopupDisabledReason, &w.AutoTopupLastAt, &w.AutoTopupLastDepositID,
		&w.UpdatedAt,
	}
	err := row.Scan(append(dst, extra...)...)
	if err != nil {
		return billing.Wallet{}, err
	}
	// The two LIFETIME accumulators stay decimal STRINGS and are never parsed.
	//
	// They are display-only — nothing computes with them and no invariant
	// mentions them — but they grow without bound, so funnelling them through an
	// int64 capped at ~$9.2M would eventually make every wallet operation fail:
	// the UPDATE ... RETURNING would succeed, the scan would not, and the
	// transaction would roll back, leaving that wallet unable to settle anything.
	// numeric(24,12) holds them exactly; Go simply passes them through.
	w.PurchasedPrincipal = purch
	w.LifetimeSettledSpend = spend
	for _, f := range []struct {
		dst *money.Amount
		src string
		col string
	}{
		{&w.LedgerBalance, ledger, "ledger_balance"},
		{&w.GrantRemainingTotal, grantRem, "grant_remaining_total"},
		{&w.OutstandingDebt, debt, "outstanding_debt"},
		{&w.ReservedAuthorizations, resAuth, "reserved_authorizations"},
		{&w.ReservedRefunds, resRefund, "reserved_refunds"},
		// The two policy figures are not aggregates, but they are compared against
		// one (`available`) by the job's SQL and rendered as decimal strings by the
		// API, so they take the same exact parse.
		{&w.AutoTopupThreshold, topupThreshold, "auto_topup_threshold"},
		{&w.AutoTopupAmount, topupAmount, "auto_topup_amount"},
	} {
		v, perr := money.Parse(f.src)
		if perr != nil {
			// A stored aggregate that no longer fits the in-memory money type
			// is reported, never truncated. See the money package doc: a
			// wrapped total is the one arithmetic failure that makes an
			// invariant checker report "balanced" on a corrupt wallet.
			return billing.Wallet{}, fmt.Errorf("ledger: wallet %s.%s = %q: %w", w.OrgPublicID, f.col, f.src, perr)
		}
		*f.dst = v
	}
	return w, nil
}

// ProvisionWallet is get-or-create, concurrency-safe under the org_public_id
// UNIQUE constraint.
//
// `INSERT … ON CONFLICT DO NOTHING` then SELECT, rather than SELECT-then-INSERT:
// the latter has a window in which two callers both miss and both insert, and
// only one of them gets an error. ON CONFLICT makes the loser's insert a no-op
// and the following SELECT returns the winner's row, so both callers observe
// ONE wallet and neither has to interpret a constraint violation.
//
// A billing subject row is provisioned alongside it, because a wallet with no
// subject projection has no lifecycle state and every admission decision would
// have to guess. Its state starts ACTIVE with subject_version 0, so the first
// real lifecycle event (version >= 1) always wins under BS-11a.
func (s *Store) ProvisionWallet(ctx context.Context, subjectID string) (billing.Wallet, bool, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.Wallet{}, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.Wallet{}, false, billing.ErrInternal("begin provision", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
INSERT INTO billing_subjects (billing_subject_id, state, subject_version)
VALUES ($1, 'ACTIVE', 0)
ON CONFLICT (billing_subject_id) DO NOTHING`, subjectID); err != nil {
		return billing.Wallet{}, false, billing.ErrInternal("provision subject", err)
	}

	tag, err := tx.Exec(ctx, `
INSERT INTO wallets (wallet_id, org_public_id)
VALUES ($1, $2)
ON CONFLICT (org_public_id) DO NOTHING`, uuid.NewString(), subjectID)
	if err != nil {
		return billing.Wallet{}, false, billing.ErrInternal("provision wallet", err)
	}
	created := tag.RowsAffected() == 1

	w, err := scanWallet(tx.QueryRow(ctx,
		`SELECT `+walletRowColumns+` FROM wallets WHERE org_public_id = $1`, subjectID))
	if err != nil {
		return billing.Wallet{}, false, billing.ErrInternal("read provisioned wallet", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.Wallet{}, false, billing.ErrInternal("commit provision", err)
	}
	return w, created, nil
}

// ReadWallet returns the wallet, or CodeWalletNotFound.
func (s *Store) ReadWallet(ctx context.Context, subjectID string) (billing.Wallet, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return billing.Wallet{}, err
	}
	w, err := scanWallet(s.pool.QueryRow(ctx,
		`SELECT `+walletRowColumns+` FROM wallets WHERE org_public_id = $1`, subjectID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Wallet{}, &billing.ProtocolError{
			Code: billing.CodeWalletNotFound, Status: 404,
			Message: "no wallet exists for this billing subject",
		}
	}
	if err != nil {
		return billing.Wallet{}, billing.ErrInternal("read wallet", err)
	}
	return w, nil
}

// withWallet is THE primitive. It opens one transaction, locks the wallet row,
// runs `fn`, applies the accumulated aggregate deltas, asserts LG-1..LG-4, and
// commits.
//
// `subjectID` may be empty for the operations that legitimately have no wallet
// in scope — a cancellation tombstone (AZ-7) is created before billing knows
// which subject the lost Authorize was for. In that case no row is locked and
// no aggregate moves, which is correct: a tombstone asserts that no allocations
// were ever held (AZ-I4).
func (s *Store) withWallet(ctx context.Context, subjectID string, fn func(context.Context, *txn) error) (billing.Wallet, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.Wallet{}, billing.ErrInternal("begin transaction", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	out, err := s.walletIn(ctx, tx, subjectID, fn)
	if err != nil {
		return billing.Wallet{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.Wallet{}, translateCommitError(err)
	}
	committed = true
	return out, nil
}

// walletIn is [Store.withWallet] inside a transaction the CALLER owns: it locks
// the wallet row, runs `fn`, applies the aggregate deltas and asserts LG-1..LG-4,
// but neither begins nor commits. It exists for the few writes that must take a
// different lock BEFORE the wallet lock in the same transaction (the card-detach
// serialization lock, see cardLockNamespace), so the lock order is fixed by the
// caller rather than nested inside `fn`.
func (s *Store) walletIn(ctx context.Context, tx pgx.Tx, subjectID string, fn func(context.Context, *txn) error) (billing.Wallet, error) {
	t := &txn{tx: tx}
	if subjectID != "" {
		w, lerr := scanWallet(tx.QueryRow(ctx,
			`SELECT `+walletRowColumns+` FROM wallets WHERE org_public_id = $1 FOR UPDATE`, subjectID))
		if errors.Is(lerr, pgx.ErrNoRows) {
			return billing.Wallet{}, &billing.ProtocolError{
				Code: billing.CodeWalletNotFound, Status: 404,
				Message: "no wallet exists for billing subject " + subjectID,
			}
		}
		if lerr != nil {
			return billing.Wallet{}, billing.ErrInternal("lock wallet", lerr)
		}
		t.wallet = &w
	}
	// The decision clock is sampled AFTER the lock, not before it. A transaction
	// can wait an arbitrary time on a hot wallet, and a `now` captured before the
	// wait would then treat an expired lot as spendable, a closed refund window
	// as open, or a stale operation as inside the replay horizon.
	t.now = s.now()

	if err := fn(ctx, t); err != nil {
		return billing.Wallet{}, err
	}

	var out billing.Wallet
	if t.wallet != nil {
		var err error
		if out, err = s.flushWallet(ctx, t); err != nil {
			return billing.Wallet{}, err
		}
	}
	return out, nil
}

// crossesDebtBoundary reports whether this transaction moves the wallet ACROSS
// the AZ-32 debt boundary, in either direction.
//
// # Why the epoch has to move here and not only on a freeze
//
// AZ-34 requires `freeze_epoch` to be bumped on every freeze, unfreeze AND
// debt-crossing transition, and only the first two were implemented. The epoch is
// what invalidates every outstanding status lease WITHOUT billing having to reach
// the replicas holding them — so with the debt half missing, an org that falls
// into debt keeps being served free traffic for a whole lease lifetime, and the
// core replica holding the OK lease never learns that anything changed. The
// wall-clock `not_after` alone cannot close that: it is the slow half of the
// mechanism, and the epoch is the fast one.
//
// The post-image is DERIVED from the deltas rather than read back after the
// UPDATE, so the bump travels in the same statement. Reading it back would need a
// second write to apply the bump, which is a second `version` advance for one
// logical change.
func (t *txn) crossesDebtBoundary() (bool, error) {
	if t.wallet == nil {
		return false, nil
	}
	if t.dDebt.IsZero() && t.dLedger.IsZero() {
		return false, nil
	}
	postDebt, err := money.Add(t.wallet.OutstandingDebt, t.dDebt)
	if err != nil {
		return false, billing.ErrInternal("project outstanding_debt for the AZ-34 epoch bump", err)
	}
	postLedger, err := money.Add(t.wallet.LedgerBalance, t.dLedger)
	if err != nil {
		return false, billing.ErrInternal("project ledger_balance for the AZ-34 epoch bump", err)
	}
	// The DOMAIN's predicate on both sides, not a local re-spelling of it: the
	// status a lease publishes and the transition that invalidates it have to be
	// the same test, and the direction two spellings would disagree in is a lease
	// that still says OK for a subject that owes money.
	after := billing.Wallet{LedgerBalance: postLedger, OutstandingDebt: postDebt}
	return t.wallet.InDebt() != after.InDebt(), nil
}

// flushWallet applies the accumulated deltas and asserts the invariants.
//
// The aggregates are moved by DELTA rather than recomputed from a full
// aggregate query, for one specific reason: a recompute-and-overwrite would
// mask a bug in an operation's own arithmetic — the wallet would always look
// consistent with the rows, even when the operation had written the wrong rows.
// Moving by delta and then CHECKing the identity means a wrong delta is a
// constraint violation, which is what we want to hear about.
//
// The table CHECKs of the schema are the second, independent line of
// defence; the Go assertion below names the rule, which a constraint violation
// does not.
func (s *Store) flushWallet(ctx context.Context, t *txn) (billing.Wallet, error) {
	// A transaction that moved nothing writes nothing.
	//
	// This is AZ-6b: a refusal leaves the row exactly as it was. Every protocol
	// refusal reaches here (the transaction commits deliberately, so AZ-22d's
	// fence advance is durable), and an unconditional UPDATE would bump the
	// wallet's `version` and `updated_at` on each one. `version` is the
	// optimistic-concurrency token this service publishes on
	// GET /v1/billing/credits, so a version that advances when nothing changed
	// is a token that lies — a caller holding it would re-read and re-decide for
	// no reason, and a drift check comparing versions across replicas would
	// report differences that are not differences.
	//
	// The invariants are still asserted below, against the values already read
	// under the lock, so a wallet that was ALREADY broken is caught even on a
	// read-only path.
	if !t.dirty() {
		if failures := t.wallet.CheckInvariants(); len(failures) > 0 {
			return billing.Wallet{}, billing.ErrInvariant(failures[0].Rule,
				"wallet invariant violated: "+failures[0].Error())
		}
		return *t.wallet, nil
	}
	crossed, err := t.crossesDebtBoundary()
	if err != nil {
		return billing.Wallet{}, err
	}
	freezeBump := 0
	if t.bumpFreeze || crossed {
		// ONE increment even when both fire. AZ-34 needs the counter to be
		// MONOTONE and to change on every transition; it does not need to count
		// transitions, and a wallet that both froze and crossed into debt in one
		// transaction has made one observable change to what a lease may say.
		freezeBump = 1
	}
	w, err := scanWallet(t.tx.QueryRow(ctx, `
UPDATE wallets SET
  ledger_balance          = ledger_balance          + $2::numeric,
  grant_remaining_total   = grant_remaining_total   + $3::numeric,
  outstanding_debt        = outstanding_debt        + $4::numeric,
  reserved_authorizations = reserved_authorizations + $5::numeric,
  reserved_refunds        = reserved_refunds        + $6::numeric,
  purchased_principal     = purchased_principal     + $7::numeric,
  lifetime_settled_spend  = lifetime_settled_spend  + $8::numeric,
  freeze_epoch            = freeze_epoch            + $9,
  version                 = version + 1,
  updated_at              = now()
WHERE org_public_id = $1
RETURNING `+walletRowColumns,
		t.wallet.OrgPublicID,
		t.dLedger.String(), t.dGrantRem.String(), t.dDebt.String(),
		t.dResAuth.String(), t.dResRefund.String(),
		t.dPurchased.String(), t.dSpend.String(), freezeBump,
	))
	if err != nil {
		return billing.Wallet{}, translateCommitError(err)
	}
	// LG-21: assert inside the transaction, before commit.
	if failures := w.CheckInvariants(); len(failures) > 0 {
		return billing.Wallet{}, billing.ErrInvariant(failures[0].Rule,
			"wallet invariant violated: "+failures[0].Error())
	}
	*t.wallet = w
	return w, nil
}

// translateCommitError turns the constraint names the baseline schema
// declare into ProtocolErrors that name the ADR rule, so an operator reading an
// alert sees "LG-1" rather than a Postgres constraint string.
func translateCommitError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return billing.ErrInternal("commit", err)
	}
	rule, ok := constraintRules[pgErr.ConstraintName]
	if !ok {
		return billing.ErrInternal("commit ("+pgErr.ConstraintName+")", err)
	}
	return billing.ErrInvariant(rule.rule, rule.msg)
}

var constraintRules = map[string]struct{ rule, msg string }{
	"wallets_ledger_identity":                      {"LG-1", "the ledger identity would not hold after this transaction"},
	"wallets_reserved_within_grants":               {"LG-I3", "reserved would exceed the sum of grant remaining"},
	"credit_grants_remaining_equation":             {"LG-2", "a grant lot's remaining would not equal its allocation columns"},
	"credit_grants_remaining_nonneg":               {"LG-2", "a grant lot would be driven negative"},
	"ledger_effects_sign_matches_type":             {"LG-7a", "an effect's sign disagrees with its type"},
	"uq_ledger_effects_source":                     {"LG-7", "a duplicate ledger effect for this (effect_type, source_id)"},
	"credit_authorizations_capture_within_ceiling": {"AZ-I5", "customer_charge would exceed authorized_amount"},
	"credit_authorizations_release_shape":          {"AZ-I3", "a RELEASE must carry no charge, a reason and an evidence kind"},
	"uq_credit_authorizations_execution":           {"AT-35", "a second resolution for this execution_id"},
	"grant_allocations_corrected_capped":           {"LG-19", "a cumulative correction would exceed the lot's allocation for this charge"},
	"charge_correction_states_baseline_capped":     {"AT-37f", "the baseline settlement violated AT-28d"},
	// B4b. All three are backstops rather than the primary defence — the wallet lock
	// serialises the writers that take it — so a violation means a writer that did
	// NOT take the lock, which is exactly the case a constraint name has to explain.
	"uq_refund_orders_active_per_deposit": {"B4b-one-order", "this deposit already has a refund order that has not failed"},
	"uq_refund_orders_active_per_grant":   {"LG-22", "this credit lot already has a refund reservation against it"},
	"uq_refund_orders_provider_refund":    {"B4b-bind", "this provider refund object is already claimed by another refund order"},
	"refund_orders_succeeded_iff_effect":  {"B4b-settle", "a SUCCEEDED refund order must name the ledger effect it wrote"},
	// the schema. The HTTP layer bounds `on_behalf_of` before any verb runs
	// (requireOnBehalfOfFits), so these fire only for a writer that bypassed it —
	// and then they name the rule instead of leaving a bare 500 on a recovery verb.
	// Postgres names an inline column CHECK `<table>_<column>_check`.
	"billing_ops_audit_on_behalf_of_check": {"OPS-on-behalf-of", "on_behalf_of must be between 1 and 255 characters"},
	"refund_orders_on_behalf_of_check":     {"OPS-on-behalf-of", "on_behalf_of must be between 1 and 255 characters"},
}
