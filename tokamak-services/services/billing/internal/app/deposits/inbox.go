package deposits

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The inbox: ingest, then drain.
//
// Ingest is synchronous with the webhook request and does the minimum: verify,
// check the band, store. Draining — classify, resolve the deposit, run the
// settlement command — happens after the 200 has been sent.
//
// That split is the point. The donor did the work INSIDE the request and
// answered 5xx on failure so Stripe would retry, which makes Stripe the retry
// engine and the request timeout the effect's deadline. It works, and it has two
// consequences worth avoiding: a slow ledger write turns into a webhook timeout
// and a redelivery storm, and an event whose handler needs 20 attempts consumes
// 20 inbound HTTP requests that each have to be authenticated and verified
// again. Storing first and draining after makes the retry OURS, with our own
// backoff, and the inbound request cheap.
//
// The cost is that a 200 no longer means "credited". That is why the ops surface
// and the age alert exist: the only way a store-and-drain inbox fails silently
// is if nobody watches the queue.

// Ingest stores a VERIFIED event and returns whether it was new.
//
// It runs on the request path and MUST be fast and MUST NOT have side effects
// beyond the insert — a duplicate is a normal redelivery and gets the same 200
// as a new event, because telling the provider anything else invites a retry of
// an event we already hold.
//
// The event arrives already verified by its adapter ([billing.PaymentProvider.VerifyWebhook])
// and is stored under its QUALIFIED key (MP-3), so two providers cannot collide
// on one event id. The band is asserted here a first time — an adapter whose
// provider carries no livemode on events has filled it from its configured
// environment (MP-8), so the comparison holds by construction for such a
// provider and catches a dashboard misconfiguration for one that does.
func (s *Service) Ingest(ctx context.Context, ev billing.ProviderEvent) (bool, error) {
	if ev.Provider == "" || ev.ID == "" {
		return false, billing.ErrInvalidRequest("a provider event needs a provider and an id")
	}
	provider, err := s.providerNamed(ev.Provider)
	if err != nil {
		return false, err
	}
	if ev.Livemode != provider.Livemode() {
		return false, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusBadRequest,
			Message: "event " + ev.ID + " is livemode=" + boolStr(ev.Livemode) +
				" but the " + string(provider.Name()) + " adapter is livemode=" + boolStr(provider.Livemode()),
			Rule: "B3-band", Terminal: true,
		}
	}
	payload, err := billing.MarshalInboxPayload(ev.Payload)
	if err != nil {
		return false, err
	}
	duplicate, err := s.store.InsertInboxEvent(ctx, billing.PaymentEvent{
		ProviderEventID: ev.Key(),
		Provider:        string(ev.Provider),
		EventType:       ev.Type,
		Livemode:        ev.Livemode,
		APIVersion:      ev.APIVersion,
		Payload:         payload,
		ReceivedAt:      s.now(),
	})
	if err != nil {
		return false, err
	}
	if duplicate {
		s.metrics.InboxProcessed.WithLabelValues("duplicate_delivery").Inc()
		log.Debug().Str("event_id", ev.Key()).Str("type", ev.Type).
			Msg("provider event redelivered; already in the inbox")
		return false, nil
	}
	s.metrics.InboxProcessed.WithLabelValues("received").Inc()
	return true, nil
}

// DrainOptions bounds one drain pass.
type DrainOptions struct {
	Owner string
	// Lease is the claim's lifetime. It must exceed the time one event's
	// processing can take, or a slow event is re-claimed while still in flight —
	// harmless for correctness (the effect is idempotent) but wasteful.
	Lease time.Duration
	Limit int
}

// Drain claims and processes due inbox events. It returns how many it handled.
//
// One event's failure never aborts the pass. A batch that stopped at the first
// bad event would let one permanently-failing event block every event behind it,
// which is the head-of-line blocking a per-event backoff exists to avoid.
func (s *Service) Drain(ctx context.Context, opts DrainOptions) (int, error) {
	if opts.Lease <= 0 {
		opts.Lease = 2 * time.Minute
	}
	if opts.Limit <= 0 {
		opts.Limit = 50
	}
	if opts.Owner == "" {
		opts.Owner = "billing"
	}
	events, err := s.store.ClaimInboxEvents(ctx, opts.Owner, opts.Lease, opts.Limit, s.now())
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, ev := range events {
		if ctx.Err() != nil {
			// A cancelled context (SIGTERM) stops the pass and leaves the rest
			// claimed. Their leases expire and the next drain picks them up —
			// which is exactly what the renewable claim is for.
			break
		}
		if err := s.handleEvent(ctx, ev); err != nil {
			if fenced(err) {
				// Our lease expired mid-flight and the event belongs to somebody
				// else now — another drain, or an operator's replay. Recording a
				// failure would be a lie about their work, and it is fenced anyway;
				// logged at INFO because on a multi-replica deployment this is
				// ordinary, not an incident.
				s.metrics.InboxProcessed.WithLabelValues("fenced_out").Inc()
				log.Info().Str("event_id", ev.ProviderEventID).
					Msg("inbox claim was taken over while this worker was processing it; leaving it alone")
				continue
			}
			s.failEvent(ctx, ev, err)
			continue
		}
		handled++
	}
	return handled, nil
}

// handleEvent runs one event through classification and the settlement command.
func (s *Service) handleEvent(ctx context.Context, ev billing.PaymentEvent) error {
	// The adapter is the ROW's (MP-4): a stored event is re-parsed by the
	// provider named in its `provider` column, and a provider this deployment no
	// longer configures is a recorded refusal, never a fallback.
	providerName, ok := billing.ParseProviderName(ev.Provider)
	if !ok {
		return &billing.ProtocolError{
			Code: billing.CodeProviderNotConfigured, Status: http.StatusConflict,
			Message: "inbox event " + ev.ProviderEventID + " names provider " + ev.Provider +
				", which this binary does not know",
			Rule: "MP-4", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	provider, err := s.providerNamed(providerName)
	if err != nil {
		return err
	}
	// The band guard, a SECOND time. The webhook route already refused an event
	// whose livemode disagrees with the adapter's band, so this is unreachable
	// through that path — but an event can also arrive through an ops replay of a
	// row inserted by a previous binary, and the check that decides whether real
	// money moves should not depend on which door the event came through.
	if ev.Livemode != provider.Livemode() {
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: 409,
			Message: "inbox event " + ev.ProviderEventID + " is livemode=" +
				boolStr(ev.Livemode) + " but the " + string(provider.Name()) + " adapter is livemode=" +
				boolStr(provider.Livemode()),
			Rule: "B3-band", Terminal: true,
		}
	}

	_, bareID := billing.SplitProviderKey(ev.ProviderEventID)
	if ev.EventType == billing.EventTypeDisputeDiscovered {
		// Tokamak's own event (plan §5.7): a dispute the discovery pass listed and
		// could not attribute. Classified here, not by the adapter, and then
		// handled exactly like the provider's dispute event — the authoritative
		// re-read below is what decides anything.
		var p billing.DisputeDiscoveredPayload
		if jerr := json.Unmarshal(ev.Payload, &p); jerr != nil || p.DisputeID == "" {
			return &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: 409,
				Message: "inbox event " + ev.ProviderEventID + " is a discovery event with no readable dispute id",
				Rule:    "B4a", Terminal: true,
			}
		}
		if s.disputes == nil {
			return errDisputePortMissing(ev)
		}
		return s.handleDisputeEvent(ctx, provider, ev, billing.EventClassification{
			Actionable: true, Kind: billing.EventKindDispute,
			DisputeID: p.DisputeID, ChargeID: p.ChargeID, PaymentIntentID: p.PaymentIntentID,
			DisputeStatusHint: p.Status,
		})
	}
	class, err := provider.Classify(billing.ProviderEvent{
		Provider:   providerName,
		ID:         bareID,
		Type:       ev.EventType,
		Livemode:   ev.Livemode,
		APIVersion: ev.APIVersion,
		Payload:    ev.Payload,
		ReceivedAt: ev.ReceivedAt,
	})
	if err != nil {
		return err
	}
	if !class.Actionable {
		// Stored and acknowledged, no effect. Keeping the row is deliberate: "the
		// provider told us X and we did nothing" is a fact worth having when a
		// dispute or a support question arrives later.
		s.metrics.InboxProcessed.WithLabelValues("ignored").Inc()
		return s.finish(ctx, ev, billing.InboxResult{Outcome: billing.OutcomeIgnored})
	}

	// B4a's two flows branch here, before any of the payment path's attribution
	// runs. They share the inbox, the fencing and the backoff, and nothing else:
	// a payment credits a deposit and a reversal debits one, so the checks that
	// bound them are different in every particular.
	switch class.Kind {
	case billing.EventKindDispute:
		if s.disputes == nil {
			return errDisputePortMissing(ev)
		}
		return s.handleDisputeEvent(ctx, provider, ev, class)
	case billing.EventKindRefund:
		if s.disputes == nil {
			return errDisputePortMissing(ev)
		}
		return s.handleRefundEvent(ctx, provider, ev, class)
	case billing.EventKindPaymentMethod:
		return s.handlePaymentMethodEvent(ctx, provider, ev, class)
	case billing.EventKindPayment:
		// The payment path below.
	}

	dep, how, err := s.resolveDeposit(ctx, billing.ProviderPaymentFacts{
		Provider:          providerName,
		DepositID:         class.DepositID,
		CheckoutSessionID: class.SessionID,
		PaymentIntentID:   class.PaymentIntentID,
	})
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeDepositNotFound {
			// Not ours. One Stripe account can serve more than this service, so
			// this is a normal outcome rather than a failure — the donor makes the
			// same call (`route`'s `"unknown"` outcome). Marked processed so it
			// stops being retried, with no command recorded.
			//
			// This is the PAYMENT path's answer, and B4a's reversal path deliberately
			// does not share it: an unattributable payment is somebody else's product,
			// while an unattributable withdrawal is money leaving our account.
			s.metrics.InboxProcessed.WithLabelValues("unattributed").Inc()
			log.Info().Str("event_id", ev.ProviderEventID).Str("type", ev.EventType).
				Msg("provider event does not resolve to a deposit; recording it and moving on")
			return s.finish(ctx, ev, billing.InboxResult{
				Outcome: billing.OutcomeUnattributed,
				Detail:  "no deposit resolves from this event's identifiers",
			})
		}
		return err
	}

	// The payload's provider ids are COMPARED against the ones already bound to
	// the deposit, before anything else looks at the event.
	//
	// They are never USED for money — the credit rests on an authoritative re-read
	// — but a disagreement has no innocent reading: two different charges (or
	// intents, or sessions) for one deposit means either two payments, of which we
	// would be acting on one and ignoring the other, or an event from somewhere
	// else. The previous shape discarded the disagreement silently through a
	// `coalesce(stored, new)`, which is the safe half and the quiet half.
	if err := provenanceAgrees(dep, billing.ProviderPaymentFacts{
		Provider:          providerName,
		CheckoutSessionID: class.SessionID,
		PaymentIntentID:   class.PaymentIntentID,
		ChargeID:          class.ChargeID,
		Source:            "webhook:" + ev.EventType,
	}); err != nil {
		return err
	}

	// MP-16: a provider whose payment object outlives a failed attempt announces a
	// failure as a RE-READ REQUEST, never as a status. The deposit's own provider
	// object is re-read through the ordinary reconcile — the same routine the
	// sweep and the redirect leg use for a deposit that has one — and FAILED /
	// CANCELLED are written only from that authoritative read.
	//
	// `reconcileExisting`, deliberately, rather than the sweep's `Reconcile`: an
	// event must never be allowed to CREATE a way to pay, and a deposit with no
	// provider object is refused here exactly as a paid claim on one is.
	if class.ReReadRequested {
		if how == resolvedByMetadata {
			if err := s.metadataAttributionAllowed(dep, billing.ProviderPaymentFacts{
				Provider:  providerName,
				DepositID: class.DepositID,
				SubjectID: class.SubjectID,
				Binding:   class.Binding,
				Source:    "webhook:" + ev.EventType,
			}); err != nil {
				return err
			}
		}
		updated, rerr := s.reconcileExisting(ctx, dep)
		if rerr != nil {
			return rerr
		}
		s.metrics.InboxProcessed.WithLabelValues("status_recorded").Inc()
		detail := "re-read the provider object on the event's request; status " + string(updated.PaymentStatus)
		if class.FailureCode != "" {
			detail += " (event carried failure " + class.FailureCode + ")"
		}
		return s.finish(ctx, ev, billing.InboxResult{
			DepositID: dep.DepositID,
			Outcome:   billing.OutcomeStatusRecorded,
			Detail:    detail,
		})
	}

	// EVERY stored claim that asserts a payment, and EVERY attribution that only
	// metadata could make, converges here: ask the provider what is true now, on
	// the object this deposit already owns.
	//
	// The two used to be separate special cases — an operator replay re-read the
	// provider, and a metadata-only credit did too — and both were too narrow. A
	// backlogged event, an event retried after a transient failure and a
	// redelivery are all just as stale as a replay, and a metadata-only
	// attribution could still advance a STATUS or bind a provider id from a
	// payload even though it was not trusted to credit from one.
	if class.PaidClaim || how == resolvedByMetadata {
		return s.applyFromProvider(ctx, providerName, ev, dep, how, class)
	}

	// A non-paying event resolved through one of OUR unique provider-id columns.
	// That attribution is unforgeable, so the payload's own status hint is
	// trustworthy enough to record — including the provider's failure code, which
	// an authoritative session read does not carry.
	//
	// The monotone transition is what makes a LATE failure event harmless — it
	// cannot regress a SUCCEEDED deposit, and the refusal is recorded rather than
	// retried.
	if class.StatusHint != "" {
		_, aerr := s.store.AdvanceDeposit(ctx, billing.AdvanceDepositCommand{
			DepositID:         dep.DepositID,
			To:                class.StatusHint,
			ProviderSessionID: class.SessionID,
			ProviderPaymentID: class.PaymentIntentID,
			FailureCode:       class.FailureCode,
			FailureMessage:    class.FailureMsg,
			Now:               s.now(),
		})
		if aerr != nil {
			pe := billing.AsProtocolError(aerr)
			if pe == nil || pe.Code != billing.CodeDepositTerminal {
				return aerr
			}
			// The transition was refused as non-monotone. This is the "late
			// failure cannot regress SUCCEEDED" gate firing, and it is the
			// CORRECT outcome — so the event is processed, not failed.
			s.metrics.InboxProcessed.WithLabelValues("regression_refused").Inc()
			log.Info().
				Str("event_id", ev.ProviderEventID).
				Str("deposit_id", dep.DepositID).
				Str("refused_transition_to", string(class.StatusHint)).
				Msg("provider event would have regressed the deposit's payment status; refused")
			return s.finish(ctx, ev, billing.InboxResult{
				DepositID: dep.DepositID,
				Outcome:   billing.OutcomeRegressionRefused,
				Detail:    "refused a transition to " + string(class.StatusHint),
			})
		}
	}
	s.metrics.InboxProcessed.WithLabelValues("status_recorded").Inc()
	return s.finish(ctx, ev, billing.InboxResult{
		DepositID: dep.DepositID,
		Outcome:   billing.OutcomeStatusRecorded,
		Detail:    "recorded provider status " + string(class.StatusHint),
	})
}

// finish is the one place an event is marked processed, so every outcome travels
// with the row rather than only with a metric.
func (s *Service) finish(ctx context.Context, ev billing.PaymentEvent, res billing.InboxResult) error {
	return s.store.FinishInboxEvent(ctx, ev.Claim(), res, s.now())
}

// errDisputePortMissing is what a dispute or refund event gets on a deployment
// whose store predates B4a's schema.
//
// RETRYABLE rather than terminal: the resolution is a deploy or a migration, and
// the event must still be there when it lands. Recording it as handled would
// discard a chargeback.
func errDisputePortMissing(ev billing.PaymentEvent) error {
	return &billing.ProtocolError{
		Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "event " + ev.ProviderEventID + " (" + ev.EventType + ") needs the dispute " +
			"port, which this store does not implement",
		Rule: "B4a-wiring", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// applyFromProvider resolves an event by ASKING THE PROVIDER, never by trusting
// the payload, and never by creating anything.
//
// Three properties, each replacing a specific defect:
//
//   - it CONFIRMS. The stored payload is what the provider said once; a session's
//     `payment_status` stays `paid` through a refund and a dispute, so a credit
//     taken from stored bytes can move money Stripe has already reclaimed into a
//     write-once credit nothing downstream can undo.
//   - it does not CREATE. The previous version called the sweep's reconcile,
//     which for a deposit with no session re-drove the checkout — so an event
//     asserting a payment could mint a new payable session for a purchase nobody
//     had paid for. That is the single worst shape available: an assertion of
//     payment producing a way to pay.
//   - it records the settlement command only if the deposit is ACTUALLY
//     credited. The command names an economic effect (`deposit:<id>:credit`), and
//     stamping it on an event that credited nothing claims an effect that did not
//     happen — which is exactly what the inbox is read for during an incident.
func (s *Service) applyFromProvider(
	ctx context.Context, providerName billing.ProviderName, ev billing.PaymentEvent, dep billing.Deposit,
	how resolution, class billing.EventClassification,
) error {
	if how == resolvedByMetadata {
		// Metadata may LOCATE a candidate; it may not authorise a mutation. The
		// gate wants the product binding, a matching subject, and a provider
		// object this deposit already owns to converge on.
		if err := s.metadataAttributionAllowed(dep, billing.ProviderPaymentFacts{
			Provider:  providerName,
			DepositID: class.DepositID,
			SubjectID: class.SubjectID,
			Binding:   class.Binding,
			Source:    "webhook:" + ev.EventType,
		}); err != nil {
			return err
		}
	}
	before := dep.CreditedPrincipal
	updated, err := s.reconcileExisting(ctx, dep)
	if err != nil {
		return err
	}

	command := ""
	outcome := billing.OutcomeStatusReconciled
	switch {
	case updated.CreditedPrincipal.IsPositive() && before.IsZero():
		command, outcome = billing.DepositCreditCommand(dep.DepositID), billing.OutcomeCredited
	case updated.CreditedPrincipal.IsPositive():
		// Already credited before this event. Still the credit command — the event
		// IS a notification of that economic effect — but a replay of it.
		command, outcome = billing.DepositCreditCommand(dep.DepositID), billing.OutcomeCreditReplayed
	case class.PaidClaim:
		// The payload claimed a payment and the configured provider account does
		// not report one. That is not a state to file away as handled: either the
		// claim is not ours (a foreign object naming our deposit) or the provider's
		// own view is lagging, and the two need to be told apart by a human.
		//
		// It is RETRYABLE rather than terminal, because a lag resolves itself and a
		// forged claim will keep failing — and a failing event is exactly what the
		// stuck-inbox age alert and the ops listing are for.
		s.metrics.InboxProcessed.WithLabelValues("paid_claim_unconfirmed").Inc()
		return &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "event " + ev.ProviderEventID + " asserts that deposit " + dep.DepositID +
				" was paid, but the configured provider account does not report the payment as " +
				"settled (provider status " + string(updated.PaymentStatus) + ")",
			Rule: "B3-confirm", Alert: billingcontract.AlertWarn, Retryable: true,
		}
	}
	if ev.ReplayedAt != nil {
		log.Warn().
			Str("event_id", ev.ProviderEventID).
			Str("deposit_id", dep.DepositID).
			Str("replayed_by", ev.ReplayedBy).
			Str("outcome", string(outcome)).
			Msg("operator replay resolved against the provider's current state")
	}
	s.metrics.InboxProcessed.WithLabelValues(string(outcome)).Inc()
	return s.finish(ctx, ev, billing.InboxResult{
		SettlementCommand: command,
		DepositID:         dep.DepositID,
		Outcome:           outcome,
	})
}

// failEvent records a failure and schedules the retry.
//
// A TERMINAL failure gets a far-future next attempt rather than being marked
// processed: `failed` with no imminent retry is exactly the state the ops
// surface is for, and marking it processed would hide a payment that disagrees
// with its quote — the one thing that must never be hidden.
func (s *Service) failEvent(ctx context.Context, ev billing.PaymentEvent, cause error) {
	pe := billing.AsProtocolError(cause)
	terminal := pe != nil && pe.Terminal
	next := s.now().Add(billing.InboxBackoff(ev.Attempts))
	label := "failed_retryable"
	if pe != nil && pe.Code == billing.CodeRefundAwaitsDispute {
		// A WAIT, not a failure, and it is not woken by a timer: the transaction that
		// gives a dispute its terminal verdict marks this deposit's deferred events due
		// immediately (`wakeDeferredWithdrawals`). A verdict is the only thing that can
		// change the answer, so the verdict is what schedules the retry.
		//
		// This floor is therefore the SAFETY NET for a wakeup that never happens, and a
		// safety net can be slow. Six hours bounds the cost at four attempts a day per
		// blocked withdrawal for the life of a chargeback, instead of the ninety-six the
		// ordinary 15-minute cap would produce — for an event whose answer cannot change
		// in between.
		if floor := s.now().Add(6 * time.Hour); next.Before(floor) {
			next = floor
		}
		label = "deferred_on_dispute"
	}
	if terminal {
		// Far enough out that the sweep does not spin on it, near enough that a
		// fix deployed today is picked up without an operator having to press
		// replay. The ops surface still lists it immediately, because that query
		// is by AGE and not by next-attempt time.
		next = s.now().Add(6 * time.Hour)
		label = "failed_terminal"
	}
	s.metrics.InboxProcessed.WithLabelValues(label).Inc()
	log.Error().Err(cause).
		Str("event_id", ev.ProviderEventID).
		Str("type", ev.EventType).
		Int("attempts", ev.Attempts).
		Bool("terminal", terminal).
		Time("next_attempt", next).
		Msg("inbox event processing failed")
	blockedOn := ""
	if pe != nil {
		blockedOn = pe.BlockedOnDepositID
	}
	if err := s.store.FailInboxEvent(ctx, ev.Claim(), cause.Error(), next, blockedOn); err != nil {
		if fenced(err) {
			// The event moved on while we were failing it. Whoever holds it now owns
			// its state, and overwriting theirs with our backoff is the thing the
			// fence exists to prevent — most sharply when "whoever" is an operator
			// replay, which would otherwise look like it did nothing.
			log.Info().Str("event_id", ev.ProviderEventID).
				Msg("inbox failure was fenced out; another worker or an operator holds the event")
			return
		}
		log.Error().Err(err).Str("event_id", ev.ProviderEventID).
			Msg("could not record the inbox failure; the claim will expire and the event will be retried")
	}
}

// fenced reports whether an error is the inbox's lost-claim refusal.
func fenced(err error) bool {
	pe := billing.AsProtocolError(err)
	return pe != nil && pe.Code == billingcontract.CodeFencedOut
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
