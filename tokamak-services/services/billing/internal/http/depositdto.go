package httpapi

import (
	"time"

	"tokamak/billing/internal/domain/billing"
)

// depositResponse is the support-grade deposit view (plan D1: "support-grade,
// not rich").
//
// It publishes all FOUR orthogonal aggregates plus the derived display status,
// and it deliberately publishes them side by side rather than collapsing them.
// "The provider says this expired, we credited nothing, and a human closed it"
// is three facts, and a consumer that can only see one of them cannot tell a
// stuck payment from an abandoned one.
//
// It does NOT publish the callback token hash, the internal wallet id, or the
// reconcile bookkeeping. Those are operator concerns and live on the ops surface.
type depositResponse struct {
	DepositID string `json:"deposit_id"`
	// Status is the DERIVED display status; PaymentStatus is the provider
	// aggregate underneath it. Both, because the derived one is what a UI renders
	// and the raw one is what a support engineer needs when the derived one is
	// surprising.
	Status        string `json:"status"`
	PaymentStatus string `json:"payment_status"`

	CreditedPrincipal string     `json:"credited_principal"`
	CreditedAt        *time.Time `json:"credited_at,omitempty"`
	// DebtRepaidAmount is LG-23's snapshot. It is published because it is the
	// reason a purchase may be refund-ineligible, and a customer told "not
	// refundable" with no visible reason files a ticket.
	DebtRepaidAmount string `json:"debt_repaid_amount"`
	RefundedTotal    string `json:"refunded_total"`
	// ReversedTotal and ReversalCompensatedTotal are B4a's chargeback aggregates,
	// published for the same reason `debt_repaid_amount` is: they are why a
	// purchase's credit is gone, and a customer whose balance dropped with no
	// visible reason files a ticket. They are SEPARATE from `refunded_total`
	// because a chargeback is not a refund — the customer did not ask for it, and
	// it may have left the wallet in debt.
	ReversedTotal            string `json:"reversed_total"`
	ReversalCompensatedTotal string `json:"reversal_compensated_total"`
	ReversibleExposure       string `json:"reversible_exposure"`
	GrantID                  string `json:"grant_id,omitempty"`

	Quote                 quoteResponse `json:"quote"`
	CreditExpiresAt       *time.Time    `json:"credit_expires_at,omitempty"`
	CreditRefundableUntil *time.Time    `json:"credit_refundable_until,omitempty"`

	// Provider names the adapter every provider id below belongs to (MP-11).
	Provider          string `json:"provider"`
	Livemode          bool   `json:"livemode"`
	CheckoutSessionID string `json:"checkout_session_id,omitempty"`
	PaymentIntentID   string `json:"payment_intent_id,omitempty"`
	// BalanceTransactionID is what a finance reconciliation joins on against
	// Stripe's payout ledger, so it is published rather than kept internal.
	BalanceTransactionID string `json:"balance_transaction_id,omitempty"`

	FailureCode    string `json:"failure_code,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`

	// NeedsAttention says the machine has stopped trying and handed this payment
	// to a person (`deposits.parked_at`; plan §5 E5).
	//
	// It is published to the CALLER, not just to the ops surface, because without
	// it a parked deposit renders as `pending` forever: the derived status has no
	// parked value (it is not a payment status — the provider has said nothing,
	// and what happened is that we stopped asking), and a customer who has paid
	// and is being shown a spinner has no way to learn that a human is needed.
	// "Pending, and someone is looking at it" and "pending, and nobody will ever
	// look at it again" are the two states a support ticket is opened to
	// distinguish.
	//
	// The park REASON is deliberately NOT here. It is machine text about our own
	// idempotency window and provider bookkeeping, it is already on the ops view,
	// and this DTO does not publish the sweep's internals (see the type comment).
	// A boolean and a timestamp are what a caller can act on: contact support, and
	// say since when.
	NeedsAttention      bool       `json:"needs_attention"`
	NeedsAttentionSince *time.Time `json:"needs_attention_since,omitempty"`

	ManuallyClosedAt  *time.Time `json:"manually_closed_at,omitempty"`
	ManualCloseReason string     `json:"manual_close_reason,omitempty"`

	// The P2 fields. DepositKind says how the purchase was made; ReceiptURL is
	// the provider's receipt, TokamakReceiptURL ours, each published under the
	// deployment's receipt mode and — for ours — only once the deposit is
	// SUCCEEDED, because a receipt for an unsettled payment is a receipt for
	// nothing. PaymentMethod is the card the settled charge was paid with.
	DepositKind       string       `json:"deposit_kind"`
	ReceiptURL        string       `json:"receipt_url,omitempty"`
	TokamakReceiptURL string       `json:"tokamak_receipt_url,omitempty"`
	PaymentMethod     *cardSummary `json:"payment_method,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// cardSummary is the card a charge was paid with: brand and last four, which is
// exactly what a receipt shows and nothing a fraudster could use.
type cardSummary struct {
	Brand string `json:"brand"`
	Last4 string `json:"last4"`
}

// tokamakReceiptPath is our receipt's path, relative to the gateway's
// /v1/billing prefix so the same string serves through the gateway and directly.
func tokamakReceiptPath(depositID string) string {
	return "/v1/billing/deposits/" + depositID + "/receipt"
}

// depositToDTOWith renders the customer view under a receipt mode.
//
// `providerHasReceipt` is the deposit's provider's capability (MP-13). A
// SUCCEEDED deposit ALWAYS has a receipt (MP-14): the mode says which one it
// prefers, and when the provider has none the Tokamak receipt is published
// regardless of mode.
func depositToDTOWith(d billing.Deposit, mode billing.ReceiptMode, providerHasReceipt bool) depositResponse {
	out := depositToDTO(d)
	if !mode.PublishesProviderReceipt() || !providerHasReceipt {
		out.ReceiptURL = ""
	}
	// MP-14: the Tokamak receipt exists for EVERY settled purchase, whatever the
	// mode prefers and whether or not the provider has one of its own. The mode
	// decides only whether the provider's receipt is shown beside it.
	if d.PaymentStatus == billing.PaymentSucceeded {
		out.TokamakReceiptURL = tokamakReceiptPath(d.DepositID)
	}
	return out
}

type quoteResponse struct {
	FeeScheduleID  string    `json:"fee_schedule_id"`
	Currency       string    `json:"currency"`
	PrincipalMinor int64     `json:"principal_minor"`
	FeeMinor       int64     `json:"fee_minor"`
	TaxMinor       int64     `json:"tax_minor"`
	GrossMinor     int64     `json:"gross_minor"`
	Principal      string    `json:"principal"`
	QuotedAt       time.Time `json:"quoted_at"`
}

func depositToDTO(d billing.Deposit) depositResponse {
	out := depositResponse{
		DepositID:                d.DepositID,
		Status:                   d.DisplayStatus(),
		PaymentStatus:            string(d.PaymentStatus),
		CreditedPrincipal:        d.CreditedPrincipal.String(),
		CreditedAt:               d.CreditedAt,
		DebtRepaidAmount:         d.DebtRepaidAmount.String(),
		RefundedTotal:            d.RefundedTotal.String(),
		ReversedTotal:            d.ReversedTotal.String(),
		ReversalCompensatedTotal: d.ReversalCompensatedTotal.String(),
		ReversibleExposure:       d.ReversibleExposure.String(),
		GrantID:                  d.GrantID,
		Quote: quoteResponse{
			FeeScheduleID:  d.Quote.ScheduleID,
			Currency:       d.Quote.Currency,
			PrincipalMinor: d.Quote.PrincipalMinor,
			FeeMinor:       d.Quote.FeeMinor,
			TaxMinor:       d.Quote.TaxMinor,
			GrossMinor:     d.Quote.GrossMinor,
			Principal:      d.Quote.PrincipalAmount.String(),
			QuotedAt:       d.Quote.QuotedAt,
		},
		CreditExpiresAt:       d.CreditExpiresAt,
		CreditRefundableUntil: d.CreditRefundableUntil,
		Provider:              string(d.Provider),
		Livemode:              d.Livemode,
		CheckoutSessionID:     d.ProviderSessionID,
		PaymentIntentID:       d.ProviderPaymentID,
		BalanceTransactionID:  d.ProviderSettlementID,
		FailureCode:           d.FailureCode,
		FailureMessage:        d.FailureMessage,
		// A CLOSED DEPOSIT NEEDS NOBODY, EVEN THOUGH ITS `parked_at` IS STILL SET.
		// `CloseDepositManually` does not clear the park stamp — only the credit
		// path does — so `d.Parked()` alone keeps saying "needs attention" about a
		// purchase an operator has already ruled on, forever. That is also the
		// rule `DepositGauges` already applies (`AND manually_closed_at IS NULL`
		// on both parked subqueries), and the caller-facing answer must not
		// disagree with the gauge an operator is paged from.
		NeedsAttention:      d.Parked() && d.ManuallyClosedAt == nil,
		NeedsAttentionSince: d.ParkedAt,
		ManuallyClosedAt:    d.ManuallyClosedAt,
		ManualCloseReason:   d.ManualCloseReason,
		DepositKind:         string(d.Kind),
		ReceiptURL:          d.ProviderReceiptURL,
		CreatedAt:           d.CreatedAt,
		UpdatedAt:           d.UpdatedAt,
	}
	if d.CardBrand != "" || d.CardLast4 != "" {
		out.PaymentMethod = &cardSummary{Brand: d.CardBrand, Last4: d.CardLast4}
	}
	return out
}

// checkoutOutcomeResponse is what the UNAUTHENTICATED redirect leg answers.
//
// It is deliberately much narrower than [depositResponse], because its
// credential is a CAPABILITY rather than an identity: it proves "you were sent
// here by the checkout we created" and nothing about who you are. A link pasted
// into a chat, or a `session_id` sitting in a browser history on a shared
// machine, is enough to fetch it.
//
// So it carries only what the person who just paid needs: what happened, and how
// much credit this purchase produced. Everything else on a deposit is a fact
// about the ORGANISATION — `debt_repaid_amount` says the org had a chargeback or
// an adjustment against it, `refunded_total` and `reversible_exposure` say how
// much has been clawed back, and the provider object ids are joinable against a
// Stripe dashboard. None of that belongs behind a capability, and the
// support-grade view that does publish it sits behind a delegation JWT with
// `org.billing.view`.
type checkoutOutcomeResponse struct {
	DepositID string `json:"deposit_id"`
	// Status is the DERIVED display status, which is already a coarse public
	// vocabulary ("credited", "pending", "failed", …) rather than the provider's
	// own.
	Status string `json:"status"`
	// Credited is the credit this purchase produced, as a decimal string. Zero
	// until the settlement command has run, so a customer whose asynchronous
	// payment has not landed is not shown "credited".
	Credited string `json:"credited"`
	Currency string `json:"currency"`
}

func checkoutOutcomeToDTO(d billing.Deposit) checkoutOutcomeResponse {
	return checkoutOutcomeResponse{
		DepositID: d.DepositID,
		Status:    d.DisplayStatus(),
		Credited:  d.CreditedPrincipal.String(),
		Currency:  d.Quote.Currency,
	}
}

// opsDepositResponse is the operator view: the customer view plus the sweep's
// bookkeeping and the age the alert is keyed on.
type opsDepositResponse struct {
	depositResponse
	AgeSeconds        float64    `json:"age_seconds"`
	ReconcileAttempts int        `json:"reconcile_attempts"`
	NextReconcileAt   time.Time  `json:"next_reconcile_at"`
	LastReconciledAt  *time.Time `json:"last_reconciled_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	// ParkedAt and ParkReason are the machine's admission that it has no safe
	// automatic action left. They are the FIRST thing an operator should see on a
	// listing, because a parked deposit is the only kind that will never move
	// again without them.
	ParkedAt   *time.Time `json:"parked_at,omitempty"`
	ParkReason string     `json:"park_reason,omitempty"`
	// SubjectID is the org. On the customer view it would be redundant (the
	// caller IS the org); here it is the first thing an operator needs.
	SubjectID string `json:"billing_subject_id"`
}

func opsDepositToDTO(d billing.Deposit, now time.Time) opsDepositResponse {
	return opsDepositResponse{
		depositResponse:   depositToDTO(d),
		AgeSeconds:        now.Sub(d.CreatedAt).Seconds(),
		ReconcileAttempts: d.ReconcileAttempts,
		NextReconcileAt:   d.NextReconcileAt,
		LastReconciledAt:  d.LastReconciledAt,
		LastError:         d.LastError,
		ParkedAt:          d.ParkedAt,
		ParkReason:        d.ParkReason,
		SubjectID:         d.SubjectID,
	}
}

// opsInboxResponse is the stuck-event view.
//
// The PAYLOAD is deliberately absent. It is the raw provider event, it can be
// large, and a listing endpoint that inlines it turns "show me the stuck events"
// into a multi-megabyte response. What an operator needs to decide whether to
// replay is the type, the age, the attempt count and the error.
type opsInboxResponse struct {
	// ProviderEventID is the QUALIFIED key the replay verb takes (MP-3).
	ProviderEventID   string     `json:"provider_event_id"`
	Provider          string     `json:"provider"`
	EventType         string     `json:"event_type"`
	State             string     `json:"state"`
	Livemode          bool       `json:"livemode"`
	AgeSeconds        float64    `json:"age_seconds"`
	Attempts          int        `json:"attempts"`
	NextAttemptAt     time.Time  `json:"next_attempt_at"`
	LastError         string     `json:"last_error,omitempty"`
	SettlementCommand string     `json:"settlement_command,omitempty"`
	DepositID         string     `json:"deposit_id,omitempty"`
	ClaimedBy         string     `json:"claimed_by,omitempty"`
	ClaimExpiresAt    *time.Time `json:"claim_expires_at,omitempty"`
	// ReplayedAt and ReplayedBy record that an operator already re-opened this
	// event. Without them the second operator to look at a stuck event cannot
	// tell "nobody has tried" from "somebody tried and it failed again", which is
	// the difference between pressing replay and escalating.
	ReplayedAt  *time.Time `json:"replayed_at,omitempty"`
	ReplayedBy  string     `json:"replayed_by,omitempty"`
	ReceivedAt  time.Time  `json:"received_at"`
	ProcessedAt *time.Time `json:"processed_at,omitempty"`
	// Outcome and OutcomeDetail are what the drain DID (B4a). A processed event
	// with no settlement command used to be silent about whether it was ignored,
	// not ours, or refused — and for a dispute those three have very different
	// operational meanings.
	Outcome       string `json:"outcome,omitempty"`
	OutcomeDetail string `json:"outcome_detail,omitempty"`
}

func opsInboxToDTO(e billing.PaymentEvent, now time.Time) opsInboxResponse {
	return opsInboxResponse{
		ProviderEventID:   e.ProviderEventID,
		Provider:          e.Provider,
		EventType:         e.EventType,
		State:             string(e.State),
		Livemode:          e.Livemode,
		AgeSeconds:        e.Age(now).Seconds(),
		Attempts:          e.Attempts,
		NextAttemptAt:     e.NextAttemptAt,
		LastError:         e.LastError,
		SettlementCommand: e.SettlementCommand,
		DepositID:         e.DepositID,
		ClaimedBy:         e.ClaimedBy,
		ClaimExpiresAt:    e.ClaimExpiresAt,
		ReplayedAt:        e.ReplayedAt,
		ReplayedBy:        e.ReplayedBy,
		ReceivedAt:        e.ReceivedAt,
		ProcessedAt:       e.ProcessedAt,
		Outcome:           string(e.Outcome),
		OutcomeDetail:     e.OutcomeDetail,
	}
}

// opsDisputeResponse is the dispute queue's row (plan §5 B4a: "list open disputes
// w/ ages + wallet freeze states").
//
// The wallet's freeze state travels WITH the dispute because the two questions
// are always asked together, and `active_freeze_holds` is the one that answers
// what an operator actually wants to know: whether closing this dispute will thaw
// the wallet. Any value above one means no.
type opsDisputeResponse struct {
	// DisputeID is the QUALIFIED key the close verb takes (MP-3); Provider and
	// ProviderDisputeID are its two halves.
	DisputeID         string `json:"dispute_id"`
	Provider          string `json:"provider"`
	ProviderDisputeID string `json:"provider_dispute_id"`
	DepositID         string `json:"deposit_id"`
	SubjectID         string `json:"billing_subject_id"`
	State             string `json:"state"`
	ProviderStatus    string `json:"provider_status"`
	Reason            string `json:"reason,omitempty"`
	// ChargeID is duplicated under the historical `stripe_charge_id` key until
	// the contract release (plan §7).
	ChargeID         string `json:"stripe_charge_id"`
	ProviderChargeID string `json:"provider_charge_id"`
	Livemode         bool   `json:"livemode"`
	// Amount is what the provider withdrew (principal plus our fee); Debited is
	// what the wallet was actually charged; PlatformLoss is the difference. They
	// are three columns rather than one because they are three different meanings
	// and adding them together is a category error (plan r5 note 2).
	Amount       string     `json:"amount"`
	Debited      string     `json:"debited_amount"`
	PlatformLoss string     `json:"platform_loss_amount"`
	Compensated  string     `json:"compensated_amount"`
	OpenedAt     time.Time  `json:"opened_at"`
	AgeSeconds   float64    `json:"age_seconds"`
	StateAt      time.Time  `json:"state_at"`
	EvidenceDue  *time.Time `json:"evidence_due_at,omitempty"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	DebitedAt    *time.Time `json:"debit_settled_at,omitempty"`

	WalletFrozen      bool   `json:"wallet_frozen"`
	FrozenReason      string `json:"wallet_frozen_reason,omitempty"`
	ActiveFreezeHolds int    `json:"active_freeze_holds"`
	OutstandingDebt   string `json:"outstanding_debt"`
}

func opsDisputeToDTO(l billing.DisputeListing, now time.Time) opsDisputeResponse {
	d := l.Dispute
	return opsDisputeResponse{
		DisputeID:         d.DisputeID,
		Provider:          string(d.Provider),
		ProviderDisputeID: d.ProviderDisputeID,
		DepositID:         d.DepositID,
		SubjectID:         d.SubjectID,
		State:             string(d.State),
		ProviderStatus:    d.ProviderStatus,
		Reason:            d.Reason,
		ChargeID:          d.ChargeID,
		ProviderChargeID:  d.ChargeID,
		Livemode:          d.Livemode,
		Amount:            d.Amount.String(),
		Debited:           d.DebitedAmount.String(),
		PlatformLoss:      d.PlatformLossAmount.String(),
		Compensated:       d.CompensatedAmount.String(),
		OpenedAt:          d.OpenedAt,
		AgeSeconds:        d.Age(now).Seconds(),
		StateAt:           d.StateAt,
		EvidenceDue:       d.EvidenceDue,
		ClosedAt:          d.ClosedAt,
		DebitedAt:         d.DebitSettledAt,

		WalletFrozen:      l.WalletFrozen,
		FrozenReason:      l.FrozenReason,
		ActiveFreezeHolds: l.ActiveFreezeHolds,
		OutstandingDebt:   l.OutstandingDebt.String(),
	}
}

// opsFreezeHoldResponse is one reason a wallet is frozen.
type opsFreezeHoldResponse struct {
	HoldID        int64      `json:"hold_id"`
	Kind          string     `json:"kind"`
	Key           string     `json:"key"`
	Reason        string     `json:"reason"`
	Actor         string     `json:"actor,omitempty"`
	PlacedAt      time.Time  `json:"placed_at"`
	AgeSeconds    float64    `json:"age_seconds"`
	ReleasedAt    *time.Time `json:"released_at,omitempty"`
	ReleaseReason string     `json:"release_reason,omitempty"`
	ReleaseActor  string     `json:"release_actor,omitempty"`
}

func opsFreezeHoldToDTO(h billing.FreezeHold, now time.Time) opsFreezeHoldResponse {
	return opsFreezeHoldResponse{
		HoldID:        h.HoldID,
		Kind:          string(h.Kind),
		Key:           h.Key,
		Reason:        h.Reason,
		Actor:         h.Actor,
		PlacedAt:      h.PlacedAt,
		AgeSeconds:    h.Age(now).Seconds(),
		ReleasedAt:    h.ReleasedAt,
		ReleaseReason: h.ReleaseReason,
		ReleaseActor:  h.ReleaseActor,
	}
}
