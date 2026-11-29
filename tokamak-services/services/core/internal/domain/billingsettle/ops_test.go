package billingsettle

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
)

// ── Fakes for the operator surface ──────────────────────────────────────────

type opsOutbox struct {
	row *billingcharge.Row

	requeued    bool
	deadLetter  string
	deadLetterG int64
	// refuseFence makes the fenced write match zero rows, which is what a
	// dispatcher holding a newer claim looks like from here.
	refuseFence bool
}

func (o *opsOutbox) Append(context.Context, billingcharge.Row) error { return nil }

func (o *opsOutbox) ClaimBatch(context.Context, string, time.Time, time.Time, int) ([]billingcharge.Row, error) {
	return nil, nil
}

func (o *opsOutbox) MarkDelivered(context.Context, uuid.UUID, int64, time.Time) (bool, error) {
	return false, nil
}

func (o *opsOutbox) RecordFailure(context.Context, uuid.UUID, int64, string, time.Time) (bool, error) {
	return false, nil
}

func (o *opsOutbox) DeadLetter(_ context.Context, _ uuid.UUID, gen int64, reason string, at time.Time) (bool, error) {
	if o.refuseFence {
		return false, nil
	}
	o.deadLetter, o.deadLetterG = reason, gen
	o.row.DeadLetteredAt = &at
	o.row.DeadLetterReason = reason
	return true, nil
}

func (o *opsOutbox) Get(context.Context, uuid.UUID) (*billingcharge.Row, error) {
	if o.row == nil {
		return nil, nil
	}
	out := *o.row
	return &out, nil
}

func (o *opsOutbox) Requeue(_ context.Context, _ uuid.UUID, at time.Time) (bool, error) {
	if o.row == nil || o.row.DeadLetteredAt == nil {
		return false, nil
	}
	o.requeued = true
	o.row.DeadLetteredAt, o.row.DeadLetterReason = nil, ""
	o.row.NextAttemptAt = at
	return true, nil
}

func (o *opsOutbox) PendingCount(context.Context) (int64, error) { return 0, nil }

func (o *opsOutbox) OldestPendingAge(context.Context, time.Time) (time.Duration, error) {
	return 0, nil
}
func (o *opsOutbox) DeadLetterCount(context.Context) (int64, error) { return 0, nil }

type memRepairs struct{ audits []RepairAudit }

func (m *memRepairs) Audit(_ context.Context, a RepairAudit) error {
	m.audits = append(m.audits, a)
	return nil
}

// plainUOW runs the closure and rolls the audit log back on failure, so the test
// can assert the atomicity Ops.Repair promises.
type plainUOW struct{ repairs *memRepairs }

func (u plainUOW) Within(ctx context.Context, fn func(context.Context) error) error {
	before := len(u.repairs.audits)
	if err := fn(ctx); err != nil {
		u.repairs.audits = u.repairs.audits[:before]
		return err
	}
	return nil
}

func (u plainUOW) InTransaction(context.Context) bool { return false }

func parkedRow(at time.Time) *billingcharge.Row {
	exec, charge := uuid.New(), uuid.New()
	t := at
	return &billingcharge.Row{
		ExecutionID:      exec,
		ChargeEventID:    charge,
		BillingSubjectID: "org_0123456789abcdef",
		Resolution:       billingcontract.ResolutionCapture,
		FenceToken:       1,
		Attempts:         12,
		DeadLetteredAt:   &t,
		DeadLetterReason: "the peer refused twelve times",
		ClaimGeneration:  4,
		CreatedAt:        at,
	}
}

func testOps(outbox *opsOutbox, repairs *memRepairs) *Ops {
	return NewOps(outbox, repairs, plainUOW{repairs: repairs}, &fixedClock{at: testNow}, zerolog.Nop())
}

// ── Tests ───────────────────────────────────────────────────────────────────

// TestARepairMustNameItsActorAndReason.
//
// The audit row is the whole reason these verbs exist as verbs rather than as SQL
// somebody runs: an unattributed money movement is one nobody owns, and "redriven"
// tells the next person nothing.
func TestARepairMustNameItsActorAndReason(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	for _, tc := range []struct {
		name string
		cmd  RepairCommand
	}{
		{"no execution id", RepairCommand{Action: RepairRedrive, Actor: "a", Reason: "b"}},
		{"an unknown action", RepairCommand{ExecutionID: row.ExecutionID,
			Action: "delete_the_evidence", Actor: "a", Reason: "b"}},
		{"no actor", RepairCommand{ExecutionID: row.ExecutionID,
			Action: RepairRedrive, Reason: "b"}},
		{"a blank actor", RepairCommand{ExecutionID: row.ExecutionID,
			Action: RepairRedrive, Actor: "   ", Reason: "b"}},
		{"no reason", RepairCommand{ExecutionID: row.ExecutionID,
			Action: RepairRedrive, Actor: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ops.Repair(context.Background(), tc.cmd); err == nil {
				t.Fatal("the command must be refused")
			}
			if len(repairs.audits) != 0 {
				t.Fatal("a refused command must write no audit row")
			}
			if outbox.requeued {
				t.Fatal("a refused command must change nothing")
			}
		})
	}
}

// TestARedriveRequeuesAndAuditsTogether.
//
// The audit is written FIRST, inside the transaction: if the change fails there is
// no audit row for a repair that did not happen, and if the audit fails the change
// does not happen either.
func TestARedriveRequeuesAndAuditsTogether(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairRedrive,
		Actor:       "ops@example.com",
		Reason:      "the peer was misconfigured and has been fixed",
	}); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if !outbox.requeued {
		t.Fatal("the envelope was not requeued, so the money is still owed")
	}
	if len(repairs.audits) != 1 {
		t.Fatalf("%d audit rows, want 1", len(repairs.audits))
	}
	audit := repairs.audits[0]
	if audit.Actor != "ops@example.com" || audit.Action != RepairRedrive {
		t.Errorf("audit = %+v", audit)
	}
	// BeforeState answers "what did this change" without a second source.
	if len(audit.BeforeState) == 0 {
		t.Fatal("the audit must snapshot the row as it stood")
	}
	if !audit.CreatedAt.Equal(testNow) {
		t.Errorf("audit time = %s, want the injected clock %s", audit.CreatedAt, testNow)
	}
}

// TestADeliveredResolutionIsNotRepairable.
//
// Re-sending one presents a second CAPTURE for one settlement. Billing answers a
// redelivery with the stored result, so it is usually harmless — but "usually
// harmless" is not a licence, and an operator who wants that has an unstated reason
// worth finding out about.
func TestADeliveredResolutionIsNotRepairable(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	row.DeadLetteredAt, row.DeadLetterReason = nil, ""
	delivered := testNow.Add(-time.Minute)
	row.DispatchedAt = &delivered

	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairRedrive,
		Actor:       "ops@example.com",
		Reason:      "just in case",
	}); err == nil {
		t.Fatal("a delivered resolution is terminal and re-sending it is not a repair")
	}
	if len(repairs.audits) != 0 {
		t.Fatal("nothing happened, so nothing is audited")
	}
}

// TestRepairingAnAttemptWithNoEnvelopeIsRefusedWithTheRightDiagnosis.
//
// An attempt with no envelope is a SETTLEMENT problem rather than a delivery one,
// and the reconciler reports it as AT-I11. Answering "requeued" here would tell an
// operator the money was on its way when nothing exists to send.
func TestRepairingAnAttemptWithNoEnvelopeIsRefused(t *testing.T) {
	outbox := &opsOutbox{}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: uuid.New(),
		Action:      RepairRedrive,
		Actor:       "ops@example.com",
		Reason:      "the reconciler flagged it",
	})
	if err == nil {
		t.Fatal("there is nothing to repair")
	}
	if len(repairs.audits) != 0 {
		t.Fatal("nothing happened, so nothing is audited")
	}
}

// TestRedrivingALiveRowIsRefused.
//
// A live row is already in the queue; redriving it would only reset its backoff,
// which looks like progress and is not.
func TestRedrivingALiveRowIsRefused(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	row.DeadLetteredAt, row.DeadLetterReason = nil, ""
	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairRedrive,
		Actor:       "ops@example.com",
		Reason:      "impatient",
	}); err == nil {
		t.Fatal("redriving a row that is already in the queue must be refused")
	}
	// AND THE AUDIT IS ROLLED BACK WITH IT. The audit is written first, so this is
	// the case that proves it is in the transaction rather than merely before it.
	if len(repairs.audits) != 0 {
		t.Fatalf("%d audit rows survive a refused repair; the audit and the change commit "+
			"together or not at all", len(repairs.audits))
	}
}

// TestAManualDeadLetterParksWithoutResolvingAnything.
//
// It exists for the case the dispatcher cannot recognise: an operator who KNOWS the
// message is wrong and wants it out of the queue while they work out what to do. It
// does not resolve anything — the hold is still standing, and the reconciler still
// counts the row as unresolved.
func TestAManualDeadLetterParksWithoutResolvingAnything(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	row.DeadLetteredAt, row.DeadLetterReason = nil, ""
	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairDeadLetter,
		Actor:       "ops@example.com",
		Reason:      "the subject was deleted and this needs a manual decision",
	}); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if outbox.row.DeadLetteredAt == nil {
		t.Fatal("the row was not parked")
	}
	// The reason names the ACTOR, so the DLQ listing itself says this was a decision
	// rather than a failure.
	if !strings.Contains(outbox.deadLetter, "ops@example.com") ||
		!strings.Contains(outbox.deadLetter, "manual decision") {
		t.Errorf("dead-letter reason = %q; it must record who parked it and why",
			outbox.deadLetter)
	}
	// The fenced write used the generation the row carried, so a repair that raced a
	// dispatcher mid-send matches zero rows rather than silently winning.
	if outbox.deadLetterG != 4 {
		t.Errorf("the park was fenced on generation %d, want the row's own 4", outbox.deadLetterG)
	}
	if outbox.row.DispatchedAt != nil {
		t.Fatal("parking a row must not mark it delivered")
	}
}

// TestARepairThatLosesTheFenceIsReportedRatherThanSilent.
//
// A dispatcher holding a newer claim means the repair's fenced write matches zero
// rows. Reporting it is the difference between "your park did not happen" and a
// operator believing a message is out of the queue when it is mid-flight.
func TestARepairThatLosesTheFenceIsReportedRatherThanSilent(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	row.DeadLetteredAt, row.DeadLetterReason = nil, ""
	outbox := &opsOutbox{row: row, refuseFence: true}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairDeadLetter,
		Actor:       "ops@example.com",
		Reason:      "racing a dispatcher",
	}); err == nil {
		t.Fatal("a repair whose fenced write matched nothing must be reported")
	}
	if len(repairs.audits) != 0 {
		t.Fatal("the audit must roll back with the change that did not happen")
	}
}

// TestRequeueFromDLQIsADistinctAuditAction.
//
// It and RepairRedrive answer different questions in an audit — "this failed and we
// fixed the cause" versus "we parked this and have changed our minds" — and
// collapsing them would lose which one happened.
func TestRequeueFromDLQIsADistinctAuditAction(t *testing.T) {
	row := parkedRow(testNow.Add(-time.Hour))
	outbox := &opsOutbox{row: row}
	repairs := &memRepairs{}
	ops := testOps(outbox, repairs)

	if err := ops.Repair(context.Background(), RepairCommand{
		ExecutionID: row.ExecutionID,
		Action:      RepairRequeueFromDLQ,
		Actor:       "ops@example.com",
		Reason:      "we parked this while investigating and it is fine to send",
	}); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if !outbox.requeued {
		t.Fatal("the row was not requeued")
	}
	if repairs.audits[0].Action != RepairRequeueFromDLQ {
		t.Errorf("audit action = %s, want %s", repairs.audits[0].Action, RepairRequeueFromDLQ)
	}
}
