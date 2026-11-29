package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
)

// The operator read surface (billing.OpsReportStore). Read-only, plain SQL,
// numerics scanned as text so no float ever stands in for money.

const opsWalletColumns = `
  w.org_public_id,
  COALESCE(s.display_name, ''),
  COALESCE(s.is_personal, false),
  w.activation_state,
  w.activation_effective_at,
  w.frozen_at,
  COALESCE(w.frozen_reason, ''),
  w.version,
  w.ledger_balance::text,
  -- available is clamped at zero, as LG-4 defines it and as /v1/billing/credits
  -- reports it: a wallet whose reservations exceed its balance has nothing to
  -- spend, not a negative amount to spend.
  GREATEST(w.ledger_balance - w.reserved_authorizations - w.reserved_refunds, 0)::text,
  w.outstanding_debt::text,
  w.reserved_authorizations::text,
  w.reserved_refunds::text,
  w.purchased_principal::text,
  w.lifetime_settled_spend::text,
  COALESCE(w.auto_topup_enabled, false),
  COALESCE(w.auto_topup_threshold, 0)::text,
  COALESCE(w.auto_topup_amount, 0)::text,
  COALESCE(w.stripe_customer_id, ''),
  w.created_at,
  w.updated_at`

// likeEscaper makes a search term literal inside an ILIKE pattern.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func scanOpsWallet(row pgx.Row) (billing.OpsWalletRow, error) {
	var r billing.OpsWalletRow
	err := row.Scan(
		&r.SubjectID, &r.DisplayName, &r.IsPersonal,
		&r.ActivationState, &r.ActivationEffectiveAt, &r.FrozenAt, &r.FrozenReason, &r.Version,
		&r.LedgerBalance, &r.Available, &r.OutstandingDebt, &r.ReservedAuthorizations, &r.ReservedRefunds,
		&r.PurchasedPrincipal, &r.LifetimeSettledSpend,
		&r.AutoTopupEnabled, &r.AutoTopupThreshold, &r.AutoTopupAmount, &r.StripeCustomerID,
		&r.CreatedAt, &r.UpdatedAt,
	)
	return r, err
}

// ListWalletsForOps lists live wallets, most recently touched first.
func (s *Store) ListWalletsForOps(ctx context.Context, q billing.WalletListQuery) ([]billing.OpsWalletRow, error) {
	// One bound shared with the HTTP layer (billing.MaxWalletListLimit): an
	// oversized limit is clamped to the ceiling, never silently to the default.
	limit := q.Limit
	if limit <= 0 {
		limit = billing.DefaultWalletListLimit
	}
	if limit > billing.MaxWalletListLimit {
		limit = billing.MaxWalletListLimit
	}
	where := []string{"w.tombstoned_at IS NULL"}
	args := []any{}
	if st := strings.ToUpper(strings.TrimSpace(q.ActivationState)); st != "" {
		args = append(args, st)
		where = append(where, fmt.Sprintf("w.activation_state = $%d", len(args)))
	}
	if q.FrozenOnly {
		where = append(where, "w.frozen_at IS NOT NULL")
	}
	if needle := strings.TrimSpace(q.Search); needle != "" {
		// A literal search: %, _ and \ in the term are escaped so "org_" does
		// not match every subject id (ILIKE's default escape is the backslash).
		args = append(args, "%"+likeEscaper.Replace(needle)+"%")
		where = append(where, fmt.Sprintf("(w.org_public_id ILIKE $%d OR s.display_name ILIKE $%d)", len(args), len(args)))
	}
	args = append(args, limit)
	sql := `SELECT ` + opsWalletColumns + `
FROM wallets w
LEFT JOIN billing_subjects s ON s.billing_subject_id = w.org_public_id
WHERE ` + strings.Join(where, " AND ") + `
ORDER BY w.updated_at DESC
LIMIT $` + fmt.Sprint(len(args))
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list wallets for ops: %w", err)
	}
	defer rows.Close()
	out := make([]billing.OpsWalletRow, 0, limit)
	for rows.Next() {
		r, err := scanOpsWallet(rows)
		if err != nil {
			return nil, fmt.Errorf("scan wallet for ops: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReadWalletForOps returns one wallet, or (nil, nil) when none exists for the
// subject. Tombstoned wallets are returned: an operator asking about a
// specific subject wants the truth, not an absence.
func (s *Store) ReadWalletForOps(ctx context.Context, subjectID string) (*billing.OpsWalletRow, error) {
	r, err := scanOpsWallet(s.pool.QueryRow(ctx, `SELECT `+opsWalletColumns+`
FROM wallets w
LEFT JOIN billing_subjects s ON s.billing_subject_id = w.org_public_id
WHERE w.org_public_id = $1`, strings.TrimSpace(subjectID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read wallet for ops: %w", err)
	}
	return &r, nil
}

// ListFeeSchedules returns every schedule, the currently effective ones first
// and then by recency.
func (s *Store) ListFeeSchedules(ctx context.Context) ([]billing.FeeScheduleRow, error) {
	rows, err := s.pool.Query(ctx, `
SELECT fee_schedule_id, version, currency, applies_to, effective_from, effective_to,
       percentage_rate::text, min_fee_minor, min_principal_minor, max_principal_minor,
       minor_unit_scale, rounding_mode, collects_tax, COALESCE(notes, ''), created_at
FROM fee_schedules
ORDER BY (effective_to IS NULL) DESC, effective_from DESC, version DESC`)
	if err != nil {
		return nil, fmt.Errorf("list fee schedules: %w", err)
	}
	defer rows.Close()
	var out []billing.FeeScheduleRow
	for rows.Next() {
		var r billing.FeeScheduleRow
		var scale int16
		if err := rows.Scan(&r.ID, &r.Version, &r.Currency, &r.AppliesTo, &r.EffectiveFrom, &r.EffectiveTo,
			&r.PercentageRate, &r.MinFeeMinor, &r.MinPrincipalMinor, &r.MaxPrincipalMinor,
			&scale, &r.RoundingMode, &r.CollectsTax, &r.Notes, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan fee schedule: %w", err)
		}
		r.MinorUnitScale = int(scale)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OpsReport aggregates the book. Each block is its own statement; the report
// is a snapshot for a human, not a ledger invariant, so it does not need to be
// one transaction.
func (s *Store) OpsReport(ctx context.Context, since time.Time) (billing.OpsReport, error) {
	now := s.now()
	rep := billing.OpsReport{AsOf: now, Since: since}

	// Wallets by activation state.
	rows, err := s.pool.Query(ctx, `
SELECT activation_state, count(*),
       COALESCE(sum(ledger_balance),0)::text,
       COALESCE(sum(outstanding_debt),0)::text,
       COALESCE(sum(reserved_authorizations),0)::text,
       COALESCE(sum(purchased_principal),0)::text,
       COALESCE(sum(lifetime_settled_spend),0)::text
FROM wallets WHERE tombstoned_at IS NULL
GROUP BY activation_state ORDER BY activation_state`)
	if err != nil {
		return rep, fmt.Errorf("report wallets by state: %w", err)
	}
	for rows.Next() {
		var t billing.OpsWalletStateTotals
		if err := rows.Scan(&t.State, &t.Count, &t.LedgerBalance, &t.OutstandingDebt,
			&t.ReservedAuthorizations, &t.PurchasedPrincipal, &t.LifetimeSettledSpend); err != nil {
			rows.Close()
			return rep, fmt.Errorf("scan wallets by state: %w", err)
		}
		rep.WalletTotal += t.Count
		rep.WalletsByState = append(rep.WalletsByState, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE frozen_at IS NOT NULL),
       count(*) FILTER (WHERE auto_topup_enabled)
FROM wallets WHERE tombstoned_at IS NULL`).Scan(&rep.FrozenWallets, &rep.AutoTopupEnabled); err != nil {
		return rep, fmt.Errorf("report wallet flags: %w", err)
	}

	// Deposits by payment status.
	rows, err = s.pool.Query(ctx, `
SELECT payment_status, count(*),
       COALESCE(sum(gross_minor),0), COALESCE(sum(fee_minor),0),
       COALESCE(sum(credited_principal),0)::text
FROM deposits GROUP BY payment_status ORDER BY payment_status`)
	if err != nil {
		return rep, fmt.Errorf("report deposits by status: %w", err)
	}
	for rows.Next() {
		var t billing.OpsDepositStatusTotals
		if err := rows.Scan(&t.PaymentStatus, &t.Count, &t.GrossMinor, &t.FeeMinor, &t.CreditedPrincipal); err != nil {
			rows.Close()
			return rep, fmt.Errorf("scan deposits by status: %w", err)
		}
		rep.DepositsByStatus = append(rep.DepositsByStatus, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// Credited deposits per day since the bound.
	rows, err = s.pool.Query(ctx, `
SELECT date_trunc('day', credited_at) AS day, count(*),
       COALESCE(sum(credited_principal),0)::text, COALESCE(sum(fee_minor),0)
FROM deposits
WHERE credited_at IS NOT NULL AND credited_at >= $1
GROUP BY 1 ORDER BY 1`, since)
	if err != nil {
		return rep, fmt.Errorf("report daily deposits: %w", err)
	}
	for rows.Next() {
		var d billing.OpsDailyDeposits
		if err := rows.Scan(&d.Day, &d.Count, &d.CreditedPrincipal, &d.FeeMinor); err != nil {
			rows.Close()
			return rep, fmt.Errorf("scan daily deposits: %w", err)
		}
		rep.DepositsDaily = append(rep.DepositsDaily, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// The three queues.
	var qerr error
	// The inbox carries no money, so its amount is EMPTY rather than a zero that
	// would read as "nothing owed"; the DTO passes amounts through unchanged.
	rep.InboxByState, qerr = s.stateCounts(ctx, `SELECT state, count(*), '' FROM payment_events GROUP BY state ORDER BY state`)
	if qerr != nil {
		return rep, fmt.Errorf("report inbox: %w", qerr)
	}
	rep.RefundsByState, qerr = s.stateCounts(ctx, `SELECT state, count(*), COALESCE(sum(amount),0)::text FROM refund_orders GROUP BY state ORDER BY state`)
	if qerr != nil {
		return rep, fmt.Errorf("report refunds: %w", qerr)
	}
	rep.DisputesByState, qerr = s.stateCounts(ctx, `SELECT state, count(*), COALESCE(sum(amount),0)::text FROM deposit_disputes GROUP BY state ORDER BY state`)
	if qerr != nil {
		return rep, fmt.Errorf("report disputes: %w", qerr)
	}

	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM fee_schedules
WHERE effective_from <= $1 AND (effective_to IS NULL OR effective_to > $1)`, now).Scan(&rep.ActiveFeeSchedules); err != nil {
		return rep, fmt.Errorf("report fee schedules: %w", err)
	}
	return rep, nil
}

func (s *Store) stateCounts(ctx context.Context, sql string) ([]billing.OpsStateCount, error) {
	rows, err := s.pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []billing.OpsStateCount
	for rows.Next() {
		var c billing.OpsStateCount
		if err := rows.Scan(&c.State, &c.Count, &c.Amount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
