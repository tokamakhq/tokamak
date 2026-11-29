package ledger

// The Postgres implementation of the payment-event inbox.
//
// Two properties are worth stating up front because everything below serves
// them:
//
//   - the CLAIM is a renewable lease, taken with `SKIP LOCKED` so N workers
//     never queue behind each other. A worker that dies mid-effect leaves a
//     `processing` row whose lease expires and which the next drain re-claims.
//   - the claim is NOT the exactly-once guarantee. That comes from the ledger's
//     `(effect_type, source_id)` uniqueness (LG-7), which is why re-claiming an
//     event whose effect already landed is harmless rather than a double credit.
//     A claim that tried to be the guarantee would have to be released before
//     the effect (double credit) or after it (lost credit); there is no third
//     option, and the donor's claim table chose "before" and papered over it
//     with a scanner.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

const inboxColumns = `provider_event_id, provider, event_type, livemode,
	coalesce(api_version,''), payload,
	state, coalesce(settlement_command,''), coalesce(deposit_id::text,''),
	coalesce(claimed_by,''), claimed_at, claim_expires_at, claim_generation,
	attempts, next_attempt_at, coalesce(last_error,''),
	received_at, processed_at, replayed_at, coalesce(replayed_by,''),
	coalesce(outcome,''), coalesce(outcome_detail,''), updated_at`

func scanInboxEvent(row pgx.Row) (billing.PaymentEvent, error) {
	var (
		e              billing.PaymentEvent
		state, outcome string
	)
	err := row.Scan(
		&e.ProviderEventID, &e.Provider, &e.EventType, &e.Livemode,
		&e.APIVersion, &e.Payload,
		&state, &e.SettlementCommand, &e.DepositID,
		&e.ClaimedBy, &e.ClaimedAt, &e.ClaimExpiresAt, &e.ClaimGeneration,
		&e.Attempts, &e.NextAttemptAt, &e.LastError,
		&e.ReceivedAt, &e.ProcessedAt, &e.ReplayedAt, &e.ReplayedBy,
		&outcome, &e.OutcomeDetail, &e.UpdatedAt)
	if err != nil {
		return billing.PaymentEvent{}, err
	}
	e.State = billing.InboxState(state)
	e.Outcome = billing.InboxOutcome(outcome)
	return e, nil
}

// InsertInboxEvent stores a verified event.
//
// `ON CONFLICT DO NOTHING` rather than the donor's bare INSERT-and-read-the-
// unique-violation. The donor's shape works, but it forces every caller to
// classify a driver error as "duplicate" or "real", and a `pgconn.PgError` code
// comparison is a fragile place for the difference between "200 OK, already have
// it" and "500, retry" to live. `RowsAffected` says the same thing without
// interpreting an error.
//
// A duplicate is emphatically NOT an error. Stripe redelivers on any non-2xx and
// on its own schedule; a redelivery is the normal case, and the whole exactly-
// once story assumes it happens.
func (s *Store) InsertInboxEvent(ctx context.Context, ev billing.PaymentEvent) (bool, error) {
	if strings.TrimSpace(ev.ProviderEventID) == "" {
		return false, billing.ErrInvalidRequest("a provider event id is required: it is the inbox's primary key")
	}
	if len(ev.Payload) == 0 {
		return false, billing.ErrInvalidRequest("a provider event must carry its payload")
	}
	provider := ev.Provider
	if provider == "" {
		provider = "stripe"
	}
	tag, err := s.pool.Exec(ctx, `
INSERT INTO payment_events
  (provider_event_id, provider, event_type, livemode, api_version, payload,
   state, next_attempt_at, received_at, updated_at)
VALUES ($1, $2, $3, $4, nullif($5,''), $6::jsonb, 'received', $7, $7, $7)
ON CONFLICT (provider_event_id) DO NOTHING`,
		ev.ProviderEventID, provider, ev.EventType, ev.Livemode, ev.APIVersion,
		string(ev.Payload), ev.ReceivedAt)
	if err != nil {
		return false, translateCommitError(err)
	}
	return tag.RowsAffected() == 0, nil
}

// ClaimInboxEvents takes a renewable lease on up to `limit` due events.
//
// The eligibility predicate is the interesting part:
//
//	state IN ('received','failed')                     -- never claimed, or retryable
//	  OR (state = 'processing' AND claim_expires_at <= now)  -- lease expired
//
// The third disjunct is what makes the crash-between-claim-and-effect kill point
// recoverable. Without it a worker that died after claiming would strand the
// event forever, which is exactly the donor's failure mode: its claim was
// permanent, so a crashed handler meant the credit never landed and only a
// separate 30-minute scanner over PENDING transactions eventually noticed.
//
// `FOR UPDATE SKIP LOCKED` so N drains take disjoint batches without queueing.
func (s *Store) ClaimInboxEvents(ctx context.Context, owner string, lease time.Duration, limit int, now time.Time) ([]billing.PaymentEvent, error) {
	if strings.TrimSpace(owner) == "" {
		return nil, billing.ErrInternal("an inbox claim needs an owner id", nil)
	}
	if lease <= 0 {
		return nil, billing.ErrInternal("an inbox claim needs a positive lease", nil)
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
WITH due AS (
  -- Aliased to pid so the RETURNING list below is unambiguous. Without the
  -- alias, both the target table and this CTE expose provider_event_id, and
  -- every unqualified column in RETURNING becomes an ambiguous reference — a
  -- whole-query failure, and one that appears only against a real database.
  SELECT provider_event_id AS pid
  FROM payment_events
  WHERE next_attempt_at <= $3
    AND (state IN ('received','failed')
         OR (state = 'processing' AND claim_expires_at <= $3))
  ORDER BY received_at ASC
  LIMIT $4
  FOR UPDATE SKIP LOCKED
)
UPDATE payment_events e SET
  state            = 'processing',
  claimed_by       = $1,
  -- The fencing token advances on EVERY claim. A worker holds the generation it
  -- was handed, so a worker whose lease expired cannot finish or fail the event
  -- afterwards: its token is out of date and its write matches nothing.
  claim_generation = e.claim_generation + 1,
  -- The lease is passed as SECONDS through make_interval rather than as a Go
  -- duration string: Postgres cannot parse "2m0s", and the failure mode is a
  -- driver error on every claim rather than a wrong lease, which is at least
  -- loud — but it is loud in the wrong place.
  claimed_at       = $3,
  claim_expires_at = $3 + make_interval(secs => $2::double precision),
  attempts         = e.attempts + 1
FROM due
WHERE e.provider_event_id = due.pid
RETURNING `+inboxColumns, owner, lease.Seconds(), now, limit)
	if err != nil {
		return nil, billing.ErrInternal("claim inbox events", err)
	}
	defer rows.Close()
	var out []billing.PaymentEvent
	for rows.Next() {
		ev, serr := scanInboxEvent(rows)
		if serr != nil {
			return nil, billing.ErrInternal("scan claimed inbox event", serr)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// FinishInboxEvent marks a claimed event processed.
//
// The claim fields are CLEARED, so a `processing` row always means "someone is
// working on this" and never "someone once was". A processed row that still
// carried a lease would show up in every stuck-event query as a false positive.
//
// The write is FENCED on the caller's claim — owner and generation both. The
// gap that leaves otherwise is ordinary rather than exotic: a worker whose lease
// expires mid-effect has its event re-claimed by the next drain, and its own
// Finish then lands afterwards. Keyed on the event id alone that late write would
// mark PROCESSED an event the current worker is still processing (whose effect
// may yet fail) or, worse, clear a claim an operator's replay had just taken.
// Both are silent: the row looks handled and the money has not moved.
//
// Zero rows is not an error condition in the database sense but it IS one the
// caller must hear about, because "I finished this" and "somebody else owns it
// now" lead to different logs and different metrics.
func (s *Store) FinishInboxEvent(
	ctx context.Context, claim billing.InboxClaim, res billing.InboxResult, now time.Time,
) error {
	var depositArg any
	if res.DepositID != "" {
		depositArg = res.DepositID
	}
	if res.Outcome == "" {
		// Unreachable from this repository — every call site names one — and
		// asserted because an event finished with no outcome is the state the
		// column exists to eliminate.
		return billing.ErrInvalidRequest("an inbox event cannot be finished without an outcome")
	}
	tag, err := s.pool.Exec(ctx, `
UPDATE payment_events SET
  state              = 'processed',
  processed_at       = $2,
  settlement_command = nullif($3,''),
  deposit_id         = coalesce($4::uuid, deposit_id),
  outcome            = $7,
  outcome_detail     = nullif($8,''),
  dispute_id         = coalesce(nullif($9,''), dispute_id),
  claimed_by         = NULL,
  claimed_at         = NULL,
  claim_expires_at   = NULL,
  last_error         = NULL
WHERE provider_event_id = $1 AND state <> 'processed'
  AND claimed_by = $5 AND claim_generation = $6`,
		claim.ProviderEventID, now, res.SettlementCommand, depositArg,
		claim.ClaimedBy, claim.Generation,
		string(res.Outcome), truncateError(res.Detail), res.DisputeID)
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() == 0 {
		return billing.ErrInboxClaimFenced(claim)
	}
	return nil
}

// FailInboxEvent records a retryable failure and schedules the next attempt.
//
// The reason is MANDATORY (a table CHECK enforces it too). A failed event with
// no reason is one an operator can only guess about, and the ops surface exists
// precisely so nobody has to.
//
// Fenced on the same claim as Finish, and the case it protects is the sharper of
// the two: an operator replays a stuck event, and a stale worker's failure then
// lands on top — resetting the state to `failed` with a backoff and making the
// replay look like it did nothing.
func (s *Store) FailInboxEvent(
	ctx context.Context, claim billing.InboxClaim, reason string, nextAt time.Time,
	blockedOnDepositID string,
) error {
	if strings.TrimSpace(reason) == "" {
		reason = "unspecified failure"
	}
	// `blocked_on_deposit_id` is written on every failure, including as NULL: a
	// failure that is not a wait must CLEAR a previous wait, or an event that was
	// once deferred and now fails verification would still be woken by a verdict it
	// no longer has anything to do with.
	tag, err := s.pool.Exec(ctx, `
UPDATE payment_events SET
  state                 = 'failed',
  last_error            = $2,
  next_attempt_at       = $3,
  blocked_on_deposit_id = $6::uuid,
  claimed_by            = NULL,
  claimed_at            = NULL,
  claim_expires_at      = NULL
WHERE provider_event_id = $1 AND state <> 'processed'
  AND claimed_by = $4 AND claim_generation = $5`,
		claim.ProviderEventID, truncateError(reason), nextAt,
		claim.ClaimedBy, claim.Generation, nullIfEmpty(blockedOnDepositID))
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() == 0 {
		return billing.ErrInboxClaimFenced(claim)
	}
	return nil
}

// truncateError bounds what goes into `last_error`.
//
// A provider error message can be long, and this column is read by an ops
// endpoint that lists many rows. Bounded at insert rather than at read, because
// the unbounded version is what makes a listing response arbitrarily large.
func truncateError(s string) string {
	const max = 2000
	if len(s) <= max {
		return s
	}
	return s[:max] + "…(truncated)"
}

// ListInboxEvents backs the ops surface.
//
// An empty `States` means "everything not processed", because that is the
// question an operator actually asks. An event stuck in `processing` because its
// worker keeps dying and one stuck in `failed` because the command keeps
// refusing are the same operational problem, and making the caller enumerate
// both would let one be forgotten.
func (s *Store) ListInboxEvents(ctx context.Context, q billing.InboxQuery) ([]billing.PaymentEvent, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now := q.Now
	if now.IsZero() {
		now = s.now()
	}
	states := make([]string, 0, len(q.States))
	for _, st := range q.States {
		states = append(states, string(st))
	}
	var cutoff any
	if q.MinAge > 0 {
		cutoff = now.Add(-q.MinAge)
	}
	rows, err := s.pool.Query(ctx, `
SELECT `+inboxColumns+`
FROM payment_events
-- Parenthesised explicitly. AND binds tighter than OR, so the intended reading
-- happens to be the default one — but a future edit that adds a third disjunct
-- would silently change the meaning, and this is the query an operator uses to
-- find money that has not landed.
WHERE ((cardinality($1::text[]) = 0 AND state <> 'processed')
       OR state = ANY($1::text[]))
  AND ($2::timestamptz IS NULL OR received_at <= $2)
ORDER BY received_at ASC
LIMIT $3`, states, cutoff, limit)
	if err != nil {
		return nil, billing.ErrInternal("list inbox events", err)
	}
	defer rows.Close()
	var out []billing.PaymentEvent
	for rows.Next() {
		ev, serr := scanInboxEvent(rows)
		if serr != nil {
			return nil, billing.ErrInternal("scan inbox event", serr)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ReplayInboxEvent re-opens a non-processed event and audits the action.
//
// It is idempotent BY CONSTRUCTION, not by checking: the command it re-triggers
// is keyed on the deposit, so the ledger refuses a second effect (LG-7)
// regardless of how many times an operator presses the button. That is the only
// property that makes a replay button safe to expose at all.
//
// A `processed` event is refused. Replaying one would not double-credit — the
// ledger stops that — but it would say something false in the audit log ("this
// needed replaying") and hide the real problem, which is that a processed event
// did not have the effect the operator expected. The right tool for that is a
// repair command, and it is not this.
func (s *Store) ReplayInboxEvent(ctx context.Context, providerEventID, actor, onBehalfOf, reason string, now time.Time) (billing.PaymentEvent, error) {
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
		return billing.PaymentEvent{}, billing.ErrInvalidRequest("a replay requires an actor and a reason")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.PaymentEvent{}, billing.ErrInternal("begin inbox replay", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	ev, err := scanInboxEvent(tx.QueryRow(ctx, `
UPDATE payment_events SET
  state            = 'received',
  next_attempt_at  = $2,
  claimed_by       = NULL,
  claimed_at       = NULL,
  claim_expires_at = NULL,
  -- The fencing token advances here too, and this is the case it exists for: a
  -- worker whose lease expired while the operator was pressing replay must not
  -- be able to fail or finish the event afterwards, because either would make
  -- the replay look like it did nothing.
  claim_generation = claim_generation + 1,
  -- The replay MARK. It changes how the drain treats the payload: an operator
  -- replay re-runs HISTORY, so the drain must re-check the provider's CURRENT
  -- state before crediting rather than trusting a stored "paid" claim. A payment
  -- refunded or disputed since it was received must not credit because the bytes
  -- still say it settled once.
  replayed_at      = $2,
  replayed_by      = $3
WHERE provider_event_id = $1 AND state <> 'processed'
RETURNING `+inboxColumns, providerEventID, now, actor))
	if errors.Is(err, pgx.ErrNoRows) {
		var state string
		if serr := tx.QueryRow(ctx,
			`SELECT state FROM payment_events WHERE provider_event_id = $1`, providerEventID).Scan(&state); serr != nil {
			if errors.Is(serr, pgx.ErrNoRows) {
				return billing.PaymentEvent{}, &billing.ProtocolError{
					Code: billing.CodeDepositNotFound, Status: http.StatusNotFound,
					Message: "no inbox event " + providerEventID + " exists", NoStore: true,
				}
			}
			return billing.PaymentEvent{}, billing.ErrInternal("read inbox event state", serr)
		}
		return billing.PaymentEvent{}, &billing.ProtocolError{
			Code: billing.CodeDepositTerminal, Status: http.StatusConflict,
			Message: "inbox event " + providerEventID + " is already processed; " +
				"replaying it would record a repair that did not happen",
			Alert: billingcontract.AlertWarn,
		}
	}
	if err != nil {
		return billing.PaymentEvent{}, translateCommitError(err)
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, on_behalf_of)
VALUES ('inbox_replay', $1, $2, $3, $4::jsonb, $5)`,
		providerEventID, actor, reason,
		mustJSON(map[string]any{
			"event_type":     ev.EventType,
			"prior_attempts": ev.Attempts,
			"prior_error":    ev.LastError,
		}), nullIfEmpty(strings.TrimSpace(onBehalfOf))); err != nil {
		return billing.PaymentEvent{}, translateCommitError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.PaymentEvent{}, translateCommitError(err)
	}
	committed = true
	return ev, nil
}
