// Package billingsettlerepo implements the ADR-0002 settlement ports for
// PostgreSQL: the AT-18 resolution, the AT-4 shadow observation, the audited
// operator repairs and the reconciliation cursor.
//
// Every write joins the caller's ambient transaction. AT-17 makes the settlement
// ONE transaction, and a writer on its own connection would leave a settled
// attempt with no resolution after a rollback — or a resolution for a settlement
// that rolled back, which is a financial statement for a charge that never
// happened.
package billingsettlerepo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/billingcontract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// PostgresRepository implements every settlement-side port.
//
// One type for four ports rather than four types, because they share one handle
// and one transaction and are always wired together — and because the ports stay
// SEPARATE in the domain, which is where the separation earns its keep: the
// settler holds Observations without holding Outbox, so "a shadow attempt is
// never debited" is a property of what it can reach.
type PostgresRepository struct {
	db *transaction.Database
}

var (
	_ billingsettle.Resolutions         = (*PostgresRepository)(nil)
	_ billingsettle.Observations        = (*PostgresRepository)(nil)
	_ billingsettle.RepairRepository    = (*PostgresRepository)(nil)
	_ billingsettle.ReconcileRepository = (*PostgresRepository)(nil)
)

// NewPostgresRepository binds the repository to the transaction-aware handle.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// ── Resolutions (AT-18, AT-35, AT-38) ──────────────────────────────────────

// Insert writes the resolution in the caller's transaction.
//
// A DUPLICATE ON execution_id IS ErrAlreadySettled. AT-35 makes uniqueness
// structural — "two resolutions for one attempt MUST be impossible, not merely
// unlikely" — and the primary key IS that enforcement, so a second insert is a
// writer that lost a race rather than a broken database. The settle transaction
// answers it by aborting and reading back the winner's resolution (AT-38).
func (r *PostgresRepository) Insert(ctx context.Context, res billingsettle.Resolution) error {
	rec := dbschema.DtoEBillingSettlementResolution(res)
	out := r.conn(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "execution_id"}}, DoNothing: true}).
		Create(&rec)
	if out.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to write the settlement resolution",
			out.Error,
			"a3f57c19-6082-4b4d-91e6-c7de35b8407a")
	}
	if out.RowsAffected == 0 {
		return fmt.Errorf("%w: execution %s", billingsettle.ErrAlreadySettled, res.ExecutionID)
	}
	return nil
}

// Get returns the stored resolution, or (nil, nil) when there is none.
func (r *PostgresRepository) Get(ctx context.Context, executionID uuid.UUID) (*billingsettle.Resolution, error) {
	var rec dbschema.BillingSettlementResolution
	err := r.conn(ctx).Where("execution_id = ?", executionID).Take(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// An unsettled attempt has no resolution. That is a legitimate answer, so it
		// is not an error — the caller distinguishes it (the reconciler reports an
		// absent one on a SETTLED attempt as AT-I3).
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read the settlement resolution",
			err,
			"0b96e2d4-73a1-4a58-8c30-e12a7b45d906")
	}
	out := rec.EtoD()
	return &out, nil
}

// ── Observations (AT-4, AT-I10) ────────────────────────────────────────────

// Record writes the shadow counterfactual.
//
// ON CONFLICT DO NOTHING and no error on a duplicate, which is the opposite of the
// resolution's behaviour and for a reason: the observation is EVIDENCE rather than
// a financial statement, its uniqueness is a convenience rather than an invariant
// anybody reasons from, and a redelivered shadow settlement should be a no-op
// rather than a failure that leaves a SETTLED shadow attempt looking unresolved.
func (r *PostgresRepository) Record(ctx context.Context, o billingsettle.Observation) error {
	rec := dbschema.DtoEBillingShadowObservation(o)
	err := r.conn(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "execution_id"}}, DoNothing: true}).
		Create(&rec).Error
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to write the shadow observation",
			err,
			"5c81d073-9a24-4e6b-b8f5-2701ace93b48")
	}
	return nil
}

// ── The repair audit ───────────────────────────────────────────────────────

// Audit appends the operator's record in the caller's transaction.
//
// It is append-only in the database (the schema's trigger), so there is no
// Update and no Delete here: a repair log an operator can edit is not a log.
func (r *PostgresRepository) Audit(ctx context.Context, a billingsettle.RepairAudit) error {
	before := a.BeforeState
	if len(before) == 0 {
		// The column is NOT NULL and jsonb, so an empty snapshot has to be a
		// well-formed empty object rather than nothing. An absent snapshot is also
		// worth being able to tell from an empty one, which is why the caller always
		// marshals something.
		before = []byte(`{}`)
	}
	rec := dbschema.BillingSettlementRepair{
		ExecutionID: a.ExecutionID,
		Action:      string(a.Action),
		Actor:       a.Actor,
		Reason:      a.Reason,
		BeforeState: before,
		CreatedAt:   a.CreatedAt,
	}
	if err := r.conn(ctx).Create(&rec).Error; err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to write the settlement repair audit",
			err,
			"d92c4a68-1b70-4a35-8e94-c05b1d7e2a63")
	}
	return nil
}

// ── The reconciliation cursor and its reads ────────────────────────────────

// Watermark reads the forward cursor.
func (r *PostgresRepository) Watermark(ctx context.Context) (time.Time, *uuid.UUID, error) {
	var rec dbschema.BillingReconcileWatermark
	err := r.conn(ctx).Where("id = true").Take(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// The migration seeds the singleton, so an absent row means somebody deleted
		// it. Starting from the beginning of time is the safe answer: the pass is
		// larger than it needed to be, and nothing is skipped.
		return time.Time{}, nil, nil
	}
	if err != nil {
		return time.Time{}, nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read the reconciliation watermark",
			err,
			"f4a3b719-8d26-4c50-9e17-3b62a0d84e95")
	}
	return rec.WatermarkSettledAt, rec.WatermarkExecutionID, nil
}

// AdvanceWatermark moves the cursor and records what the pass saw.
//
// THE UPDATE IS CONDITIONAL ON NOT MOVING BACKWARDS. Two replicas can run a pass
// concurrently, and the slower one would otherwise rewind the cursor to where its
// own batch ended — which does not merely re-check rows (harmless) but can then
// skip FORWARD past a row the faster pass had already flagged, because the flag
// lives in the cursor's position rather than on the row.
func (r *PostgresRepository) AdvanceWatermark(ctx context.Context, at time.Time, id *uuid.UUID,
	checked, inconsistent int64, ranAt time.Time) error {
	updates := map[string]any{
		"last_run_at":       ranAt,
		"last_checked":      checked,
		"last_inconsistent": inconsistent,
		"updated_at":        ranAt,
	}
	// The counters are recorded unconditionally — they describe THIS pass — while
	// the cursor only moves forward.
	res := r.conn(ctx).
		Model(&dbschema.BillingReconcileWatermark{}).
		Where("id = true").
		Updates(updates)
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to record the reconciliation pass",
			res.Error,
			"1e70c8a5-4b93-4d26-8f51-9a30b7e2c46d")
	}
	if at.IsZero() {
		return nil
	}
	cursor := map[string]any{
		"watermark_settled_at":   at,
		"watermark_execution_id": id,
	}
	if err := r.conn(ctx).
		Model(&dbschema.BillingReconcileWatermark{}).
		Where("id = true AND watermark_settled_at <= ?", at).
		Updates(cursor).Error; err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to advance the reconciliation watermark",
			err,
			"8b25d3f0-6c14-4e79-a2b8-70d5619ca38f")
	}
	return nil
}

// HistoricalPage claims the singleton cursor with SKIP LOCKED. The row lock,
// page read, callback and cursor write share a transaction, so another replica
// cannot scan this page and a failed pass cannot advance the cursor.
func (r *PostgresRepository) HistoricalPage(ctx context.Context, limit int, consume func([]billingsettle.SettledRow) error) error {
	err := r.db.WithinTransaction(ctx, func(ctx context.Context) error {
		var cursor struct {
			HistorySettledAt   *time.Time
			HistoryExecutionID *uuid.UUID
		}
		result := r.conn(ctx).Raw(`SELECT history_settled_at, history_execution_id
            FROM billing_reconcile_watermark WHERE id = true FOR UPDATE SKIP LOCKED`).Scan(&cursor)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			var exists bool
			if err := r.conn(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM billing_reconcile_watermark WHERE id = true)`).Scan(&exists).Error; err != nil {
				return err
			}
			if !exists {
				return errors.New("historical reconciliation cursor missing")
			}
			return nil // Another replica or the forward pass owns the cursor.
		}
		var at time.Time
		if cursor.HistorySettledAt != nil {
			at = *cursor.HistorySettledAt
		}
		rows, err := r.SettledSince(ctx, at, cursor.HistoryExecutionID, limit)
		if err != nil {
			return err
		}
		if err := consume(rows); err != nil {
			return err
		}
		var nextAt *time.Time
		var nextID *uuid.UUID
		if len(rows) > 0 {
			last := rows[len(rows)-1]
			nextAt, nextID = &last.StateChangedAt, &last.ExecutionID
		}
		return r.conn(ctx).Exec(`UPDATE billing_reconcile_watermark
            SET history_settled_at = ?, history_execution_id = ? WHERE id = true`, nextAt, nextID).Error
	})
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal,
			"failed to visit historical reconciliation page", err, "9323c52f-0144-4fae-9a64-91cf523280a4")
	}
	return nil
}

// SettledSince returns settled attempts forward from the watermark, joined to
// everything core can check them against.
//
// ONE QUERY WITH FOUR LEFT JOINS, and the joins are LEFT because the ABSENCES are
// what the checks are about: a settled attempt with no resolution (AT-I3), a
// billable resolution with no envelope (AT-I11), a shadow settlement with no
// observation (AT-4), a settlement with no usage row (EX-3). An inner join would
// make every one of those disappear from the result set — the reconciler would go
// green precisely on the rows it exists to find.
//
// The token_usage count is a correlated subquery rather than a fifth join,
// because the check is on the COUNT (both zero and two are violations, and they
// are different ones) and a join would multiply the outer row instead.
//
// The cursor is the PAIR (state_changed_at, execution_id): two attempts can settle
// in the same microsecond, and a timestamp-only cursor would either re-check one
// forever or skip one silently.
func (r *PostgresRepository) SettledSince(ctx context.Context, at time.Time, id *uuid.UUID, limit int) ([]billingsettle.SettledRow, error) {
	if limit <= 0 {
		limit = 500
	}
	type scanRow struct {
		ExecutionID      uuid.UUID
		StateChangedAt   time.Time
		AdmissionKind    string
		ChargeEventID    *uuid.UUID
		BillingSubjectID string
		AttemptFence     int64

		ResolutionKind           *string
		ResolutionFence          *int64
		ResolutionChargeEventID  *uuid.UUID
		ResolutionCustomerCharge *string
		ResolutionRatedActual    *string
		ResolutionPricingVersion *string
		ResolutionPolicyVersion  *string
		ResolutionCurrency       *string
		ResolutionEvidenceKind   *string
		ResolutionLossKind       *string
		ResolutionRatedKnown     *bool
		ResolutionEpoch          *time.Time

		EnvelopeFence        *int64
		EnvelopeDispatchedAt *time.Time
		EnvelopeDeadAt       *time.Time
		EnvelopePresent      bool
		// Read out of the stored PAYLOAD, not off the row's scalar index columns —
		// see billingsettle.SettledRow for why comparing the index against itself
		// would report green while the wire message moved money somewhere else.
		EnvelopeChargeEventID    *string
		EnvelopeResolutionKind   *string
		EnvelopeRowSubject       *string
		EnvelopeCustomerCharge   *string
		EnvelopeRatedActual      *string
		EnvelopePricingVersion   *string
		EnvelopePolicyVersion    *string
		EnvelopeCurrency         *string
		EnvelopeEvidenceKind     *string
		EnvelopeLossKind         *string
		EnvelopeRatedKnown       *bool
		EnvelopeEpochRaw         *string
		EnvelopeFenceInPayload   *int64
		EnvelopeVersion          *int
		EnvelopeRowChargeEventID *uuid.UUID

		ObservationPresent bool
		UsageRows          int
		UsageCost          *string
		UsageSealed        *bool
		UsageRollupShort   *bool
	}
	var rows []scanRow

	cursorID := uuid.Nil
	if id != nil {
		cursorID = *id
	}
	err := r.conn(ctx).Raw(`
WITH batch AS (
    -- THE PAGE, computed once: cursor-ordered and bounded here so that everything
    -- derived below scales with this page and not with the table.
    SELECT a.execution_id, a.state_changed_at, a.admission_kind, a.charge_event_id,
           a.billing_subject_id, a.settlement_fence_token
      FROM billing_attempts a
     WHERE a.state = ?
       AND (a.state_changed_at, a.execution_id) > (?, ?)
     ORDER BY a.state_changed_at ASC, a.execution_id ASC
     LIMIT ?
),
usage_row AS (
    -- One token_usage row per attempt (the same one-row read the per-row columns
    -- always made), carrying the five-minute bucket its created_at falls in, with
    -- the same arithmetic record_usage_batch and 000087 bucket by.
    SELECT DISTINCT ON (u.execution_id)
           u.execution_id, u.estimated_cost_usd, u.settled_at,
           u.user_id, u.project_id, u.model, u.provider,
           u.organization_id, u.team_id, u.api_key_id,
           date_trunc('hour', u.created_at)
             + (floor(extract(minute FROM u.created_at) / 5) * interval '5 minutes')
                                                        AS bucket_start
      FROM token_usage u
      JOIN batch b ON b.execution_id = u.execution_id
     ORDER BY u.execution_id
),
buckets AS (
    SELECT DISTINCT bucket_start FROM usage_row
),
short AS (
    -- B2: every bucket this page touches, asked ONCE whether it is short of its
    -- sealed source rows. The verb is 000087's settled_usage_rollup_shortfall,
    -- which aggregates every key group in the window it is given — so it is
    -- called per DISTINCT bucket rather than per row, and a busy window with five
    -- hundred settled rows in one bucket costs one aggregation, not five hundred.
    -- The bucket it was asked about travels with each answer, so the join below
    -- compares an expression to itself rather than to the function's own
    -- (UTC-fixed) bucket_time. The runtime keeps SELECT on the three tables after
    -- the boundary, so this reads under the runtime role.
    SELECT bk.bucket_start AS asked_bucket, sf.*
      FROM buckets bk
      CROSS JOIN LATERAL settled_usage_rollup_shortfall(
               bk.bucket_start, bk.bucket_start + interval '5 minutes') sf
     WHERE sf.rollup = 'token_usage_5min'
)
SELECT a.execution_id                                   AS execution_id,
       a.state_changed_at                               AS state_changed_at,
       a.admission_kind                                 AS admission_kind,
       a.charge_event_id                                AS charge_event_id,
       a.billing_subject_id                             AS billing_subject_id,
       a.settlement_fence_token                         AS attempt_fence,
       r.resolution                                     AS resolution_kind,
       r.fence_token                                    AS resolution_fence,
       r.charge_event_id                                AS resolution_charge_event_id,
       r.customer_charge::text                          AS resolution_customer_charge,
       r.rated_actual::text                             AS resolution_rated_actual,
       r.pricing_version                                AS resolution_pricing_version,
       r.settlement_policy_version                      AS resolution_policy_version,
       r.currency                                       AS resolution_currency,
       r.evidence_kind                                  AS resolution_evidence_kind,
       r.loss_kind                                      AS resolution_loss_kind,
       r.rated_actual_known                             AS resolution_rated_known,
       r.operation_epoch                                AS resolution_epoch,
       o.fence_token                                    AS envelope_fence,
       o.dispatched_at                                  AS envelope_dispatched_at,
       o.dead_lettered_at                               AS envelope_dead_at,
       (o.execution_id IS NOT NULL)                     AS envelope_present,
       -- EVERY ENVELOPE FIELD COMES OUT OF THE STORED PAYLOAD, not off the row's
       -- scalar columns. Those columns are an INDEX — they exist so the dispatcher can
       -- route and this query can join without parsing json — and comparing them
       -- against the settlement would be comparing the index to itself. The payload is
       -- what is SENT: ADR-0001 §6 compares operations as the strings it carries, so a
       -- divergence there is money moving somewhere the resolution does not record,
       -- and an absent field is a message billing refuses outright (AT-19c).
       (o.envelope ->> 'charge_event_id')               AS envelope_charge_event_id,
       (o.envelope ->> 'resolution')                    AS envelope_resolution_kind,
       -- The SUBJECT comes off the row's own column: AT-19c's payload does not carry
       -- one, because the authorization is named by the charge event and the URL is
       -- derived from it. The column is an index the operator surface reads.
       o.billing_subject_id                             AS envelope_row_subject,
       (o.envelope ->> 'customer_charge')               AS envelope_customer_charge,
       (o.envelope ->> 'rated_actual')                  AS envelope_rated_actual,
       (o.envelope ->> 'pricing_version')               AS envelope_pricing_version,
       (o.envelope ->> 'settlement_policy_version')     AS envelope_policy_version,
       (o.envelope ->> 'currency')                      AS envelope_currency,
       (o.envelope ->> 'evidence_kind')                 AS envelope_evidence_kind,
       (o.envelope ->> 'loss_kind')                     AS envelope_loss_kind,
       -- NO THROWING CASTS. A malformed value in ONE stored envelope would abort the
       -- whole batch, so one corrupted row could blind reconciliation for every row
       -- behind it — a checker that fails closed on its own input is worse than one
       -- that reports the corruption. Every extraction is guarded by jsonb_typeof and
       -- yields NULL instead of raising; the epoch travels as TEXT and is parsed in
       -- Go, where a failure becomes a finding about that row.
       CASE WHEN jsonb_typeof(o.envelope -> 'rated_actual_known') = 'boolean'
            THEN (o.envelope -> 'rated_actual_known')::boolean END
                                                        AS envelope_rated_known,
       (o.envelope ->> 'operation_epoch')                AS envelope_epoch_raw,
       -- NO QUESTION MARKS ANYWHERE IN THIS STATEMENT, which is why the patterns use
       -- [-]{0,1} rather than the obvious optional-minus form, and why this comment is
       -- worded around the character too. gorm substitutes every one of them in raw
       -- SQL as a bind placeholder — inside string literals and inside SQL comments
       -- alike — so the readable form is a syntax error rather than a regex, and it
       -- aborts the very scan these guards exist to keep running. The e2e caught it.
       --
       -- jsonb_typeof = 'number' is NOT enough on its own: a JSON number outside
       -- bigint's range still raises on the cast, and a fractional one is rounded into
       -- something that looks like a valid fence. So each value is checked for
       -- integrality by pattern and then for RANGE against the exact type bound.
       --
       -- The range test is a numeric comparison rather than a digit count, because a
       -- digit count is the wrong shape: it would reject 9223372036854775807, a
       -- perfectly valid fence, as unreadable — a checker reporting corruption that is
       -- not there is its own failure. Casting to numeric first is safe: a jsonb number
       -- IS a numeric, so the intermediate cast cannot raise for any input this branch
       -- accepts. A value that fails either test yields NULL — a finding about one row
       -- — instead of aborting the batch and blinding the check for every row behind it.
       -- NESTED CASE, not a chain of ANDs. PostgreSQL does not promise the evaluation
       -- order of boolean subexpressions, so a cast guarded by an AND is not guarded:
       -- the planner may reach it first and a malformed value aborts the batch anyway,
       -- which is precisely the isolation this exists to provide. A CASE arm, by
       -- contrast, is evaluated only when its branch is taken.
       CASE WHEN jsonb_typeof(o.envelope -> 'fence_token') = 'number' THEN
            CASE WHEN (o.envelope ->> 'fence_token') ~ '^[-]{0,1}[0-9]+$' THEN
                 CASE WHEN (o.envelope ->> 'fence_token')::numeric
                           BETWEEN -9223372036854775808 AND 9223372036854775807
                      THEN (o.envelope ->> 'fence_token')::bigint END
            END
       END                                              AS envelope_fence_in_payload,
       CASE WHEN jsonb_typeof(o.envelope -> 'v') = 'number' THEN
            CASE WHEN (o.envelope ->> 'v') ~ '^[-]{0,1}[0-9]+$' THEN
                 CASE WHEN (o.envelope ->> 'v')::numeric
                           BETWEEN -2147483648 AND 2147483647
                      THEN (o.envelope ->> 'v')::int END
            END
       END                                              AS envelope_version,
       -- The DISPATCHER's routing fact: the URL it POSTs to is derived from this
       -- column, so it is compared as well as the payload's own copy.
       o.charge_event_id                                AS envelope_row_charge_event_id,
       (s.execution_id IS NOT NULL)                     AS observation_present,
       (SELECT count(*) FROM token_usage u
         WHERE u.execution_id = a.execution_id)::int    AS usage_rows,
       -- AT-30: the cost the CUSTOMER is shown. Rendered from numeric(24,12), which
       -- Postgres emits with all twelve digits — the same shape the resolution's own
       -- column and the envelope's decimal string carry, so the three are directly
       -- comparable.
       u.estimated_cost_usd::text                       AS usage_cost,
       -- NULL, not false, when there is no usage row: the Go side reads a nil as
       -- "nothing to say", which is what an absent row is.
       CASE WHEN u.execution_id IS NOT NULL
            THEN u.settled_at IS NOT NULL END           AS usage_sealed,
       -- B2: is this row's OWN bucket short, for this row's key group. The bucket's
       -- answer was computed once in the short CTE; this filters it to the row's
       -- key group with the same COALESCEs record_usage_batch keys the bucket by.
       -- A per-row check is not writable (a bucket is a SUM); the bucket against
       -- its sources is.
       CASE WHEN u.execution_id IS NOT NULL THEN EXISTS (
            SELECT 1
              FROM short sf
             WHERE sf.asked_bucket = u.bucket_start
               AND sf.user_id = u.user_id::text
               AND sf.project_id = COALESCE(u.project_id, '')::text
               AND sf.model = u.model::text
               AND sf.provider = u.provider::text
               AND sf.organization_id = COALESCE(u.organization_id, 0)
               AND sf.team_id = COALESCE(u.team_id, 0)
               AND sf.api_key_id = COALESCE(u.api_key_id, '00000000-0000-0000-0000-000000000000'))
       END                                              AS usage_rollup_short
  FROM batch a
  LEFT JOIN usage_row                      u ON u.execution_id = a.execution_id
  LEFT JOIN billing_settlement_resolutions r ON r.execution_id = a.execution_id
  LEFT JOIN billing_charge_outbox          o ON o.execution_id = a.execution_id
  LEFT JOIN billing_shadow_observations    s ON s.execution_id = a.execution_id
 ORDER BY a.state_changed_at ASC, a.execution_id ASC`,
		string(billingcontract.AttemptSettled), at, cursorID, limit).Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read settled attempts for reconciliation",
			err,
			"6d40e97b-3a15-4c82-b7f6-0e29d5183ba4")
	}

	out := make([]billingsettle.SettledRow, 0, len(rows))
	for i := range rows {
		row := rows[i]
		kind := billingcontract.SettlementResolution("")
		if row.ResolutionKind != nil {
			kind = billingcontract.SettlementResolution(*row.ResolutionKind)
		}
		out = append(out, billingsettle.SettledRow{
			ExecutionID:              row.ExecutionID,
			StateChangedAt:           row.StateChangedAt,
			AdmissionKind:            billingcontract.AdmissionKind(row.AdmissionKind),
			ChargeEventID:            row.ChargeEventID,
			BillingSubjectID:         row.BillingSubjectID,
			AttemptFence:             row.AttemptFence,
			ResolutionKind:           kind,
			ResolutionFence:          row.ResolutionFence,
			ResolutionChargeEventID:  row.ResolutionChargeEventID,
			ResolutionCustomerCharge: canonicalOrEmpty(row.ResolutionCustomerCharge),
			ResolutionRatedActual:    canonicalOrEmpty(row.ResolutionRatedActual),
			ResolutionPricingVersion: stringOrEmpty(row.ResolutionPricingVersion),
			ResolutionPolicyVersion:  stringOrEmpty(row.ResolutionPolicyVersion),
			ResolutionCurrency:       stringOrEmpty(row.ResolutionCurrency),
			ResolutionEvidenceKind:   stringOrEmpty(row.ResolutionEvidenceKind),
			ResolutionLossKind:       stringOrEmpty(row.ResolutionLossKind),
			ResolutionRatedKnown:     row.ResolutionRatedKnown,
			ResolutionEpoch:          row.ResolutionEpoch,
			EnvelopePresent:          row.EnvelopePresent,
			EnvelopeFence:            row.EnvelopeFence,
			EnvelopeDelivered:        row.EnvelopeDispatchedAt != nil,
			EnvelopeDeadLettered:     row.EnvelopeDeadAt != nil,
			EnvelopeChargeEventID:    stringOrEmpty(row.EnvelopeChargeEventID),
			EnvelopeResolutionKind:   stringOrEmpty(row.EnvelopeResolutionKind),
			EnvelopeRowSubject:       stringOrEmpty(row.EnvelopeRowSubject),
			EnvelopeCustomerCharge:   canonicalOrEmpty(row.EnvelopeCustomerCharge),
			EnvelopeRatedActual:      canonicalOrEmpty(row.EnvelopeRatedActual),
			EnvelopePricingVersion:   stringOrEmpty(row.EnvelopePricingVersion),
			EnvelopePolicyVersion:    stringOrEmpty(row.EnvelopePolicyVersion),
			EnvelopeCurrency:         stringOrEmpty(row.EnvelopeCurrency),
			EnvelopeEvidenceKind:     stringOrEmpty(row.EnvelopeEvidenceKind),
			EnvelopeLossKind:         stringOrEmpty(row.EnvelopeLossKind),
			EnvelopeRatedKnown:       row.EnvelopeRatedKnown,
			EnvelopeEpoch:            parseEnvelopeEpoch(row.EnvelopeEpochRaw),
			EnvelopeEpochRaw:         stringOrEmpty(row.EnvelopeEpochRaw),
			EnvelopeFenceInPayload:   row.EnvelopeFenceInPayload,
			EnvelopeVersion:          intOrZero(row.EnvelopeVersion),
			EnvelopeRowChargeEventID: idOrEmpty(row.EnvelopeRowChargeEventID),
			ObservationPresent:       row.ObservationPresent,
			UsageRows:                row.UsageRows,
			UsageRollupShort:         row.UsageRollupShort != nil && *row.UsageRollupShort,
			UsageCost:                canonicalOrEmpty(row.UsageCost),
			UsageSealed:              row.UsageSealed != nil && *row.UsageSealed,
		})
	}
	return out, nil
}

// UndeliveredEnvelopeCount and DeadLetteredCount are the outstanding-money
// figures for the report. They are separate because the remedies differ: the
// first drains on its own, the second needs a human.
func (r *PostgresRepository) UndeliveredEnvelopeCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).Table("billing_charge_outbox").
		Where("dispatched_at IS NULL AND dead_lettered_at IS NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count undelivered resolutions",
			err,
			"c58a10e6-9b47-4d23-8570-1f2e6b03da79")
	}
	return n, nil
}

// DeadLetteredCount is the standing DLQ depth.
func (r *PostgresRepository) DeadLetteredCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).Table("billing_charge_outbox").
		Where("dead_lettered_at IS NOT NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count dead-lettered resolutions",
			err,
			"9f13b7c2-508d-4a61-be94-3c07d21ae5f8")
	}
	return n, nil
}

// stringOrEmpty reads a nullable text column. Absent is the empty string, which the
// checks treat as "no opinion" rather than as a mismatch: a shadow settlement has no
// envelope at all, and comparing its absent fields would flag the correct state.
func stringOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// canonicalOrEmpty renders an amount the way the protocol compares it.
//
// The two sides come from different places — `numeric(24,12)::text` from the
// resolution and a decimal STRING out of the stored envelope json — and Postgres
// renders numeric(24,12) with all twelve digits, which is exactly what
// billingsettle.Canonical produces. So they are directly comparable, and a
// difference is a real one rather than a rendering artefact. An absent value stays
// empty and is not compared.
func canonicalOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

// intOrZero reads a nullable integer column. Absent is zero, which for the envelope
// version is itself a violation the checker reports — a stored payload with no `v`
// is one no build can safely deliver.
func intOrZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// idOrEmpty renders a nullable uuid column. Absent is the empty string, which the
// checks report as a missing required field rather than silently skipping.
func idOrEmpty(v *uuid.UUID) string {
	if v == nil {
		return ""
	}
	return v.String()
}

// parseEnvelopeEpoch reads the payload's instant, answering nil for anything it
// cannot read.
//
// It is Go rather than a SQL cast because a malformed value has to become a FINDING
// about one row instead of an error that aborts the batch — one corrupted envelope
// must not blind reconciliation for every row behind it. The raw text travels
// alongside so the finding can quote what the payload actually said.
func parseEnvelopeEpoch(raw *string) *time.Time {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if at, err := time.Parse(layout, *raw); err == nil {
			return &at
		}
	}
	return nil
}
