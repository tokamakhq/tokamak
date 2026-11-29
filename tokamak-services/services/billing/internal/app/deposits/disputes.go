package deposits

import (
	"context"
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Chargebacks (plan §5 row B4a). Dashboard refunds live in refundreversal.go and
// the periodic repair in disputesweep.go — one file per economic event, which is
// the same seam the ledger layer is split on.
//
// The three share the attribution helpers below, and they share the DISCIPLINE,
// which is the part worth reading before changing any of them.
//
// The authority discipline is B3's, unchanged, and it matters more here rather
// than less. In B3 a stale payload could credit money the provider had already
// taken back; in B4a a stale payload can DEBIT a customer whose bank has already
// given the money back, and a debit is what creates debt. So:
//
//   - the payload NAMES an object and nothing more. Its ids are compared against
//     the ones we already bound (a disagreement has no innocent reading) and its
//     status is logged, never acted on.
//   - the provider is RE-READ before any money effect, every time — not only on
//     an operator replay. A backlogged event, a retried event and a redelivery
//     are exactly as stale as a replay and far more common, and a dispute's
//     status is the field most likely to have moved.
//   - attribution prefers OUR OWN unique columns (the charge, then the payment
//     intent). Metadata may locate a candidate and authorises no mutation until
//     it has proved the product binding, a matching subject, and convergence onto
//     a provider object we created.
//   - an unattributable withdrawal is REFUSED and RECORDED. It is never dropped
//     and never applied to a guess.

// handleDisputeEvent runs one dispute notification through the settlement.
//
// All five dispute event types arrive here and are treated identically, which is
// the point: they are five notifications about one object, and what happens is
// decided by that object's CURRENT state.
func (s *Service) handleDisputeEvent(
	ctx context.Context, provider billing.PaymentProvider, ev billing.PaymentEvent, class billing.EventClassification,
) error {
	// The one authoritative read, with the provider's own answers checked: the id
	// it returned and the band it is in. A provider failure here is not a verdict —
	// it is retryable, and turning it into one would abandon a chargeback because
	// the provider was briefly unavailable. The adapter is the EVENT's (MP-4).
	facts, err := s.readDisputeFacts(ctx, provider, class.DisputeID, "webhook:"+ev.EventType)
	if err != nil {
		return err
	}
	// The payload's own ids, COMPARED against the authoritative read. A payload
	// naming a different charge than the dispute actually has is not a stale
	// payload, it is somebody else's event wearing our dispute id.
	if err := disputeFactsAgree(class, facts); err != nil {
		return err
	}
	res, err := s.settleAuthoritativeFacts(ctx, facts, nil)
	if err != nil {
		return err
	}
	out := disputeOutcome(res, facts)
	s.metrics.Disputes.WithLabelValues(string(out.Outcome)).Inc()
	out.DepositID = res.Dispute.DepositID
	out.DisputeID = facts.Key()
	return s.store.FinishInboxEvent(ctx, ev.Claim(), out, s.now())
}

// settleDispute applies the settlement and logs what moved.
//
// It is separate from the event handler so the ops manual-close verb and the B3
// gate relaxation reach the same code — three callers, one place where a dispute
// can change a wallet.
// `audit`, when non-nil, is written inside the settlement's own transaction and
// only if something moved. The webhook path passes nil: its inbox row already
// records the event, the claim and the outcome. The SWEEP passes one, because
// nothing else would record that a machine decided to move money.
func (s *Service) settleDispute(
	ctx context.Context, dep billing.Deposit, facts billing.ProviderDisputeFacts,
	audit *billing.DisputeOpsAuditCommand,
) (billing.SettleDisputeResult, error) {
	res, err := s.disputes.SettleDispute(ctx, billing.SettleDisputeCommand{
		Facts:     facts,
		DepositID: dep.DepositID,
		Audit:     audit,
		Now:       s.now(),
	})
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	entry := log.Info()
	if res.Debited || res.Compensated {
		// A money movement is logged at WARN even when it is entirely expected: a
		// chargeback is the one provider event a human wants to see in a log without
		// having to query for it.
		entry = log.Warn()
	}
	entry.
		Str("dispute_id", facts.DisputeID).
		Str("deposit_id", dep.DepositID).
		Str("billing_subject_id", dep.SubjectID).
		Str("provider_status", facts.Status).
		Str("state", string(res.Dispute.State)).
		Bool("debited", res.Debited).
		Bool("debit_deferred", res.DebitDeferred).
		Str("reversal", res.Plan.Reversal.String()).
		Str("platform_loss", res.Plan.PlatformLoss.String()).
		Str("debt_created", res.Reversal.DebtCreated.String()).
		Bool("compensated", res.Compensated).
		Bool("froze_wallet", res.FrozeWallet).
		Bool("thawed_wallet", res.ThawedWallet).
		Bool("freeze_suppressed_by_override", res.FreezeSuppressed).
		Int("remaining_freeze_holds", res.RemainingFreezes).
		Msg("dispute settlement applied")
	if res.DebitDeferred {
		// Its own WARN line, because it is a state nobody expects to see and one an
		// operator has to be able to recognise: the provider has taken money that our
		// ledger has not accounted for yet, deliberately, because another dispute on
		// the same payment is holding the exposure. The wallet is frozen, so nothing can
		// be spent meanwhile, and the sweep brings this dispute back when the other one
		// closes.
		log.Warn().
			Str("dispute_id", facts.DisputeID).
			Str("deposit_id", dep.DepositID).
			Str("billing_subject_id", dep.SubjectID).
			Int64("withdrawn_minor", facts.AmountMinor).
			Str("held_by_other_disputes", res.DebitDeferredBy.String()).
			Msg("a chargeback's debit is waiting on another dispute's verdict; the wallet is " +
				"frozen and the debit will be applied when that dispute closes")
	}
	if res.FreezeSuppressed {
		// Its own line, at WARN. Buried in the settlement's fields it is one boolean
		// among fifteen; on its own it is the sentence an operator needs to see —
		// this wallet is trading while a chargeback against it is still live, because
		// a human said so.
		log.Warn().
			Str("dispute_id", facts.DisputeID).
			Str("billing_subject_id", dep.SubjectID).
			Str("state", string(res.Dispute.State)).
			Msg("an audited freeze override is keeping this wallet unfrozen while its dispute is open")
	}
	s.recordDisputeLoss(dep, res)
	return res, nil
}

// recordDisputeLoss moves the loss counters, and it is careful about WHICH loss.
//
// Plan r5 note 2 makes an exposure and a realized loss distinct tagged meanings,
// and the first version of this collapsed them: it added the whole uncovered
// amount to a "realized loss" counter at DEBIT time. That overstates in two
// directions at once —
//
//   - a dispute we first hear about as WON debits and compensates in the same
//     pass, so nothing was ever lost, and
//   - a dispute that is open has lost nothing YET: winning it returns the gross
//     withdrawal, fee included, and the counter had no way to take that back.
//
// So: at debit time the uncovered amount is EXPOSURE (a bound on what could be
// lost), and it becomes REALIZED only when the dispute reaches a state that says
// the money is gone. `LOST` is the only such state; WON and PREVENTED return it.
func (s *Service) recordDisputeLoss(dep billing.Deposit, res billing.SettleDisputeResult) {
	if res.Debited && !res.Compensated && res.Plan.PlatformLoss.IsPositive() {
		s.metrics.DisputeLossExposure.Add(amountFloat(res.Plan.PlatformLoss))
		log.Warn().
			Str("dispute_id", res.Dispute.DisputeID).
			Str("deposit_id", dep.DepositID).
			Str("platform_loss_exposure", res.Plan.PlatformLoss.String()).
			Msg("a dispute withdrew more than the deposit's remaining reversible exposure; " +
				"the difference is exposure the platform absorbs IF the dispute stands — " +
				"never customer debt, and not yet a realized loss")
	}
	// Realized on the transition INTO a losing terminal state, and only on the
	// transition: a redelivery of the closure must not book the loss twice.
	if res.StateChanged && res.Dispute.State == billing.DisputeLost &&
		res.Dispute.PlatformLossAmount.IsPositive() {
		s.metrics.DisputeLoss.Add(amountFloat(res.Dispute.PlatformLossAmount))
		log.Warn().
			Str("dispute_id", res.Dispute.DisputeID).
			Str("deposit_id", dep.DepositID).
			Str("realized_loss", res.Dispute.PlatformLossAmount.String()).
			Msg("a dispute was LOST; the uncovered part of its withdrawal is now realized platform loss")
	}
}

// disputeOutcome projects a settlement onto the inbox's record of it.
//
// The command names the economic effect that actually happened. A call that both
// debited AND compensated — a dispute we first hear about after it was won — says
// so explicitly rather than reporting only the compensation: an incident reader
// needs to know that both halves landed in one pass, because the dispute row's
// two stamps carry the same timestamp and would otherwise look like a
// double-application.
func disputeOutcome(res billing.SettleDisputeResult, facts billing.ProviderDisputeFacts) billing.InboxResult {
	switch {
	case res.TransitionRefused:
		return billing.InboxResult{
			Outcome: billing.OutcomeDisputeTransitionRefused,
			// BOTH states. "The provider re-asserted X" alone left the reader guessing
			// what we hold, which is the half that decides whether the refusal is
			// ordinary (a redelivery) or a problem (a provider that went backwards).
			Detail: "the provider asserts " + string(facts.State) +
				" and we hold " + string(res.Dispute.State) + ", which is not a monotone advance",
		}
	case res.Debited && res.Compensated:
		return billing.InboxResult{
			SettlementCommand: billing.DisputeReversalCommand(res.Dispute.DisputeID),
			Outcome:           billing.OutcomeDisputeCompensated,
			Detail: "debited " + res.Plan.Reversal.String() +
				" and compensated it in the same pass (first seen already " +
				string(res.Dispute.State) + ")",
		}
	case res.Compensated:
		return billing.InboxResult{
			SettlementCommand: billing.DisputeReversalCommand(res.Dispute.DisputeID),
			Outcome:           billing.OutcomeDisputeCompensated,
			Detail:            "compensated " + res.Dispute.CompensatedAmount.String(),
		}
	case res.Debited:
		return billing.InboxResult{
			SettlementCommand: billing.DisputeDebitCommand(res.Dispute.DisputeID),
			Outcome:           billing.OutcomeDisputeDebited,
			Detail: "reversed " + res.Plan.Reversal.String() +
				", platform loss " + res.Plan.PlatformLoss.String(),
		}
	default:
		return billing.InboxResult{
			Outcome: billing.OutcomeDisputeRecorded,
			Detail:  "state " + string(res.Dispute.State),
		}
	}
}

type reversalAttribution struct {
	// kind and providerID are for the refusal message: "dispute du_1" reads
	// differently from "refund ch_1" in an alert.
	kind, providerID string
	// provider is the adapter the withdrawal came from, compared against the
	// deposit's (MP-4).
	provider  billing.ProviderName
	chargeID  string
	intentID  string
	depositID string
	subjectID string
	binding   string
	source    string
}

// attributeReversal resolves the deposit a withdrawal belongs to.
//
// The order is by decreasing authority and it is the same order B3 uses, with the
// CHARGE added at the front because a dispute's most reliable link to us is the
// charge id we bound at settlement:
//
//  1. `deposits.stripe_charge_id` — an id Stripe created and we recorded, UNIQUE.
//  2. `deposits.stripe_payment_intent_id` — likewise, and it is what attributes a
//     dispute on a payment we never finished crediting.
//  3. the charge's metadata, which is caller-writable at the provider and
//     therefore authorises nothing until the binding gate has passed AND the
//     claim has been converged onto an object we created.
//
// An unattributable withdrawal is REFUSED, terminal and paging — unlike B3's
// unattributable payment, which is ordinary. The asymmetry is deliberate and
// [billing.ErrDisputeUnattributable] states it: a payment we cannot place is
// somebody else's product, while a withdrawal we cannot place is either somebody
// else's product OR a hole in our own provenance, and the second one will not fix
// itself.
func (s *Service) attributeReversal(ctx context.Context, in reversalAttribution) (billing.Deposit, error) {
	facts := billing.ProviderPaymentFacts{
		Provider:        in.provider,
		ChargeID:        in.chargeID,
		PaymentIntentID: in.intentID,
		DepositID:       in.depositID,
		SubjectID:       in.subjectID,
		Binding:         in.binding,
		Source:          in.source,
	}
	dep, how, err := s.resolveDeposit(ctx, facts)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeDepositNotFound {
			// On the counter for the flow it came from. Filing an unattributable
			// REFUND under the dispute counter would make a dashboard-refund problem
			// look like a chargeback problem on the one dashboard an operator reads
			// during an incident.
			s.unattributableCounter(in.kind).WithLabelValues("unattributable").Inc()
			log.Error().
				Str("kind", in.kind).
				Str("provider_id", in.providerID).
				Str("charge_id", in.chargeID).
				Str("payment_intent_id", in.intentID).
				Str("metadata_deposit_id", in.depositID).
				Msg("a provider withdrawal does not resolve to any deposit; refusing and recording it")
			return billing.Deposit{}, billing.ErrDisputeUnattributable(in.kind, in.providerID,
				"no charge, payment intent or verifiable metadata of ours matches it")
		}
		return billing.Deposit{}, err
	}
	// Every OTHER identifier is compared against the deposit, immediately after
	// resolution: resolution stops at the first match, so this is the only place
	// that can notice the rest contradicting it.
	if perr := provenanceAgrees(dep, facts); perr != nil {
		return billing.Deposit{}, perr
	}
	if how == resolvedByMetadata {
		if aerr := s.metadataAttributionAllowed(dep, facts); aerr != nil {
			return billing.Deposit{}, aerr
		}
		// The metadata gate's convergence requirement, applied to a WITHDRAWAL.
		//
		// For a payment, convergence means "the deposit already owns a provider
		// object we can re-read". For a dispute or a refund that is not enough on
		// its own: the object we would re-read is the session, and the object the
		// money moved against is the charge. So the session is re-read through our
		// own credential and its charge must be the one this withdrawal names. A
		// same-account product that copied a valid binding tag onto its own charge
		// fails here, because our session does not point at that charge.
		if cerr := s.convergeOnBoundCharge(ctx, dep, in); cerr != nil {
			return billing.Deposit{}, cerr
		}
	}
	return dep, nil
}

// convergeOnBoundCharge re-reads the deposit's own session and requires it to
// name the charge the withdrawal is against.
// unattributableCounter picks the counter for the flow an attribution failed in.
func (s *Service) unattributableCounter(kind string) *prometheus.CounterVec {
	if kind == "refund" {
		return s.metrics.ExternalRefunds
	}
	return s.metrics.Disputes
}

func (s *Service) convergeOnBoundCharge(ctx context.Context, dep billing.Deposit, in reversalAttribution) error {
	if in.chargeID == "" {
		return billing.ErrUnboundProviderObject(dep.DepositID,
			"the "+in.kind+" names no charge, so a metadata-only attribution cannot be "+
				"converged onto a provider object we created")
	}
	confirmed, err := s.confirmPayment(ctx, dep, in.source)
	if err != nil {
		return err
	}
	if confirmed.ChargeID == "" || confirmed.ChargeID != in.chargeID {
		s.metrics.MetadataRecoveries.WithLabelValues("charge_convergence_failed").Inc()
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("kind", in.kind).
			Str("claimed_charge_id", in.chargeID).
			Str("our_charge_id", confirmed.ChargeID).
			Msg("refusing a metadata-only withdrawal: the deposit's own session does not name that charge")
		return billing.ErrUnboundProviderObject(dep.DepositID,
			"the deposit's own checkout session names charge "+quoteOrNone(confirmed.ChargeID)+
				", not "+in.chargeID)
	}
	return nil
}

func quoteOrNone(s string) string {
	if s == "" {
		return "no charge"
	}
	return s
}

// disputeFactsAgree compares the payload's ids against the authoritative read.
//
// Present-and-disagreeing only, the same rule the deposit provenance check uses:
// an absent id in a payload is normal, a present one that names a different object
// is somebody else's event.
func disputeFactsAgree(class billing.EventClassification, facts billing.ProviderDisputeFacts) error {
	for _, c := range []struct{ field, claimed, actual string }{
		{"charge", class.ChargeID, facts.ChargeID},
		{"payment intent", class.PaymentIntentID, facts.IntentID},
	} {
		if c.claimed == "" || c.actual == "" || c.claimed == c.actual {
			continue
		}
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the event says dispute " + facts.DisputeID + " is against " + c.field + " " +
				c.claimed + ", the provider says " + c.actual,
			Rule: "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	return nil
}

// SettleDisputeNow is the RECONCILER's entry point: re-read one dispute by id and
// apply whatever the provider's current state calls for.
//
// Its only caller is the dispute sweep. The operator verb next door
// ([Service.CloseDisputeManually]) deliberately does NOT come through here: it has
// to check terminality and settle on ONE snapshot, and a helper that takes an id
// reads twice — so it calls [Service.readDisputeFacts] and
// [Service.settleAuthoritativeFacts] itself, in that order, with the same facts
// value.
//
// What the two DO share is `settleAuthoritativeFacts`, which is the part that
// matters: an operator verb that reached its own settlement logic would be a
// second place a chargeback can move a wallet, and the two would drift.
func (s *Service) SettleDisputeNow(
	ctx context.Context, providerName billing.ProviderName, disputeID, source string,
	audit *billing.DisputeOpsAuditCommand,
) (billing.SettleDisputeResult, error) {
	provider, err := s.providerNamed(providerName)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	facts, err := s.readDisputeFacts(ctx, provider, disputeID, source)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	return s.settleAuthoritativeFacts(ctx, facts, audit)
}

// readDisputeFacts is the one authoritative read, with the answers the provider
// owes us checked before anything uses them.
//
// The identity check is the one a review found missing: `ReadDispute(id)` was
// never verified to have returned THAT id. A provider or bridge inconsistency
// would then settle a different object while finishing the event that named the
// first — and every subsequent check would pass, because they all read the
// returned object.
func (s *Service) readDisputeFacts(
	ctx context.Context, provider billing.PaymentProvider, disputeID, source string,
) (billing.ProviderDisputeFacts, error) {
	facts, err := provider.ReadDispute(ctx, disputeID)
	if err != nil {
		return billing.ProviderDisputeFacts{}, err
	}
	if err := providerIdentity(provider, &facts.Provider, "a dispute"); err != nil {
		return billing.ProviderDisputeFacts{}, err
	}
	if facts.DisputeID != disputeID {
		return billing.ProviderDisputeFacts{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "a read of dispute " + disputeID + " returned dispute " + facts.DisputeID,
			Rule:    "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if facts.Livemode != provider.Livemode() {
		// The band guard on the AUTHORITATIVE object. The webhook route and the drain
		// both check the event's band; this checks the band of the thing the money
		// would move against.
		return billing.ProviderDisputeFacts{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "dispute " + disputeID + " is livemode=" + boolStr(facts.Livemode) +
				" but this process is livemode=" + boolStr(provider.Livemode()),
			Rule: "B4a-band", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if source != "" {
		facts.Source = source
	}
	return facts, nil
}

// settleAuthoritativeFacts attributes and settles ONE already-read snapshot.
//
// Taking the facts rather than a dispute id is what lets a caller validate and
// settle the SAME snapshot. The manual close needs exactly that: it used to check
// terminality on one read and settle from a second, so a dispute that moved
// between them could be closed — freeze released, reversal compensated — on a
// precondition that no longer held.
func (s *Service) settleAuthoritativeFacts(
	ctx context.Context, facts billing.ProviderDisputeFacts,
	audit *billing.DisputeOpsAuditCommand,
) (billing.SettleDisputeResult, error) {
	dep, err := s.attributeReversal(ctx, reversalAttribution{
		kind: "dispute", providerID: facts.Key(), provider: facts.Provider,
		chargeID: facts.ChargeID, intentID: facts.IntentID,
		depositID: facts.DepositID, subjectID: facts.SubjectID, binding: facts.Binding,
		source: facts.Source,
	})
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	res, err := s.settleDispute(ctx, dep, facts, audit)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	if err := s.reconsiderRestoredExposure(ctx, dep, res); err != nil {
		return billing.SettleDisputeResult{}, err
	}
	return res, nil
}

// CloseDisputeManually is the audited operator verb for a provider-side terminal
// state the webhook missed (plan §5 B4a's ops surface).
//
// It re-reads FIRST and refuses unless the provider itself reports a terminal
// verdict. A local "close" of an open dispute would release the wallet's freeze
// and, on a won verdict, compensate a reversal whose money is still with the
// cardholder's bank — so this verb records a verdict, it does not reach one.
//
// The check and the settlement share ONE snapshot. Reading twice — check the
// first, settle the second — meant a dispute that moved in between could be
// closed on a precondition that had stopped holding, which is the same class of
// defect as deciding money from a stored payload.
//
// `disputeKey` is the QUALIFIED key the ops listing shows (MP-3): the bare id
// for Stripe, `<provider>:<id>` otherwise. It names the adapter to ask.
func (s *Service) CloseDisputeManually(ctx context.Context, disputeKey, actor, reason string) (billing.SettleDisputeResult, error) {
	providerName, disputeID := billing.SplitProviderKey(disputeKey)
	provider, err := s.providerNamed(providerName)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	facts, err := s.readDisputeFacts(ctx, provider, disputeID, "ops:manual-close")
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	if !facts.State.Valid() || !facts.State.Terminal() {
		return billing.SettleDisputeResult{}, billing.ErrDisputeNotTerminal(disputeID, facts.Status)
	}
	res, err := s.settleAuthoritativeFacts(ctx, facts, nil)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	log.Warn().
		Str("dispute_id", disputeID).
		Str("actor", actor).
		Str("reason", reason).
		Str("state", string(res.Dispute.State)).
		Bool("compensated", res.Compensated).
		Bool("thawed_wallet", res.ThawedWallet).
		Msg("operator recorded a provider-side terminal dispute verdict the webhook missed")
	return res, nil
}

// amountFloat renders a money amount for a Prometheus counter.
//
// Metrics are float64 by protocol, so this is the one place a money value is
// allowed to become one — and it is a COUNTER of observed loss, never an input to
// any decision. The exact figure lives on the dispute row.
func amountFloat(a money.Amount) float64 {
	f, err := strconv.ParseFloat(a.String(), 64)
	if err != nil {
		return 0
	}
	return f
}
