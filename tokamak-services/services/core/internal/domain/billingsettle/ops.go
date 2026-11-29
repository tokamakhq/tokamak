package billingsettle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
)

// ── Operator repairs (billing plan §4.4) ────────────────────────────────────
//
// Three verbs, and every one of them writes an AUDIT ROW IN THE SAME TRANSACTION
// as the change it makes.
//
// AT-36 audits the discretionary release "precisely because it is a discretionary
// loss", and the same reasoning covers these: a redrive RE-SENDS a money message,
// a forced dead-letter STOPS one being sent, and a requeue un-stops it. Each is a
// human deciding something about money that the machine declined to decide, and
// an unattributed one is a money movement nobody owns — the same objection AZ-29's
// "until reviewed" makes to an unattributed breaker clear.
//
// The audit is in the transaction rather than logged afterwards because a log line
// is not a record: a crash between the change and the log leaves a repaired row
// with no repairer, which is indistinguishable from a machine that did it.

// The three failure CLASSES a repair can have, so a caller can answer them
// differently.
//
// They exist because collapsing them is a real operational cost: a database outage
// answered as "your request conflicts with the state" tells an operator to stop
// trying while a money message stays parked, and an invalid action answered as a
// server error tells them to retry something the system will never accept. The
// classes are the CALLER's, not the store's — what the operator asked for, what the
// state permits, and what went wrong underneath.
var (
	// ErrRepairInvalid means the COMMAND is malformed: an unknown action, a missing
	// actor or reason, no execution id. Retrying it unchanged is pointless.
	ErrRepairInvalid = errors.New("billingsettle: the repair command is not valid")

	// ErrRepairNotFound means there is no envelope to repair. An attempt with no
	// envelope is a SETTLEMENT problem the reconciler reports as AT-I11, not a
	// delivery one, and the operator's next step is different.
	ErrRepairNotFound = errors.New("billingsettle: there is no resolution envelope to repair")

	// ErrRepairConflict means the envelope's STATE does not permit this repair: it is
	// already delivered, already parked, not parked, or a dispatcher holds a newer
	// claim. The operator has to look again rather than retry.
	ErrRepairConflict = errors.New("billingsettle: the envelope's state does not permit this repair")
)

// RepairAction is the closed set.
type RepairAction string

const (
	// RepairRedrive puts a dead-lettered envelope back in the queue. It is the
	// only path back from the DLQ, and it is what an operator uses after fixing
	// whatever made billing refuse the message — a peer that was misconfigured, a
	// subject that was not provisioned.
	RepairRedrive RepairAction = "redrive"

	// RepairDeadLetter parks an envelope by hand, before its retry schedule has
	// run out. It exists for the case the dispatcher cannot recognise: an operator
	// who KNOWS the message is wrong and wants it out of the queue while they
	// work out what to do, rather than watching it retry for hours.
	//
	// It does NOT resolve anything. The hold is still standing on the billing
	// side, the reconciler still counts the row as unresolved, and the reason is
	// recorded so the next person can see it was a decision rather than a failure.
	RepairDeadLetter RepairAction = "dead_letter"

	// RepairRequeueFromDLQ is RepairRedrive's sibling for a row parked by hand.
	// They are separate actions because they answer different questions in an
	// audit — "this failed and we fixed the cause" versus "we parked this and have
	// changed our minds" — and collapsing them would lose which one happened.
	RepairRequeueFromDLQ RepairAction = "requeue_from_dlq"
)

// RepairCommand is one audited operator action.
type RepairCommand struct {
	ExecutionID uuid.UUID
	Action      RepairAction

	// Actor is REQUIRED. It is the whole reason the audit row exists: a repair
	// nobody owns is a money movement nobody owns.
	Actor string

	// Reason is REQUIRED, for the same reason. "Redriven" is not a reason.
	Reason string
}

// Validate rejects a command the audit could not describe.
func (c RepairCommand) Validate() error {
	if c.ExecutionID == uuid.Nil {
		return fmt.Errorf("%w: a repair needs the execution id it acts on", ErrRepairInvalid)
	}
	switch c.Action {
	case RepairRedrive, RepairDeadLetter, RepairRequeueFromDLQ:
	default:
		return fmt.Errorf("%w: %q is not a repair action; the set is closed so an "+
			"audit row can never describe something the code cannot do", ErrRepairInvalid, c.Action)
	}
	if strings.TrimSpace(c.Actor) == "" {
		return fmt.Errorf("%w: a repair must name its actor; an unattributed money "+
			"movement is one nobody owns", ErrRepairInvalid)
	}
	if strings.TrimSpace(c.Reason) == "" {
		return fmt.Errorf("%w: a repair must state a reason; the audit exists to be "+
			"read by the next person, and \"redriven\" tells them nothing", ErrRepairInvalid)
	}
	return nil
}

// RepairAudit is the append-only record.
type RepairAudit struct {
	ExecutionID uuid.UUID
	Action      RepairAction
	Actor       string
	Reason      string
	// BeforeState is the row as it stood, so the audit answers "what did this
	// change" without a second source.
	BeforeState []byte
	CreatedAt   time.Time
}

// RepairRepository is the write side of the operator verbs.
type RepairRepository interface {
	// Audit appends the record. It MUST run in the caller's ambient transaction,
	// so a repair and its audit commit together or not at all.
	Audit(ctx context.Context, a RepairAudit) error
}

// Ops is the operator surface.
type Ops struct {
	outbox  billingcharge.Repository
	repairs RepairRepository
	uow     billingattempt.UnitOfWork
	clock   Clock
	log     zerolog.Logger
}

// NewOps wires the operator verbs.
func NewOps(outbox billingcharge.Repository, repairs RepairRepository,
	uow billingattempt.UnitOfWork, clock Clock, log zerolog.Logger) *Ops {
	return &Ops{
		outbox: outbox, repairs: repairs, uow: uow, clock: clock,
		log: log.With().Str("component", "billing-settlement-ops").Logger(),
	}
}

// Repair applies one audited command.
//
// The audit is written FIRST, inside the transaction, and that order is
// deliberate: if the change fails, the transaction rolls back and there is no
// audit row for a repair that did not happen; if the audit fails, the change does
// not happen either. Writing it second would be the same atomicity with the
// failure modes reversed, and this way round the audit's own constraints (a
// non-empty actor, a known action) are checked before anything is touched.
func (o *Ops) Repair(ctx context.Context, cmd RepairCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	row, err := o.outbox.Get(ctx, cmd.ExecutionID)
	if err != nil {
		return fmt.Errorf("billingsettle: read the envelope for %s: %w", cmd.ExecutionID, err)
	}
	if row == nil {
		return fmt.Errorf(
			"%w: no envelope exists for %s; an attempt with no envelope is a settlement "+
				"problem rather than a delivery one, and the reconciler reports it as AT-I11",
			ErrRepairNotFound, cmd.ExecutionID)
	}
	if row.DispatchedAt != nil {
		// A DELIVERED resolution is not repairable, and refusing is the point.
		// Re-sending one would present a second CAPTURE for one settlement; billing
		// answers a redelivery with the stored result, so it is usually harmless —
		// but "usually harmless" is not a licence, and an operator who wants that
		// has an unstated reason worth finding out about.
		return fmt.Errorf(
			"%w: the resolution for %s was delivered at %s; a delivered resolution is "+
				"terminal and re-sending it is not a repair", ErrRepairConflict,
			cmd.ExecutionID, row.DispatchedAt)
	}

	now := o.clock.Now()
	return o.uow.Within(ctx, func(txCtx context.Context) error {
		// THE SNAPSHOT IS RE-READ INSIDE THE TRANSACTION, and the one above is kept
		// only for the pre-flight refusals.
		//
		// The audit's whole claim is "this is what the row looked like immediately
		// before I changed it". Reading it outside the transaction let a concurrent
		// dispatcher pass touch the row in between, so the recorded BeforeState could
		// describe a version that was never the predecessor of this write. The
		// mutation itself stays fenced by the storage layer's conflict check either
		// way — what was wrong was the audit trail, which is the thing an operator
		// reads afterwards to find out what happened.
		fresh, err := o.outbox.Get(txCtx, cmd.ExecutionID)
		if err != nil {
			return fmt.Errorf("billingsettle: re-read the envelope for the audit: %w", err)
		}
		if fresh == nil {
			return fmt.Errorf(
				"%w: the envelope for %s vanished between the pre-flight read and the "+
					"repair transaction", ErrRepairConflict, cmd.ExecutionID)
		}
		before, err := snapshotEnvelope(fresh)
		if err != nil {
			return err
		}
		if err := o.repairs.Audit(txCtx, RepairAudit{
			ExecutionID: cmd.ExecutionID,
			Action:      cmd.Action,
			Actor:       cmd.Actor,
			Reason:      cmd.Reason,
			BeforeState: before,
			CreatedAt:   now,
		}); err != nil {
			return fmt.Errorf("billingsettle: write the repair audit: %w", err)
		}

		switch cmd.Action {
		case RepairRedrive, RepairRequeueFromDLQ:
			if row.DeadLetteredAt == nil {
				return fmt.Errorf(
					"%w: the envelope for %s is not dead-lettered, so it is already in the "+
						"queue; redriving a live row would only reset its backoff",
					ErrRepairConflict, cmd.ExecutionID)
			}
			ok, err := o.outbox.Requeue(txCtx, cmd.ExecutionID, now)
			if err != nil {
				return fmt.Errorf("billingsettle: requeue %s: %w", cmd.ExecutionID, err)
			}
			if !ok {
				return fmt.Errorf(
					"%w: the envelope for %s was not requeued; it changed under the repair",
					ErrRepairConflict, cmd.ExecutionID)
			}
		case RepairDeadLetter:
			if row.DeadLetteredAt != nil {
				return fmt.Errorf("%w: the envelope for %s is already dead-lettered",
					ErrRepairConflict, cmd.ExecutionID)
			}
			// The claim generation the row currently carries. A repair that raced a
			// dispatcher mid-send matches zero rows and is reported rather than
			// silently doing nothing.
			ok, err := o.outbox.DeadLetter(txCtx, cmd.ExecutionID, row.ClaimGeneration,
				"parked by "+cmd.Actor+": "+cmd.Reason, now)
			if err != nil {
				return fmt.Errorf("billingsettle: dead-letter %s: %w", cmd.ExecutionID, err)
			}
			if !ok {
				return fmt.Errorf(
					"%w: the envelope for %s was not parked; a dispatcher holds a newer "+
						"claim on it", ErrRepairConflict, cmd.ExecutionID)
			}
		}
		o.log.Warn().
			Str("event", RepairEvent).
			Str("execution_id", cmd.ExecutionID.String()).
			Str("action", string(cmd.Action)).
			Str("actor", cmd.Actor).
			Str("reason", cmd.Reason).
			Msg("an operator repaired a settlement resolution's delivery state")
		return nil
	})
}

// RepairEvent is the stable log event name an audit trail keys on.
const RepairEvent = "billing_settlement_repaired"

// snapshotEnvelope renders the fields an operator needs to see "what changed".
//
// Shared so the audit's BeforeState and any future reader cannot drift apart on
// which fields count as the envelope's state.
func snapshotEnvelope(row *billingcharge.Row) ([]byte, error) {
	b, err := json.Marshal(map[string]any{
		"attempts":           row.Attempts,
		"next_attempt_at":    row.NextAttemptAt,
		"last_error":         row.LastError,
		"dead_lettered_at":   row.DeadLetteredAt,
		"dead_letter_reason": row.DeadLetterReason,
		"claim_generation":   row.ClaimGeneration,
	})
	if err != nil {
		return nil, fmt.Errorf("billingsettle: snapshot the envelope state for the audit: %w", err)
	}
	return b, nil
}
