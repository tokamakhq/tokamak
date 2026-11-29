package ledger

// The refund order's read side and its audit verb (B4b).
//
// Split from refunds.go at the same seam disputes.go and externalrefunds.go use:
// the WRITES take the wallet lock and assert the invariants, the READS take no lock
// at all and are what the ops surface, the deposit DTO and the resume sweep are
// built on. Keeping them apart also keeps both files inside the 800-line rule
// without splitting a single transaction across two of them.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// ReadRefundOrder returns one order, or CodeRefundOrderNotFound.
func (s *Store) ReadRefundOrder(ctx context.Context, refundOrderID string) (billing.RefundOrder, error) {
	if strings.TrimSpace(refundOrderID) == "" {
		return billing.RefundOrder{}, billing.ErrInvalidRequest("a refund order id is required")
	}
	o, err := scanRefundOrder(s.pool.QueryRow(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders WHERE refund_order_id = $1::uuid`,
		refundOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.RefundOrder{}, billing.ErrRefundOrderNotFound(refundOrderID)
	}
	if err != nil {
		if isMalformedUUID(err) {
			// An id that is not a uuid arrives as a Postgres cast failure. It is a 404
			// rather than a 500: the caller named something that cannot be an order,
			// which is the same answer as naming an order that does not exist — and a
			// 500 on a path-parameter typo would page for a mistyped URL.
			return billing.RefundOrder{}, billing.ErrRefundOrderNotFound(refundOrderID)
		}
		return billing.RefundOrder{}, billing.ErrInternal("read refund order", err)
	}
	return o, nil
}

// isMalformedUUID reports whether a query failed because a parameter was not a
// uuid. `22P02` is Postgres's `invalid_text_representation`.
func isMalformedUUID(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22P02"
}

// RefundOrdersForDeposit returns every order against a deposit, newest first.
func (s *Store) RefundOrdersForDeposit(ctx context.Context, depositID string) ([]billing.RefundOrder, error) {
	if strings.TrimSpace(depositID) == "" {
		return nil, billing.ErrInvalidRequest("a deposit id is required")
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders
		 WHERE deposit_id = $1::uuid ORDER BY created_at DESC, refund_order_id DESC`, depositID)
	if err != nil {
		return nil, billing.ErrInternal("list a deposit's refund orders", err)
	}
	defer rows.Close()
	return scanRefundOrders(rows)
}

// LatestRefundOrders is the ops listing's bulk lookup: the newest order per
// deposit for a page of deposits.
//
// ONE query with `= ANY($1)` rather than one per row. The listing is capped in the
// hundreds, and an N+1 against a money table under an operator's page load is a
// self-inflicted incident at exactly the moment the operator is investigating one.
//
// `DISTINCT ON` picks the newest per deposit inside the database, which is the same
// choice the caller would otherwise make in Go over a result set it did not bound.
func (s *Store) LatestRefundOrders(
	ctx context.Context, depositIDs []string,
) (map[string]billing.RefundOrder, error) {
	out := map[string]billing.RefundOrder{}
	if len(depositIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
SELECT DISTINCT ON (deposit_id) `+refundOrderColumns+`
FROM refund_orders
WHERE deposit_id = ANY($1::uuid[])
ORDER BY deposit_id, created_at DESC, refund_order_id DESC`, depositIDs)
	if err != nil {
		return nil, billing.ErrInternal("list the latest refund orders", err)
	}
	defer rows.Close()
	orders, serr := scanRefundOrders(rows)
	if serr != nil {
		return nil, serr
	}
	for _, o := range orders {
		out[o.DepositID] = o
	}
	return out, nil
}

// ListRefundOrders backs the ops surface.
func (s *Store) ListRefundOrders(
	ctx context.Context, q billing.RefundOrderQuery,
) ([]billing.RefundOrder, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var before any
	if q.MinAge > 0 && !q.Now.IsZero() {
		// The age cutoff goes into the QUERY, not into a loop after it. Filtering in Go
		// would filter rows the LIMIT had already discarded, so an age filter over a
		// backlog of young orders answers with an empty list — indistinguishable from
		// "nothing is stuck".
		before = q.Now.Add(-q.MinAge)
	}
	rows, err := s.pool.Query(ctx, `
SELECT `+refundOrderColumns+`
FROM refund_orders
WHERE ($1::bool IS NOT TRUE OR state IN ('PENDING','PROVIDER_REQUESTED'))
  AND ($2::text IS NULL OR org_public_id = $2)
  AND ($3::uuid IS NULL OR deposit_id = $3::uuid)
  AND ($4::timestamptz IS NULL OR created_at <= $4)
ORDER BY created_at ASC, refund_order_id ASC
LIMIT $5`,
		q.InFlightOnly, nullIfEmpty(q.SubjectID), nullIfEmpty(q.DepositID), before, limit)
	if err != nil {
		return nil, billing.ErrInternal("list refund orders", err)
	}
	defer rows.Close()
	return scanRefundOrders(rows)
}

// ListRefundOrdersForResume returns the sweep's candidates.
//
// Two properties, both borrowed from the dispute sweep because both were review
// findings there:
//
//   - ordering is by LAST ATTEMPT, not by age. Oldest-first over a capped batch
//     re-reads the same first page forever and never reaches the page behind it, so
//     the ordering that looks fair starves exactly the backlog it was meant to
//     drain. A NULL sorts first and is never suppressed: an order nothing has tried
//     is the one most in need of trying.
//   - `MinAge` keeps the sweep off an order whose own HTTP request is still in
//     flight. Resuming that one doubles the provider calls and repairs nothing.
func (s *Store) ListRefundOrdersForResume(
	ctx context.Context, q billing.RefundOrderResumeQuery,
) ([]billing.RefundOrder, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 25
	}
	if q.Now.IsZero() {
		return nil, billing.ErrInvalidRequest("a resume query needs a clock")
	}
	rows, err := s.pool.Query(ctx, `
SELECT `+refundOrderColumns+`
FROM refund_orders
WHERE state IN ('PENDING','PROVIDER_REQUESTED')
  AND created_at <= $1
  AND (last_attempt_at IS NULL OR last_attempt_at <= $2)
ORDER BY last_attempt_at ASC NULLS FIRST, created_at ASC, refund_order_id ASC
LIMIT $3`, q.Now.Add(-q.MinAge), q.Now.Add(-q.RetryAfter), limit)
	if err != nil {
		return nil, billing.ErrInternal("list refund orders for resume", err)
	}
	defer rows.Close()
	return scanRefundOrders(rows)
}

// StampRefundOrderAttempt records an ATTEMPT, which is why it runs whether the
// attempt succeeded or not.
//
// A stamp only on success would leave an order the provider cannot answer for at
// the head of the queue forever, and a handful of those would starve every other
// candidate — the same starvation the stamp exists to prevent, reached from the
// other side.
func (s *Store) StampRefundOrderAttempt(ctx context.Context, refundOrderID string, now time.Time) error {
	if strings.TrimSpace(refundOrderID) == "" {
		return billing.ErrInvalidRequest("a refund attempt stamp needs an order id")
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE refund_orders SET last_attempt_at = $2, attempts = attempts + 1
		 WHERE refund_order_id = $1::uuid`, refundOrderID, now); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// RefundGauges answers the alert signals as AGGREGATES.
//
// `Reserved` is the number a support question is actually about: how much customer
// credit is currently unspendable because a refund is mid-flight. A count of orders
// cannot answer it — one order for $5,000 and fifty for a dollar are the same count
// and very different problems — so both travel.
func (s *Store) RefundGauges(ctx context.Context) (billing.RefundGaugeSnapshot, error) {
	var (
		out      billing.RefundGaugeSnapshot
		reserved string
		oldest   *time.Time
	)
	if err := s.pool.QueryRow(ctx, `
SELECT
  (SELECT count(*)::int FROM refund_orders WHERE state IN ('PENDING','PROVIDER_REQUESTED')),
  coalesce((SELECT sum(amount) FROM refund_orders
              WHERE state IN ('PENDING','PROVIDER_REQUESTED')), 0)::text,
  (SELECT min(created_at) FROM refund_orders WHERE state IN ('PENDING','PROVIDER_REQUESTED'))`).
		Scan(&out.InFlight, &reserved, &oldest); err != nil {
		return billing.RefundGaugeSnapshot{}, billing.ErrInternal("read refund gauges", err)
	}
	v, err := money.Parse(reserved)
	if err != nil {
		return billing.RefundGaugeSnapshot{}, billing.ErrInvariant("LG-I2",
			"the in-flight refund total does not fit the money type: "+reserved)
	}
	out.Reserved = v
	if oldest != nil {
		out.OldestCreatedAt = *oldest
	}
	return out, nil
}

// RecordRefundOpsAction audits an operator verb against a deposit's refund, on its
// own connection.
//
// It is the BEFORE-the-work audit: the operator verb records the attempt before
// anything is read or written, so a refused attempt is attributable too — and on
// this verb the refused attempts are the interesting ones (an admin trying to
// refund a purchase whose credit was spent). The AFTER-the-work row, which knows
// what actually moved, is written inside the settlement's own transaction by
// `txn.recordRefundAudit`.
func (s *Store) RecordRefundOpsAction(ctx context.Context, cmd billing.RefundOpsAuditCommand) error {
	if cmd.Action == "" || cmd.TargetID == "" {
		return billing.ErrInvalidRequest("a refund audit row needs an action and a target")
	}
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.ErrInvalidRequest("a refund audit row needs an actor and a reason")
	}
	if _, err := s.pool.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, created_at, on_behalf_of)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		cmd.Action, cmd.TargetID, cmd.Actor, cmd.Reason,
		mustJSON(cmd.Detail), cmd.Now, nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return translateCommitError(err)
	}
	return nil
}

func scanRefundOrders(rows pgx.Rows) ([]billing.RefundOrder, error) {
	var out []billing.RefundOrder
	for rows.Next() {
		o, err := scanRefundOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, billing.ErrInternal("iterate refund orders", err)
	}
	return out, nil
}
