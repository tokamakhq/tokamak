package billingsettle

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
)

// ── Row-level reconciliation (billing plan §4.4) ────────────────────────────
//
// The invariant the plan asks for is "every SETTLED billable attempt ↔ exactly
// one resolution outcome". Half of that is the BILLING side's — a CAPTURE
// corresponds to exactly one charge effect in the ledger, which is ADR-0003's own
// invariant and is checked by billing's CheckWalletInvariants — and this is the
// CORE side's half, which is everything core can prove without asking the peer:
//
//	AT-I3   every SETTLED attempt has exactly one resolution
//	AT-18   the resolution's kind is consistent with the admission kind
//	AT-3    the resolution resolves THIS attempt's authorization and no other
//	AT-I11  a billable resolution has exactly one outbox envelope
//	AT-19   the envelope's PAYLOAD — charge event, resolution kind, both versions,
//	        currency, both money figures, the evidence semantics, the epoch and the
//	        fence — is what the resolution recorded, and every required field is
//	        present ON BOTH SIDES (AT-19c). The outbox row's own ROUTING columns are
//	        checked separately, because the dispatcher derives the URL from them
//	AT-30   `usage.cost` is the customer charge the settlement decided
//	AT-19b  that envelope is TERMINAL — delivered, or dead-lettered and visible
//	AT-25   the fence token agrees across attempt, resolution and envelope
//	AT-I10  a SHADOW/FREE resolution has NO envelope and one observation
//	A0 EX-3 the token_usage row is keyed on THIS attempt's execution_id, and
//	        exactly one exists
//
// THE CROSS-ROW COMPARISONS ARE THE POINT OF THE AT-3 AND AT-19 LINES. Every
// per-row check can pass while the resolution and the envelope name a DIFFERENT
// authorization from the attempt: the fences agree, the envelope is delivered, one
// usage row exists. Authorization Y is then debited and attempt X's hold stands
// forever, and a checker that only looked at each row on its own would call it
// green.
//
// # Why it runs forward from a watermark
//
// The alternative is a full-table pass, which is affordable nightly and not
// continuously — and nightly is the wrong cadence for an invariant whose
// violations are money. Forward from a watermark makes the cost proportional to
// what has settled since the last pass, so it can run every minute.
//
// THE WATERMARK ONLY ADVANCES PAST ROWS PROVED CONSISTENT. A pass that finds a
// discrepancy leaves it where it was, so the next pass re-examines the same row
// and the alarm keeps firing until the repair lands. That is the difference
// between a reconciler and a report: a report tells you once.
//
// # Why the envelope has to be TERMINAL and not merely present
//
// An envelope that exists and has never been delivered is a settled charge
// billing has not been told about — a hold still standing, or a debit never
// taken. Counting its mere existence as consistency would make the reconciler
// green over exactly the failure it exists to find. A DEAD-LETTERED envelope is
// counted as terminal-but-unresolved: the money is still owed, and it is reported
// separately because the remedy is different (an operator redrive, not a wait).

// Finding is one inconsistency.
type Finding struct {
	ExecutionID uuid.UUID
	// Rule is the ADR clause the row violates, so an alert names the contract
	// rather than describing the symptom.
	Rule string
	// Detail is for an operator. It never contains a money figure rendered from
	// the contract's own type — see Money.Validate on why that text is logged with
	// its scale labelled instead.
	Detail string
}

// Report is one reconciliation pass.
type Report struct {
	Checked int64
	// Findings is capped: a systemic break would otherwise produce one alert per
	// settled row and bury the first, which is the one that says what happened.
	Findings []Finding
	// Inconsistent counts every finding, including the ones past the cap, so the
	// metric is not truncated along with the list.
	Inconsistent int64

	// Advanced reports the watermark this pass moved to. It is the last row proved
	// consistent, so a discrepancy pins it.
	AdvancedTo time.Time
	AdvancedID *uuid.UUID
	// UndeliveredEnvelopes and DeadLettered are the outstanding-money figures,
	// separated because the remedies differ: the first drains on its own, the
	// second needs a human.
	UndeliveredEnvelopes int64
	DeadLettered         int64
}

// Clean reports whether the pass found nothing.
func (r Report) Clean() bool { return r.Inconsistent == 0 }

// maxFindingsPerPass caps the list. The count is not capped.
const maxFindingsPerPass = 50

// ReconcileRepository is the read side of the check plus the watermark.
//
// It is one port with several narrow reads rather than a "give me everything"
// method, because the checks are per-invariant and a single wide row struct would
// make a new invariant a schema change to the port.
type ReconcileRepository interface {
	// HistoricalPage serializes replicas on a persisted cursor separate from
	// Watermark. Consume and cursor advancement commit together; errors retry
	// the same page, and an empty page wraps the next sweep to the beginning.
	HistoricalPage(context.Context, int, func([]SettledRow) error) error
	// Watermark reads the forward cursor.
	Watermark(ctx context.Context) (at time.Time, id *uuid.UUID, err error)

	// AdvanceWatermark moves it, and records what the pass saw. It MUST NOT move
	// it backwards: a cursor that went back would re-alarm on rows already
	// repaired and, worse, could skip forward again past the repair.
	AdvanceWatermark(ctx context.Context, at time.Time, id *uuid.UUID,
		checked, inconsistent int64, ranAt time.Time) error

	// SettledSince returns settled attempts in (at, id) order, forward from the
	// watermark. The PAIR, not the timestamp: two attempts can settle in the same
	// microsecond, and a timestamp-only cursor would either re-check one forever
	// or skip one silently.
	SettledSince(ctx context.Context, at time.Time, id *uuid.UUID, limit int) ([]SettledRow, error)

	// UndeliveredEnvelopeCount and DeadLetteredCount are the outstanding-money
	// figures for the report.
	UndeliveredEnvelopeCount(ctx context.Context) (int64, error)
	DeadLetteredCount(ctx context.Context) (int64, error)
}

// SettledRow is one settled attempt joined to everything core can check it
// against. The pointers are the absences the checks are about.
type SettledRow struct {
	ExecutionID    uuid.UUID
	StateChangedAt time.Time

	AdmissionKind    billingcontract.AdmissionKind
	ChargeEventID    *uuid.UUID
	BillingSubjectID string
	AttemptFence     int64

	// ResolutionKind is empty when no resolution row exists — the AT-I3 violation.
	ResolutionKind  billingcontract.SettlementResolution
	ResolutionFence *int64
	// ResolutionChargeEventID is the authorization the RESOLUTION says it resolves.
	// It is read separately from the attempt's so the two can be compared: a
	// resolution naming another attempt's authorization is a debit against the wrong
	// customer, and every per-row check would pass.
	ResolutionChargeEventID  *uuid.UUID
	ResolutionCustomerCharge string
	ResolutionRatedActual    string
	ResolutionPricingVersion string
	ResolutionPolicyVersion  string
	ResolutionCurrency       string
	ResolutionEvidenceKind   string
	ResolutionLossKind       string
	// ResolutionRatedKnown and ResolutionEpoch stay POINTERS, because absence is a
	// finding in its own right. Collapsing a NULL rated_actual_known into false would
	// have made a resolution that never recorded the flag agree with an envelope that
	// says "no figure" — the exact resolution-side omission the both-sides rule was
	// added to catch, arriving through the repository's own mapping.
	ResolutionRatedKnown *bool
	ResolutionEpoch      *time.Time

	// Envelope facts. EnvelopePresent distinguishes "no row" from "a row with
	// nothing delivered", which are different violations.
	EnvelopePresent      bool
	EnvelopeFence        *int64
	EnvelopeDelivered    bool
	EnvelopeDeadLettered bool
	// THE ENVELOPE'S OWN PAYLOAD, read out of the stored JSON rather than off the
	// row's scalar index columns.
	//
	// That distinction is the whole point of these fields. The scalar columns are an
	// INDEX — they exist so the dispatcher can route and the reconciler can join
	// without parsing json — while the payload is what is actually SENT. They are
	// written together and can only diverge through a defect, which is precisely the
	// defect worth finding: comparing the index against itself would report green
	// while the wire message moved money somewhere else.
	//
	// An EMPTY value here means the field is absent from the payload, which is itself
	// a violation: AT-19c makes the field set mandatory and billing refuses a message
	// missing one.
	EnvelopeChargeEventID  string
	EnvelopeResolutionKind string
	EnvelopeCustomerCharge string
	EnvelopeRatedActual    string
	EnvelopePricingVersion string
	EnvelopePolicyVersion  string
	EnvelopeCurrency       string
	EnvelopeEvidenceKind   string
	EnvelopeLossKind       string
	EnvelopeRatedKnown     *bool
	// EnvelopeEpoch is the payload's instant, and EnvelopeEpochRaw is what the payload
	// literally contained. The raw form travels because a malformed one has to become
	// a FINDING rather than an error: casting it in SQL would abort the whole batch,
	// so one corrupted envelope could blind reconciliation for every row behind it.
	EnvelopeEpoch          *time.Time
	EnvelopeEpochRaw       string
	EnvelopeFenceInPayload *int64
	EnvelopeVersion        int

	// EnvelopeRowChargeEventID is the outbox ROW's own charge-event column — the
	// DISPATCHER's routing fact, since the URL it POSTs to is derived from it. It is
	// compared as well as the payload's: a payload that agrees with the resolution
	// while the row routes it to another authorization is a correct message sent to
	// the wrong place, and checking only one of them cannot see that.
	EnvelopeRowChargeEventID string

	// EnvelopeRowSubject is the outbox ROW's own subject column, not a payload field.
	//
	// The AT-19c envelope does NOT carry a subject: the authorization is named by the
	// charge event, and the URL the dispatcher POSTs to is derived from it. The row's
	// column is an INDEX — it is what the DLQ listing and the operator surface show —
	// so a disagreement with the attempt is an operator looking at the wrong
	// customer's queue rather than money moving to one, which is why it is compared
	// separately and not required to be present in the payload.
	EnvelopeRowSubject string

	// UsageSealed is `token_usage.settled_at IS NOT NULL`.
	//
	// The seal is what makes the customer-facing copy of the charge immutable, and a
	// settled attempt whose usage row is UNSEALED is a charge anything can still
	// rewrite — with the forward watermark guaranteeing no later pass would look. The
	// database refuses a false seal; this is the other direction, which only a checker
	// can see.
	UsageSealed bool

	// UsageCost is `token_usage.estimated_cost_usd` for this execution, rendered at
	// the canonical scale. AT-30 makes it the customer charge and nothing else, so a
	// disagreement with the resolution is a charge the customer is shown that is not
	// the charge they were billed.
	UsageCost string

	ObservationPresent bool

	// UsageRows is how many token_usage rows carry this execution_id. Both zero
	// and two are violations, and they are different ones: zero is a charge the
	// customer cannot see, two is a cost double-counted in the rollups.
	UsageRows int

	// UsageRollupShort is B2's invariant, evaluated by the repository over the
	// row's OWN five-minute bucket: `settled_usage_rollup_shortfall` for the
	// bucket window that contains the row's created_at, filtered to the row's
	// key group, and true when that group's bucket holds LESS than its sealed
	// source rows sum to.
	//
	// It is a statement about the BUCKET, not about the row. A per-row check is
	// not writable — a bucket is a SUM, so no query can say whether one
	// particular row's charge is inside it — but the aggregates are derived, so
	// for any key group the sum over token_usage is the truth and the bucket
	// should reach it. Shortfall only: a bucket may legitimately outlive a
	// dropped token_usage partition, so a bucket LARGER than its surviving rows
	// is history rather than damage. The check is scoped to groups containing a
	// sealed row because that is B2's damage class — a settlement whose fold
	// never happened — and because it is what makes the reconciler's answer
	// actionable: repair_settled_usage_rollups(from, to) adds exactly what this
	// reports.
	UsageRollupShort bool
}

// Reconciler checks the settled watermark.
type Reconciler struct {
	repo  ReconcileRepository
	clock Clock
	batch int
	log   zerolog.Logger
}

// NewReconciler wires the checker. A nil repository yields a reconciler whose
// Check is a no-op, which is what a deployment with the flag off gets.
func NewReconciler(repo ReconcileRepository, clock Clock, batch int, log zerolog.Logger) *Reconciler {
	if batch <= 0 {
		batch = 500
	}
	return &Reconciler{
		repo: repo, clock: clock, batch: batch,
		log: log.With().Str("component", "billing-settlement-reconciler").Logger(),
	}
}

// Check runs one pass.
func (r *Reconciler) Check(ctx context.Context) (Report, error) {
	var out Report
	if r == nil || r.repo == nil {
		return out, nil
	}
	at, id, err := r.repo.Watermark(ctx)
	if err != nil {
		return out, fmt.Errorf("billingsettle: read the reconciliation watermark: %w", err)
	}
	rows, err := r.repo.SettledSince(ctx, at, id, r.batch)
	if err != nil {
		return out, fmt.Errorf("billingsettle: read settled attempts since the watermark: %w", err)
	}

	// advanceTo tracks the last row proved consistent. It stops moving at the
	// first inconsistency, which is what makes the next pass re-examine it.
	advanceTo, advanceID, stalled := at, id, false

	for i := range rows {
		row := rows[i]
		out.Checked++
		found := checkRow(row)
		if len(found) == 0 {
			if !stalled {
				advanceTo, advanceID = row.StateChangedAt, &rows[i].ExecutionID
			}
			continue
		}
		stalled = true
		out.Inconsistent += int64(len(found))
		for _, f := range found {
			if len(out.Findings) < maxFindingsPerPass {
				out.Findings = append(out.Findings, f)
			}
			r.log.Error().
				Str("event", InconsistencyEvent).
				Str("alert", "page").
				Str("execution_id", f.ExecutionID.String()).
				Str("rule", f.Rule).
				Msg("settlement reconciliation found an inconsistency: " + f.Detail)
		}
	}

	out.AdvancedTo, out.AdvancedID = advanceTo, advanceID
	if err := r.repo.AdvanceWatermark(ctx, advanceTo, advanceID,
		out.Checked, out.Inconsistent, r.clock.Now()); err != nil {
		return out, fmt.Errorf("billingsettle: advance the reconciliation watermark: %w", err)
	}
	if n, err := r.repo.UndeliveredEnvelopeCount(ctx); err == nil {
		out.UndeliveredEnvelopes = n
	}
	if n, err := r.repo.DeadLetteredCount(ctx); err == nil {
		out.DeadLettered = n
	}
	return out, nil
}

// InconsistencyEvent is the stable log event name an alert rule keys on.
const InconsistencyEvent = "billing_settlement_reconcile_inconsistent"

// checkRow applies every core-side invariant to one settled attempt.
//
// It is a PURE FUNCTION of the row, deliberately: the whole check is then
// testable by handing it a hand-broken row, which is the only way to prove the
// reconciler goes red when it should. A checker that needs a database to be wrong
// in order to be tested is a checker nobody tests against the interesting cases.
func checkRow(row SettledRow) []Finding {
	var out []Finding
	add := func(rule, detail string) {
		out = append(out, Finding{ExecutionID: row.ExecutionID, Rule: rule, Detail: detail})
	}

	// AT-I3: exactly one resolution.
	if row.ResolutionKind == "" {
		add("AT-I3", "the attempt is SETTLED and carries no settlement resolution, so there is "+
			"no financial statement for it at all")
		// Everything below is about the resolution, so there is nothing more to say.
		return out
	}

	// AT-18: the resolution's kind must be consistent with the admission kind.
	if !billingcontract.ResolutionAllowedFor(row.AdmissionKind, row.ResolutionKind) {
		add("AT-18", fmt.Sprintf(
			"admission kind %s cannot produce resolution %s", row.AdmissionKind, row.ResolutionKind))
	}

	// AT-25: the fence agrees across all three rows. A disagreement means one of
	// them was written by a worker that did not hold the token the others record,
	// which is the fenced-out writer the design says cannot commit.
	if row.ResolutionFence == nil || *row.ResolutionFence != row.AttemptFence {
		add("AT-25", fmt.Sprintf(
			"the attempt records fence %d and its resolution records %s", row.AttemptFence,
			fenceString(row.ResolutionFence)))
	}

	// AT-3: THE RESOLUTION RESOLVES THIS ATTEMPT'S AUTHORIZATION AND NO OTHER.
	//
	// Every other check on this row can pass while the resolution names a different
	// charge event: the fences agree, the envelope is delivered, one usage row exists.
	// The result is that authorization Y is debited and attempt X's hold stands
	// forever, and nothing says so. The three rows carry the identity separately
	// precisely so it can be compared, and comparing it is the only thing that turns
	// that into a finding.
	if !sameID(row.ChargeEventID, row.ResolutionChargeEventID) {
		add("AT-3", fmt.Sprintf(
			"the attempt authorizes %s and its resolution resolves %s; a settlement applied "+
				"to another attempt's authorization debits the wrong customer and leaves this "+
				"one's hold standing", idString(row.ChargeEventID),
			idString(row.ResolutionChargeEventID)))
	}

	switch row.ResolutionKind {
	case billingcontract.ResolutionShadowObservation:
		// AT-I10: never associated with a charge effect, at any point in its life.
		if row.ChargeEventID != nil {
			add("AT-I10", "a shadow observation carries a charge_event_id, which is a money key "+
				"attached to something that must never be debited")
		}
		if row.EnvelopePresent {
			add("AT-I10", "a shadow observation has a resolution envelope queued for the "+
				"authorization surface, which AT-22 forbids it from ever reaching")
		}
		if !row.ObservationPresent {
			add("AT-4", "a shadow settlement recorded no observation, so the soak has no "+
				"counterfactual for it and the settlement is unverifiable")
		}
	default:
		// AT-3: a CAPTURE or RELEASE always names its authorization.
		if row.ChargeEventID == nil {
			add("AT-3", "a "+string(row.ResolutionKind)+" resolution has no charge_event_id, so "+
				"there is no authorization for it to resolve")
		}
		// AT-I11: exactly one envelope.
		if !row.EnvelopePresent {
			add("AT-I11", "a billable settlement has no resolution envelope, so billing will "+
				"never be told about it and the hold stands forever")
			break
		}
		if row.EnvelopeFence == nil || *row.EnvelopeFence != row.AttemptFence {
			add("AT-25", fmt.Sprintf(
				"the attempt records fence %d and its envelope records %s; billing evaluates "+
					"precedence from the envelope, so the two must agree",
				row.AttemptFence, fenceString(row.EnvelopeFence)))
		}
		// AT-19: THE ENVELOPE IS WHAT BILLING ACTS ON, so every field of the identity
		// it carries has to be the one this settlement decided. A divergence here is
		// not a stale copy — the envelope is immutable — it is a message that will move
		// money somewhere the resolution does not describe.
		// AT-19c: EVERY FIELD OF THE PAYLOAD IS CHECKED, AND ABSENCE IS A VIOLATION.
		//
		// The comparisons are against the stored JSON rather than the row's scalar
		// index columns, because the JSON is what is sent — and a missing field is not
		// "no opinion", it is a message billing refuses. An earlier version compared
		// the index columns and skipped empty values, which meant a payload that had
		// lost a field, or carried a different one, reported green.
		checkEnvelopeField(add, "charge_event_id", idString(row.ChargeEventID),
			row.EnvelopeChargeEventID,
			"billing resolves the authorization the PAYLOAD names")
		checkEnvelopeField(add, "resolution", string(row.ResolutionKind),
			row.EnvelopeResolutionKind,
			"billing applies the payload, so this settlement's own record would not "+
				"describe what happens")
		// The subject is checked against the ROW's column rather than the payload,
		// because AT-19c's field set does not include one — see EnvelopeRowSubject.
		if row.EnvelopeRowSubject != "" && row.BillingSubjectID != "" &&
			row.EnvelopeRowSubject != row.BillingSubjectID {
			add("AT-19", fmt.Sprintf(
				"the attempt belongs to subject %s and its outbox row is filed under %s; the "+
					"operator surface and the dead-letter listing would show it against the "+
					"wrong customer", row.BillingSubjectID, row.EnvelopeRowSubject))
		}
		checkEnvelopeField(add, "pricing_version", row.ResolutionPricingVersion,
			row.EnvelopePricingVersion,
			"the audit trail and the delivered message would disagree about which "+
				"prices applied")
		checkEnvelopeField(add, "settlement_policy_version", row.ResolutionPolicyVersion,
			row.EnvelopePolicyVersion,
			"the matrix the settlement was decided under would not be the one it "+
				"reports")
		checkEnvelopeField(add, "currency", row.ResolutionCurrency, row.EnvelopeCurrency,
			"an amount without its own currency is not a money value, and a different "+
				"one is a different amount")
		// The EVIDENCE semantics decide how billing classifies the loss (AT-28l), so a
		// disagreement changes what the platform books even when every figure matches.
		checkEnvelopeField(add, "loss_kind", row.ResolutionLossKind, row.EnvelopeLossKind,
			"billing would book the platform's loss under a classification this "+
				"settlement did not decide")
		// PRESENCE ON BOTH SIDES, here too. These three had custom comparisons that
		// bypassed checkEnvelopeField and re-introduced its hole from the other
		// direction: a resolution missing the flag or the epoch passed as long as the
		// envelope carried one.
		switch {
		case row.ResolutionRatedKnown == nil:
			add("AT-I3", "the resolution records no rated_actual_known; AT-28l makes it the "+
				"flag that decides whether a charge is lawful at all, so a settlement "+
				"without it is not a complete financial statement")
		case row.EnvelopeRatedKnown == nil:
			add("AT-19c", "the stored envelope carries no rated_actual_known; billing "+
				"cannot classify the settlement without it (AT-28l)")
		case *row.EnvelopeRatedKnown != *row.ResolutionRatedKnown:
			add("AT-19", fmt.Sprintf(
				"the settlement records rated_actual_known = %v and the envelope will send "+
					"%v; that flag is what makes a capture lawful (AT-28l)",
				*row.ResolutionRatedKnown, *row.EnvelopeRatedKnown))
		}
		// AZ-6b/AT-19c: evidence_kind is EMPTY on a CAPTURE and REQUIRED on a release.
		// BOTH halves are rules, and checking only one of them made equality stand in
		// for schema validation — a capture whose resolution and envelope both carried
		// the same non-empty kind passed while claiming release-style
		// missing-evidence semantics alongside a known capture.
		switch {
		case row.ResolutionKind == billingcontract.ResolutionRelease &&
			!recognisedEvidenceKind(row.ResolutionEvidenceKind):
			// NON-EMPTY IS NOT THE RULE, RECOGNISED IS. Requiring only non-emptiness let
			// a corrupted release carry an arbitrary string in both copies and pass, with
			// no defined evidence semantics at all — equality standing in for schema
			// validation again, one field further along.
			add("AT-28l", fmt.Sprintf(
				"a RELEASE records evidence_kind %q, which is not one the contract defines; "+
					"not knowing the cost is not the same as there being none, so a release "+
					"must state what was observed in terms the protocol can read",
				row.ResolutionEvidenceKind))
		case row.ResolutionKind == billingcontract.ResolutionCapture &&
			row.ResolutionEvidenceKind != "":
			add("AZ-6b", fmt.Sprintf(
				"a CAPTURE records evidence_kind %q; a capture makes no evidence statement, "+
					"so the field is EMPTY on one rather than carrying a release's semantics",
				row.ResolutionEvidenceKind))
		}
		if row.EnvelopeEvidenceKind != row.ResolutionEvidenceKind {
			add("AT-19", fmt.Sprintf(
				"the settlement records evidence_kind %q and the envelope will send %q",
				row.ResolutionEvidenceKind, row.EnvelopeEvidenceKind))
		}
		// AZ-17/AZ-18: the epoch is what billing's replay-horizon guard evaluates
		// BEFORE it looks at anything else. A wrong one is answered 410 and the
		// settlement strands with the hold standing.
		switch {
		case row.ResolutionEpoch == nil:
			add("AT-I3", "the resolution records no operation_epoch, so there is no instant "+
				"for its envelope's to be checked against and nothing states when this "+
				"operation was created (AZ-17)")
		case row.EnvelopeEpoch == nil && row.EnvelopeEpochRaw != "":
			add("AT-19c", fmt.Sprintf(
				"the stored envelope's operation_epoch is %q, which is not a timestamp; "+
					"billing refuses a message it cannot read an instant from (AZ-17)",
				row.EnvelopeEpochRaw))
		case row.EnvelopeEpoch == nil:
			add("AT-19c", "the stored envelope carries no operation_epoch; billing refuses "+
				"a message without one (AZ-17) before it reads any other field")
		case !row.EnvelopeEpoch.Truncate(time.Microsecond).Equal(*row.ResolutionEpoch):
			add("AT-19", fmt.Sprintf(
				"the settlement was created at %s and its envelope claims %s; billing "+
					"evaluates its replay horizon from the envelope's instant (AZ-18)",
				row.ResolutionEpoch.UTC(), row.EnvelopeEpoch.UTC()))
		}
		// THE ROW'S OWN ROUTING COPY. The dispatcher derives the URL from it, so a
		// payload that agrees with the resolution while the row points elsewhere is a
		// correct message delivered to the wrong authorization.
		checkEnvelopeField(add, "charge_event_id (outbox routing column)",
			idString(row.ChargeEventID), row.EnvelopeRowChargeEventID,
			"the dispatcher derives the URL from this column, so the message would be "+
				"POSTed to another authorization")
		// AT-28/AT-30: the money. Compared as CANONICAL STRINGS because that is how
		// ADR-0001 §6 compares them — a difference in rendering is a difference billing
		// sees as divergence, and a difference in value is money moving somewhere this
		// settlement does not record.
		checkEnvelopeField(add, "customer_charge", row.ResolutionCustomerCharge,
			row.EnvelopeCustomerCharge, "the customer would be debited an amount this "+
				"settlement's own resolution does not record")
		checkEnvelopeField(add, "rated_actual", row.ResolutionRatedActual,
			row.EnvelopeRatedActual, "the loss classification billing derives would be "+
				"computed from a different cost")
		if row.EnvelopeFenceInPayload == nil || *row.EnvelopeFenceInPayload != row.AttemptFence {
			add("AT-25", fmt.Sprintf(
				"the attempt records fence %d and the envelope's PAYLOAD carries %s; billing "+
					"evaluates precedence from the payload, so the row's copy agreeing is not "+
					"enough", row.AttemptFence, fenceString(row.EnvelopeFenceInPayload)))
		}
		// THE VERSION RULE IS TWO RULES, because "can this still be sent" and "was this
		// ever a valid message" are different questions.
		//
		// An UNDELIVERED envelope must be at the version this build speaks: nothing
		// running can deliver anything else, so it is a money message with no sender. A
		// DELIVERED one only has to be a version the system has EVER spoken — it is
		// retained for the replay window precisely so it can be re-sent as it was, and
		// flagging it for not being current would turn every version bump into a wave
		// of findings about settlements that already completed correctly.
		//
		// An earlier version simply skipped the check for delivered rows, which let
		// version 0 — a value no schema has ever had, i.e. a payload with no `v` at all
		// — through as history.
		switch {
		case !row.EnvelopeDelivered && row.EnvelopeVersion != billingcharge.EnvelopeVersion:
			add("AT-19", fmt.Sprintf(
				"the stored envelope is at version %d and this build speaks %d, so it cannot "+
					"be delivered by anything running now", row.EnvelopeVersion,
				billingcharge.EnvelopeVersion))
		case !billingcharge.SupportedEnvelopeVersion(row.EnvelopeVersion):
			add("AT-19c", fmt.Sprintf(
				"the stored envelope claims version %d, which is not a version this system "+
					"has ever spoken; it cannot be replayed and it was never a valid message",
				row.EnvelopeVersion))
		}
		// AT-19b: TERMINAL, not merely present.
		switch {
		case row.EnvelopeDelivered:
			// The consistent case.
		case row.EnvelopeDeadLettered:
			add("AT-19b", "the resolution envelope is dead-lettered: billing has not been told "+
				"about this settlement and will not be until an operator redrives it, so the "+
				"customer's hold is still standing")
		default:
			add("AT-19b", "the resolution envelope has not been delivered; the settlement is "+
				"committed on this side and unknown on the other")
		}
		if row.ObservationPresent {
			add("AT-4", "a billable settlement also wrote a shadow observation, so one attempt "+
				"is recorded as both charged and counterfactual")
		}
	}

	// AT-30: `usage.cost` IS the customer charge. A usage row that shows a different
	// figure from the resolution is the customer being SHOWN one number and BILLED
	// another, which is the specific failure AT-30 exists to prevent — and counting
	// the row without comparing its cost would report green over it.
	//
	// The comparison is skipped for a settlement with no resolution charge to compare
	// against (a shadow observation charges nothing and its usage row is analytics).
	if row.ResolutionKind != billingcontract.ResolutionShadowObservation && row.UsageRows == 1 {
		switch {
		case row.UsageCost == "":
			// A NULL cost passes the row COUNT and shows the customer nothing. An
			// earlier version compared only when both sides were non-empty, so this
			// state — one usage row, no cost on it — reported green.
			add("AT-30", "the settlement's usage row carries no cost at all, so the charge "+
				"is invisible to the customer and to every rollup even though the row exists")
		case row.ResolutionCustomerCharge == "":
			add("AT-I3", "the resolution records no customer charge, so there is no "+
				"financial statement to check the usage row against")
		case !sameExactMoney(row.UsageCost, row.ResolutionCustomerCharge):
			add("AT-30", fmt.Sprintf(
				"the settlement charged %s and the customer's usage row shows %s",
				row.ResolutionCustomerCharge, row.UsageCost))
		}
		if !row.UsageSealed {
			add("AT-30", "the settlement's usage row is not sealed, so the customer-facing "+
				"copy of this charge can still be rewritten — and reconciliation runs "+
				"forward from a watermark, so a later rewrite would never be re-examined")
		}
		// B2: THE CHARGE REACHED THE AGGREGATES. The row being sealed and costed is
		// half of what the customer is shown; the other half is the five-minute
		// and daily buckets every Spend view sums, and since that schema change only a fold
		// puts a settlement there. A sealed row whose key group's bucket is short
		// of its own sealed source rows is a charge the customer sees once, in the
		// request list, and never in the total — which is exactly how every
		// credit-gated request disappeared from the Spend tab before that schema change.
		if row.UsageSealed && row.UsageRollupShort {
			add("B2", "the settlement's charge is missing from the 5-minute usage bucket for "+
				"its created_at: the bucket holds less than its own sealed source rows sum to, "+
				"so the customer's Spend tab and every rollup reader under-report this charge; "+
				"repair_settled_usage_rollups(from, to) adds the shortfall back, as the "+
				"usage-maintenance owner once the boundary is installed")
		}
	}

	// A0 EX-3: exactly one usage row, owned by THIS attempt.
	//
	// The ownership half is the part a count alone cannot see, and it is why the
	// query counts rows whose execution_id EQUALS this attempt's rather than
	// joining loosely: `token_usage.execution_id == billing_attempts.execution_id`
	// is what makes the metering half and the money half the same generation, and a
	// usage row attributed to another attempt is a charge the customer sees against
	// the wrong request.
	switch {
	case row.UsageRows == 0:
		add("EX-3", "the settlement wrote no token_usage row, so the charge is invisible to the "+
			"customer and to every usage rollup")
	case row.UsageRows > 1:
		add("EX-3", fmt.Sprintf(
			"%d token_usage rows carry this execution_id; the cost is double-counted in the "+
				"5-minute and daily rollups, which only ever grow — repair_settled_usage_rollups "+
				"adds a shortfall and can never take a surplus back out", row.UsageRows))
	}
	return out
}

func fenceString(v *int64) string {
	if v == nil {
		return "none"
	}
	return strconv.FormatInt(*v, 10)
}

// recognisedEvidenceKind reports whether a release's evidence kind is one the
// contract defines.
//
// The set comes from billingcontract rather than being listed here, for the reason
// every other projection in this package gives: a second copy of a closed set is a
// second thing to keep in step, and the one that decides money would be whichever
// was edited last.
func recognisedEvidenceKind(kind string) bool {
	for _, k := range billingcontract.AllEvidenceKinds() {
		if k != billingcontract.EvidenceUnspecified && string(k) == kind {
			return true
		}
	}
	return false
}

// checkEnvelopeField compares one field of the stored payload against what the
// settlement recorded, and reports ABSENCE as a violation in its own right.
//
// Absence is not "no opinion": AT-19c makes the field set mandatory and billing
// refuses a message missing one, so an envelope that lost a field is a money message
// that cannot be delivered — and a comparison that ran only when both sides were
// non-empty would call it consistent.
func checkEnvelopeField(add func(rule, detail string), field, want, got, consequence string) {
	if got == "" {
		add("AT-19c", fmt.Sprintf(
			"the stored envelope carries no %s; AT-19c makes the field set mandatory and "+
				"billing refuses a message missing one, so this settlement can never be "+
				"delivered", field))
		return
	}
	// PRESENCE IS REQUIRED ON BOTH SIDES. An earlier version skipped the comparison
	// when the SETTLEMENT's own value was empty, which meant a resolution missing its
	// pricing version, its currency or its charge event passed silently as long as the
	// envelope carried something — the comparison quietly became "the envelope has a
	// value", which is not the invariant.
	if want == "" {
		add("AT-I3", fmt.Sprintf(
			"the settlement records no %s, so there is nothing for its envelope's %q to "+
				"be checked against; the resolution is the financial statement and it is "+
				"incomplete", field, got))
		return
	}
	if got != want {
		add("AT-19", fmt.Sprintf(
			"the settlement records %s = %q and the envelope will send %q; %s",
			field, want, got, consequence))
	}
}

// sameID compares two optional identities. Both absent is agreement — a shadow
// settlement has no charge event on either side, and that is the correct state.
func sameID(a, b *uuid.UUID) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}

func idString(v *uuid.UUID) string {
	if v == nil {
		return "none"
	}
	return v.String()
}

// Compare monetary values, not formatting. A legacy scale-six value may equal
// a scale-twelve charge; a genuine rounding difference must still be reported.
func sameExactMoney(a, b string) bool {
	x, err := decimal.NewFromString(a)
	if err != nil {
		return false
	}
	y, err := decimal.NewFromString(b)
	return err == nil && x.Equal(y)
}
