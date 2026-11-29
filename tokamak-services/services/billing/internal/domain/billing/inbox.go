package billing

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"tokamak/contract/billingcontract"
)

// The provider inbox (plan §4.5, §5 row B3).
//
// # Why this is a state machine and not the donor's claim table
//
// The donor's webhook ledger was one `INSERT` whose unique violation meant
// "already handled" (webhook.go:100-109). That is exactly right about the EFFECT
// and silent about everything else: a claimed event whose handler then crashed
// is indistinguishable from a completed one, so the credit never lands and
// nothing notices. The donor knew — its own comment says a scanner is the
// backstop and "a missed credit that self-heals beats a double credit that does
// not".
//
// This is that claim upgraded to the states the plan asks for:
//
//	received → processing → processed
//	               ↘ failed → (lease expires / ops replay) → processing → …
//
// The division of labour is the important part, and it is NOT what the donor's
// shape implies:
//
//   - the INBOX provides AT-LEAST-ONCE delivery. Its claim is a renewable
//     lease, so a worker that dies mid-effect does not strand the event.
//   - EXACTLY-ONCE is provided by the LEDGER, through LG-7's
//     `(effect_type, source_id)` uniqueness on `deposit:<id>`. Nothing about the
//     inbox is load-bearing for it.
//
// That split is the only one that survives a crash between the claim and the
// effect, which is the specific kill point plan §5 B3 makes a gate. A claim that
// tried to BE the exactly-once guarantee has to be released before the effect
// (double credit) or after it (lost credit); there is no third option.
type InboxState string

const (
	// InboxReceived is a verified, stored event nobody has claimed.
	InboxReceived InboxState = "received"
	// InboxProcessing is a claimed event with a live lease.
	InboxProcessing InboxState = "processing"
	// InboxProcessed is terminal.
	InboxProcessed InboxState = "processed"
	// InboxFailed is a retryable failure. It carries the error, because a failed
	// event with no reason is one an operator can only guess about.
	InboxFailed InboxState = "failed"
)

// PaymentEvent is one inbox row.
type PaymentEvent struct {
	// ProviderEventID is the primary key: the provider's own event id, verbatim.
	// It is the only identifier both sides agree on, so a redelivery cannot
	// invent a new one.
	ProviderEventID string
	Provider        string
	EventType       string
	Livemode        bool
	APIVersion      string
	Payload         json.RawMessage

	State InboxState
	// SettlementCommand is the ONE command this event's economic effect maps to
	// (plan §5 B3). Three different Stripe event types can all mean "this
	// deposit is paid", and they converge here on a single key rather than each
	// crediting once.
	SettlementCommand string
	DepositID         string

	ClaimedBy      string
	ClaimedAt      *time.Time
	ClaimExpiresAt *time.Time
	// ClaimGeneration is the FENCING TOKEN. It is incremented by every claim and
	// by every operator replay, so "I hold this event" is a fact a stale worker
	// cannot assert: it carries the generation it was handed, and the row has
	// moved on.
	//
	// `claimed_by` alone cannot fence, because a worker whose lease expired still
	// knows its own name — so its late Finish would clear whichever worker (or
	// operator) holds the event now.
	ClaimGeneration int64
	// ReplayedAt and ReplayedBy are set by the audited ops replay verb.
	//
	// They are load-bearing rather than informational: a replayed event's payload
	// is HISTORY an operator asked to re-run, not a fresh notification, so its
	// "paid" claim must be re-checked against the provider's CURRENT state before
	// anything is credited. A payment that has since been refunded or disputed
	// must not credit because a stored payload still says it once settled.
	ReplayedAt *time.Time
	ReplayedBy string

	// Outcome is what the drain DID with this event, recorded on the row (B4a).
	//
	// `SettlementCommand` says which economic effect happened and is empty for
	// every event that caused none — which conflates "not ours", "nothing to do",
	// "refused" and "ignored". B4a needs those apart: a dispute that resolves to
	// no deposit of ours is money leaving the account with no customer behind it,
	// and "processed, no command" is not a record anybody can read afterwards.
	Outcome       InboxOutcome
	OutcomeDetail string

	Attempts      int
	NextAttemptAt time.Time
	LastError     string

	ReceivedAt  time.Time
	ProcessedAt *time.Time
	UpdatedAt   time.Time
}

// Age is how long the event has been in the inbox. The ops surface and the
// age-based alert both read it.
func (e PaymentEvent) Age(now time.Time) time.Duration { return now.Sub(e.ReceivedAt) }

// Stuck reports whether the event has been un-processed for longer than
// `threshold`. It is the alert predicate, and it deliberately ignores `state`:
// an event stuck in `processing` because its worker keeps dying and one stuck in
// `failed` because the command keeps refusing are the same operational problem.
func (e PaymentEvent) Stuck(now time.Time, threshold time.Duration) bool {
	return e.State != InboxProcessed && e.Age(now) >= threshold
}

// Claim is the FENCING TOKEN a worker presents when it finishes with an event.
//
// It is (event, owner, generation) rather than just the event id, and the
// generation is what makes it a token rather than a label. `claimed_by` alone
// cannot fence: it is a worker identity, and a worker whose lease expired still
// knows its own identity — so its late Finish would clear whichever worker holds
// the event now, or overwrite an operator's replay. The generation moves on every
// claim and every replay, so a stale holder's token is simply out of date.
func (e PaymentEvent) Claim() InboxClaim {
	return InboxClaim{
		ProviderEventID: e.ProviderEventID,
		ClaimedBy:       e.ClaimedBy,
		Generation:      e.ClaimGeneration,
	}
}

// InboxClaim is what [PaymentEvent.Claim] returns. It travels as a value so a
// caller cannot finish an event it did not claim by constructing the id alone.
type InboxClaim struct {
	ProviderEventID string
	ClaimedBy       string
	Generation      int64
}

// ErrInboxClaimFenced is what a stale worker gets when it tries to finish or
// fail an event whose claim has moved on.
//
// It is NOT an alarm. On a multi-replica deployment a lease expiring mid-flight
// is ordinary — that is what makes the claim renewable — and the correct
// outcome is that the stale worker's write does nothing. It carries the
// authorization protocol's own `fenced_out` code because it is the same idea:
// a writer holding an out-of-date token is refused rather than allowed to
// clobber.
func ErrInboxClaimFenced(claim InboxClaim) *ProtocolError {
	return &ProtocolError{
		Code: billingcontract.CodeFencedOut, Status: http.StatusConflict,
		Message: "inbox event " + claim.ProviderEventID + " is no longer claimed by " +
			claim.ClaimedBy + " at generation " + strconv.FormatInt(claim.Generation, 10) +
			"; another worker or an operator holds it now",
		Rule: "B3-inbox-fence", Alert: billingcontract.AlertNone,
	}
}

// InboxResult is what a drain pass has to say about an event it finished.
//
// It is a struct rather than three parameters so a new field cannot be added at
// the store and silently left unset at half the call sites — and there are eight
// of them, one per way an event can end.
type InboxResult struct {
	// SettlementCommand is the economic effect this event caused, empty when it
	// caused none. One command per provider economic effect (plan §5 B3).
	SettlementCommand string
	DepositID         string
	DisputeID         string
	Outcome           InboxOutcome
	// Detail is a short human-readable note: which amount, which refusal. It is
	// what an operator reads before opening the payload.
	Detail string
}

// InboxOutcome is the closed vocabulary of what a drain pass did with an event.
//
// One vocabulary for three consumers — the metric label, the row's `outcome`
// column and the log line — so an operator reading a dashboard and an operator
// reading a row see the same word. A per-consumer set would drift within a
// release.
type InboxOutcome string

const (
	// OutcomeIgnored is an event type this service does not act on. The row is
	// kept because "the provider told us X and we did nothing" is a fact worth
	// having when a dispute or a support question arrives later.
	OutcomeIgnored InboxOutcome = "ignored"
	// OutcomeUnattributed is a PAYMENT event that resolves to no deposit. Ordinary:
	// one Stripe account can serve more than this service.
	OutcomeUnattributed InboxOutcome = "unattributed"
	// OutcomeStatusRecorded is a non-paying event whose status was applied.
	OutcomeStatusRecorded InboxOutcome = "status_recorded"
	// OutcomeRegressionRefused is the monotone guard firing — the correct outcome
	// for a late failure event after a settled payment.
	OutcomeRegressionRefused InboxOutcome = "regression_refused"
	// OutcomeCredited / OutcomeCreditReplayed / OutcomeStatusReconciled are the
	// three ways an authoritative payment re-read can end.
	OutcomeCredited         InboxOutcome = "credited"
	OutcomeCreditReplayed   InboxOutcome = "credit_replayed"
	OutcomeStatusReconciled InboxOutcome = "status_reconciled"

	// ── B4a ──
	// OutcomeDisputeRecorded is a dispute whose state was recorded with no money
	// effect: an inquiry, or a state we already knew.
	OutcomeDisputeRecorded InboxOutcome = "dispute_recorded"
	// OutcomeDisputeDebited is a chargeback whose reversal this event applied.
	OutcomeDisputeDebited InboxOutcome = "dispute_debited"
	// OutcomeDisputeCompensated is a won or prevented dispute whose reversal this
	// event compensated (LG-13).
	OutcomeDisputeCompensated InboxOutcome = "dispute_compensated"
	// OutcomeDisputeTransitionRefused is a redelivery re-asserting an earlier
	// state. The ordinary case, and not an error.
	OutcomeDisputeTransitionRefused InboxOutcome = "dispute_transition_refused"
	// OutcomeExternalRefundReversed is a dashboard refund this event reversed.
	OutcomeExternalRefundReversed InboxOutcome = "external_refund_reversed"
	// OutcomeExternalRefundNoExposure is a refund against a deposit whose
	// reversible exposure was already gone — a second refund after a chargeback,
	// most often. Nothing to take back, and NOT an error.
	OutcomeExternalRefundNoExposure InboxOutcome = "external_refund_no_exposure"
	// OutcomeInternalRefund is a refund OUR OWN refund flow issued, so this path
	// must not reverse it a second time.
	OutcomeInternalRefund InboxOutcome = "internal_refund_skipped"
	// OutcomeRefundNotSettled is a refund the provider has not completed. An ACH
	// refund can sit `pending` for days and can still fail.
	OutcomeRefundNotSettled InboxOutcome = "refund_not_settled"
)

// DepositCreditCommand is the settlement-command key for a deposit's credit.
//
// ONE command per provider ECONOMIC EFFECT (plan §5 B3). `checkout.session.
// completed`, `checkout.session.async_payment_succeeded` and
// `payment_intent.succeeded` are three notifications of one economic fact — this
// deposit was paid — and they all converge here. The key is also the ledger
// source key's sibling: the effect is keyed on the deposit id (LG-9), so the
// command being idempotent and the effect being unique are the same statement
// twice.
func DepositCreditCommand(depositID string) string { return "deposit:" + depositID + ":credit" }

// InboxBackoff is the retry schedule for a failed event.
//
// Capped rather than unbounded: past the cap the event is a human problem, and
// the ops surface exists so a human can see it. An exponentially growing delay
// would eventually mean "never" while still looking like progress.
func InboxBackoff(attempts int) time.Duration {
	const (
		base = 10 * time.Second
		cap_ = 15 * time.Minute
	)
	d := base
	for i := 1; i < attempts && d < cap_; i++ {
		d *= 3
	}
	if d > cap_ {
		return cap_
	}
	return d
}
