package deposits

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// The settlement command.
//
// ONE command per provider economic effect, keyed `deposit:<id>:credit` (plan §5
// B3). Every path that could credit a deposit — a `checkout.session.completed`
// webhook, a `payment_intent.succeeded` webhook, an async-payment webhook, the
// reconcile sweep's authoritative read, an operator's inbox replay — converges
// here, and the credit itself lands through B2's `deposit_credit` /
// `debt_repayment` typed operation.
//
// Exactly-once comes from the LEDGER (LG-7's `(effect_type, source_id)`
// uniqueness on the deposit id), not from any caller. That is why converging on
// one command matters even though the ledger would refuse a duplicate anyway:
// with one command the invariant is stated where a reader can see it, and a
// duplicate is a no-op rather than a constraint violation to interpret.

// verificationFailure names the field that disagreed, for the metric label and
// for the log. Naming the field is the difference between "verification failed"
// (which tells an operator nothing) and "amount_total was 2500 and we quoted
// 2580" (which tells them whether it is an attack, a tax setting, or adaptive
// pricing).
type verificationFailure struct {
	field string
	got   string
	want  string
}

func (v verificationFailure) String() string {
	return v.field + ": provider says " + v.got + ", deposit says " + v.want
}

// verify checks the provider's facts against the deposit, field by field.
//
// EVERY field is checked and the first disagreement refuses (plan §5 B3:
// "verify authoritative paid status + exact amount/currency/livemode/deposit-id/
// org metadata before crediting"). There is deliberately no tolerance anywhere,
// including on the amount: a payment for a different amount than we quoted is
// not a payment for this deposit, whatever the difference.
//
// `expectLivemode` is the PROCESS's band, not the deposit's, and both are
// checked. The deposit's livemode says which band it was created in; the
// process's says which band this binary is allowed to credit in. A test-mode
// deposit reaching a live process must not credit even though the deposit's own
// field agrees with the event's.
func verify(dep billing.Deposit, facts billing.ProviderPaymentFacts, expectLivemode bool) []verificationFailure {
	var out []verificationFailure
	add := func(field, got, want string) { out = append(out, verificationFailure{field, got, want}) }

	if !facts.Paid {
		// The gate plan §5 B3 names explicitly: a `checkout.session.completed`
		// whose `payment_status` is `unpaid` MUST NOT credit. It is not an error
		// — the session completed, the payment did not — so the caller treats
		// this refusal as "nothing to do yet" rather than as a failure.
		add("payment_status", "unpaid", "paid")
		return out
	}
	if facts.Provider != "" && dep.Provider != "" && facts.Provider != dep.Provider {
		// Facts from one provider about another provider's deposit have no
		// innocent reading (MP-4).
		add("provider", string(facts.Provider), string(dep.Provider))
	}
	if facts.DepositID != "" && facts.DepositID != dep.DepositID {
		add("metadata.deposit_id", facts.DepositID, dep.DepositID)
	}
	if facts.SubjectID != "" && facts.SubjectID != dep.SubjectID {
		add("metadata.billing_subject_id", facts.SubjectID, dep.SubjectID)
	}
	if facts.AmountTotalMinor != dep.Quote.GrossMinor {
		add("amount_total", strconv.FormatInt(facts.AmountTotalMinor, 10),
			strconv.FormatInt(dep.Quote.GrossMinor, 10))
	}
	if !strings.EqualFold(facts.Currency, dep.Quote.Currency) {
		add("currency", facts.Currency, dep.Quote.Currency)
	}
	if facts.Livemode != dep.Livemode {
		add("livemode", strconv.FormatBool(facts.Livemode), strconv.FormatBool(dep.Livemode))
	}
	if facts.Livemode != expectLivemode {
		add("livemode_band", strconv.FormatBool(facts.Livemode), strconv.FormatBool(expectLivemode))
	}
	// "Was paid" and "is still paid" are different questions, and only a read
	// that expands the charge can answer the second one — a session's
	// `payment_status` stays `paid` after a refund and after a dispute. So any
	// path that re-reads (the reconcile sweep, a metadata-only recovery, an
	// operator replay) refuses money the provider has already taken back, while a
	// plain webhook payload leaves these fields zero and is unaffected.
	//
	// Crediting a refunded payment would not merely be wrong once: the credit is
	// write-once and refund-eligibility reads it, so the wallet would hold
	// spendable credit for money that is already back with the customer.
	if facts.AmountRefundedMinor > 0 {
		add("amount_refunded", strconv.FormatInt(facts.AmountRefundedMinor, 10), "0")
	}
	if facts.Disputed {
		add("disputed", "true", "false")
	}
	if facts.CheckoutSessionID != "" && dep.ProviderSessionID != "" &&
		facts.CheckoutSessionID != dep.ProviderSessionID {
		add("checkout_session_id", facts.CheckoutSessionID, dep.ProviderSessionID)
	}
	if facts.PaymentIntentID != "" && dep.ProviderPaymentID != "" &&
		facts.PaymentIntentID != dep.ProviderPaymentID {
		add("payment_intent_id", facts.PaymentIntentID, dep.ProviderPaymentID)
	}
	// The rest of the provenance chain, on the same present-and-disagreeing rule.
	//
	// These three used to be recorded without ever being compared: the settlement
	// UPDATE writes them with `coalesce(stored, new)`, so a payload naming a
	// DIFFERENT charge than the one already bound was silently discarded and the
	// credit went through. Discarding is the safe half — the stored id survives —
	// but it is silent about a fact that has no innocent reading: two different
	// charges for one deposit means either two payments (of which we would be
	// crediting one and ignoring the other) or an event from somewhere else. Both
	// need a human, and neither is visible if the disagreement is dropped.
	//
	// The customer is included for the same reason it is write-once in the
	// schema: it is who Stripe thinks paid, and a settlement whose customer
	// disagrees with the wallet's bound customer is money arriving from an
	// account we did not expect.
	if facts.ChargeID != "" && dep.ProviderChargeID != "" &&
		facts.ChargeID != dep.ProviderChargeID {
		add("charge_id", facts.ChargeID, dep.ProviderChargeID)
	}
	if facts.BalanceTransactionID != "" && dep.ProviderSettlementID != "" &&
		facts.BalanceTransactionID != dep.ProviderSettlementID {
		add("balance_transaction_id", facts.BalanceTransactionID, dep.ProviderSettlementID)
	}
	if facts.CustomerID != "" && dep.ProviderCustomerID != "" &&
		facts.CustomerID != dep.ProviderCustomerID {
		add("customer_id", facts.CustomerID, dep.ProviderCustomerID)
	}
	return out
}

// onlyReversalDisagreements reports whether every disagreement is one of the two
// "the money came back" flags.
//
// It is a whitelist rather than a subtraction, deliberately: a new field added to
// `verify` is NOT silently absorbed into the relaxed path, it fails closed. The
// alternative — "ignore these two and see what is left" — would quietly extend
// the relaxation to whatever the next reviewer adds.
func onlyReversalDisagreements(failures []verificationFailure) bool {
	if len(failures) == 0 {
		return false
	}
	for _, f := range failures {
		switch f.field {
		case "amount_refunded", "disputed":
		default:
			return false
		}
	}
	return true
}

// Empty-versus-mismatched is a deliberate asymmetry in `verify`.
//
// An EMPTY provider id or metadata value is "this payload did not carry that
// field", which is normal — a `payment_intent.*` event has no session id, a
// webhook whose expansion is configured in the dashboard may omit a customer.
// Refusing on absence would refuse legitimate events. A PRESENT value that
// disagrees is a different fact entirely and always refuses.
//
// The fields that can never be absent — the amount, the currency and both
// livemode flags — have no empty case, so the asymmetry does not weaken the
// checks that actually bound the money.

// CreditResult is what the settlement command reports.
type CreditResult struct {
	// Applied is true when THIS call wrote the effect. False with no error means
	// the deposit was already credited (a replay), which is a success.
	Applied bool
	Deposit billing.Deposit
	// Skipped is true when the payment is not yet settled — an unpaid session,
	// most often. It is not an error and not a credit.
	Skipped bool
	Reason  string
}

// Credit is the settlement command.
//
// It takes the facts a caller extracted and then does NOT trust them for money.
// The deposit is re-resolved here — through our own UNIQUE provider-id columns
// first, the payload's metadata only as a last resort — and the credit itself
// rests on an AUTHORITATIVE RE-READ of the provider object that deposit already
// owns. See [Service.confirmPayment] for why the re-read is unconditional and
// [Service.metadataAttributionAllowed] for what a metadata-only attribution has
// to prove before it is allowed to mutate anything at all.
func (s *Service) Credit(ctx context.Context, facts billing.ProviderPaymentFacts) (CreditResult, error) {
	if !facts.Provider.Valid() {
		// (provider, id) or nothing (MP-2): facts that do not say which provider
		// they came from cannot be resolved through any provider-id column.
		return CreditResult{}, billing.ErrInvalidRequest("provider payment facts must name their provider")
	}
	dep, how, err := s.resolveDeposit(ctx, facts)
	if err != nil {
		return CreditResult{}, err
	}
	// Immediately after resolution and before anything is read or credited.
	// Resolution stops at the first matching identifier, so this is the only
	// place that can notice the OTHER identifiers contradicting it.
	if perr := provenanceAgrees(dep, facts); perr != nil {
		return CreditResult{}, perr
	}
	if !facts.Paid {
		// Nothing asserted yet: an unpaid object is the ordinary "the session
		// completed, the payment did not" case and must not alarm.
		return CreditResult{Deposit: dep, Skipped: true,
			Reason: "the provider has not settled this payment yet"}, nil
	}
	if how == resolvedByMetadata {
		if aerr := s.metadataAttributionAllowed(dep, facts); aerr != nil {
			return CreditResult{}, aerr
		}
	}
	confirmed, cerr := s.confirmPayment(ctx, dep, facts.Source)
	if cerr != nil {
		return CreditResult{}, cerr
	}
	if !confirmed.Paid {
		if how == resolvedByMetadata {
			s.metrics.MetadataRecoveries.WithLabelValues("not_paid_on_reread").Inc()
		}
		return CreditResult{Deposit: dep, Skipped: true,
			Reason: "the configured provider account does not report this payment as settled"}, nil
	}
	if how == resolvedByMetadata {
		s.metrics.MetadataRecoveries.WithLabelValues("confirmed").Inc()
		log.Warn().
			Str("deposit_id", dep.DepositID).
			Str("source", facts.Source).
			Str("provider", string(dep.Provider)).
			Str("checkout_session_id", dep.ProviderSessionID).
			Msg("crediting a metadata-attributed payment after verifying its product binding and " +
				"re-reading the session this deposit owns through the configured provider account")
	}
	return s.creditDeposit(ctx, dep, confirmed)
}

// provenanceAgrees refuses facts whose provider ids disagree with the ones
// already bound to the deposit.
//
// It runs on EVERY path that carries caller-supplied provider ids — the inbox
// drain and the exported settlement command alike — and it runs immediately
// after resolution, before anything is re-read or credited. The reason it cannot
// live only in the drain is the shape of resolution itself: `resolveDeposit`
// stops at the FIRST identifier that matches, so facts naming a foreign checkout
// session AND this deposit's real payment intent resolve through the intent, and
// the conflicting session would then simply be dropped on the floor while the
// stored session was confirmed and credited. The caller's ids are not evidence,
// but a caller's ids that CONTRADICT each other are a fact about the caller.
//
// Present-and-disagreeing only: an ABSENT id is "this payload did not carry that
// field", which is normal — a `payment_intent.*` event has no session, a session
// event has no charge — and refusing on absence would refuse legitimate events.
// An unbound column is the same case from the other side.
//
// All five provider objects are compared, not just the three a webhook usually
// carries. The balance transaction and the customer are the two a finance
// reconciliation joins on, so a disagreement there is the one most likely to be
// discovered by an accountant rather than by us.
//
// The refusal is terminal: the same payload will say the same thing on every
// redelivery, so retrying is not a recovery path. A human has to decide which
// provider object is the real one.
func provenanceAgrees(dep billing.Deposit, facts billing.ProviderPaymentFacts) error {
	err := dep.ProvenanceConflict(facts)
	if err == nil {
		return nil
	}
	// The comparison itself lives on the aggregate, because the STORE re-applies
	// it under the deposit's row lock — this check is the early, loud one and not
	// the authoritative one. What is added here is the log: the store's copy fires
	// with a lock held and cannot afford to say much, and by the time an operator
	// reads the refusal they want to know which object was claimed by whom.
	log.Error().
		Err(err).
		Str("deposit_id", dep.DepositID).
		Str("source", facts.Source).
		Msg("refusing provider facts that name a different provider object than the deposit is bound to")
	return err
}

// confirmPayment re-reads the provider object THIS DEPOSIT owns and returns what
// the provider says NOW.
//
// It is unconditional, and that is the point. A stored payload — a webhook body
// in the inbox, whether it arrived a second ago or is being retried after a
// backlog, whether an operator replayed it or the drain picked it up — says what
// was true when the provider sent it. "Was paid" and "is still paid" are
// different questions: a Checkout session's `payment_status` stays `paid` after a
// refund and after a dispute, so a credit taken from stored bytes can move money
// that Stripe has already taken back. The credit is write-once and refund
// eligibility reads it, so nothing downstream can undo that.
//
// Gating the re-read on "was this an operator replay" was not enough for exactly
// that reason: the ordinary paths — a backlogged event, an event retried after a
// transient failure, a redelivery — are just as capable of being stale, and they
// are far more common than a replay.
//
// The object is the one on the DEPOSIT, never one named by the payload. A
// deposit with no recorded provider object cannot be confirmed and is refused
// rather than re-driven: an event asserting a payment must never be able to
// create a way to pay.
func (s *Service) confirmPayment(
	ctx context.Context, dep billing.Deposit, source string,
) (billing.ProviderPaymentFacts, error) {
	facts, err := s.readAuthoritative(ctx, dep)
	if err != nil {
		// A provider failure is NOT a refusal. It is retryable, and turning it
		// into a terminal verdict would abandon a real payment because Stripe was
		// briefly unavailable — the donor defect this service is built around.
		return billing.ProviderPaymentFacts{}, err
	}
	if source != "" {
		facts.Source = source + "+account-confirmed"
	}
	return facts, nil
}

// readAuthoritative reads the provider object THIS DEPOSIT owns — the Checkout
// session when it has one, the PaymentIntent otherwise (P2's Elements and auto
// top-up deposits have no session at all).
//
// The session is preferred when both are bound because it is the object the
// deposit was created as, and because a session read expands its intent anyway.
// A deposit with neither is refused, never re-driven: an assertion of payment
// must never be able to create a way to pay.
func (s *Service) readAuthoritative(ctx context.Context, dep billing.Deposit) (billing.ProviderPaymentFacts, error) {
	anchor := dep.Anchor()
	if anchor.Kind == billing.AnchorNone {
		return billing.ProviderPaymentFacts{}, billing.ErrUnconfirmablePayment(dep.DepositID,
			"no checkout session or payment intent is recorded for it, so there is no provider object to re-read")
	}
	provider, err := s.providerFor(dep)
	if err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	var facts billing.ProviderPaymentFacts
	switch anchor.Kind {
	case billing.AnchorSession:
		facts, err = provider.ReadPayment(ctx, anchor.ID)
	default:
		facts, err = provider.ReadPaymentIntent(ctx, anchor.ID)
	}
	if err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	if err := providerIdentity(provider, &facts.Provider, "a payment"); err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	return facts, nil
}

// metadataAttributionAllowed is the gate every metadata-only attribution passes
// before it may cause ANY mutation — a credit, a status advance or a provider-id
// binding.
//
// # Why metadata is not identity
//
// Resolution through `deposits.stripe_checkout_session_id` or
// `stripe_payment_intent_id` is unforgeable: those columns hold ids WE created,
// and they are UNIQUE, so an object that resolves through one of them is
// definitionally the object we made. Metadata resolution has none of that. It
// selects the row using a value from the payload, and every check that follows
// then compares the payload against the row the payload chose — leaving amount,
// currency and livemode, all three of which the payer picks.
//
// So another product on the same Stripe account, or a webhook secret paired with
// an API key from a DIFFERENT account (the boot band check proves a band, not an
// account identity), could name our deposit id and have us act on its object.
// That is not only a crediting hazard: a foreign `payment_intent.payment_failed`
// or `checkout.session.expired` could otherwise poison a live deposit's status,
// and a foreign object's ids could be bound to it write-once.
//
// # What has to be true instead
//
//  1. the PRODUCT BINDING verifies — an HMAC over (deposit id, subject id,
//     gross, quote version) keyed by a server secret and written into the
//     object's metadata at session creation. It is the one metadata value a
//     foreign caller cannot produce.
//  2. the subject is PRESENT and matches. Elsewhere an absent metadata value is
//     tolerated because payloads legitimately omit fields; here the payload IS
//     the identity, so an omission is indistinguishable from a foreign object.
//  3. the deposit already owns a provider object, so the claim can be CONVERGED
//     onto something we created and re-read through our own credential.
//
// (3) is not redundant with (1). The tag covers the deposit and the money, not
// the provider object id, so a same-account product can copy a valid tag onto
// its own session; without convergence the re-read would then confirm THAT
// object, in our own account, and every check would pass.
func (s *Service) metadataAttributionAllowed(dep billing.Deposit, facts billing.ProviderPaymentFacts) error {
	s.metrics.MetadataRecoveries.WithLabelValues("attempted").Inc()
	refuse := func(reason, label string) error {
		s.metrics.MetadataRecoveries.WithLabelValues(label).Inc()
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("source", facts.Source).
			Str("reason", reason).
			Msg("refusing to act on a metadata-only attribution: the provider object is not provably ours")
		return billing.ErrUnboundProviderObject(dep.DepositID, reason)
	}
	if !s.binder.Enabled() {
		return refuse("no deposit binding secret is configured, so a provider object that "+
			"carries no id of ours cannot be proved to belong to this product "+
			"(set TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS)", "no_secret")
	}
	if facts.SubjectID == "" {
		return refuse("the object carries no billing subject", "no_subject")
	}
	if facts.SubjectID != dep.SubjectID {
		return refuse("the object names billing subject "+facts.SubjectID+
			", the deposit belongs to "+dep.SubjectID, "subject_mismatch")
	}
	if facts.DepositID != dep.DepositID {
		// Unreachable — this path exists because facts.DepositID selected the row —
		// asserted because the consequence would be acting on the wrong deposit.
		return refuse("the object names a different deposit", "deposit_mismatch")
	}
	if !s.binder.Verify(billing.BindingOf(dep), facts.Binding) {
		return refuse("the object carries no valid product binding for this deposit, "+
			"amount and quote version", "binding_invalid")
	}
	if !dep.HasProviderObject() {
		return refuse("this deposit has no recorded checkout session or payment intent, so a "+
			"metadata-only claim cannot be converged onto a provider object we created", "no_stored_session")
	}
	return nil
}

// creditDeposit is the command with the deposit already resolved. The reconcile
// sweep uses it directly, since it starts from a deposit row.
func (s *Service) creditDeposit(ctx context.Context, dep billing.Deposit, facts billing.ProviderPaymentFacts) (CreditResult, error) {
	provider, perr := s.providerFor(dep)
	if perr != nil {
		return CreditResult{}, perr
	}
	if failures := verify(dep, facts, provider.Livemode()); len(failures) > 0 {
		// An unpaid payment is the ONE refusal that is not an alarm: it is the
		// ordinary state of a session that completed without settling. Every
		// other disagreement means the provider charged something other than what
		// we quoted, and that is a page.
		if len(failures) == 1 && failures[0].field == "payment_status" {
			s.metrics.VerificationRefused.WithLabelValues("payment_status").Inc()
			return CreditResult{Deposit: dep, Skipped: true,
				Reason: "the provider has not settled this payment yet"}, nil
		}
		// THE B4a RELAXATION (plan §5 B4a deliverable 4).
		//
		// A CREDITED deposit whose only disagreements are the two reversal flags is
		// not a verification failure any more: the credit is settled history, the
		// money coming back is a MODELLED ledger operation, and paging an operator
		// for it was B3's honest answer only because that operation did not exist
		// yet. Now it does, so the path becomes an idempotent decision — already
		// reversed, or reverse it now — and it pages for nothing.
		//
		// The narrowness is the safety property. Only `amount_refunded` and
		// `disputed`, only on a deposit that is already credited, and only when
		// every other field still agrees. An amount that disagrees with the quote,
		// a livemode that disagrees with the band, a foreign charge: all still
		// terminal refusals with a page, because none of them has a modelled
		// resolution.
		if s.disputes != nil && onlyReversalDisagreements(failures) && dep.CreditedPrincipal.IsPositive() {
			note, rerr := s.reconcileChargeReversals(ctx, dep, facts)
			if rerr != nil {
				return CreditResult{}, rerr
			}
			s.metrics.VerificationRefused.WithLabelValues("reversal_reconciled").Inc()
			log.Warn().
				Str("deposit_id", dep.DepositID).
				Str("source", facts.Source).
				Str("reversals", note).
				Msg("a settled payment has been refunded or disputed since it was credited; " +
					"the reversal is accounted for and the replay is a no-op")
			// The deposit is re-read rather than returned from the stale view: the
			// reconciliation above moved its reversal aggregates, and a caller that
			// showed the pre-reversal figures would report a balance that had already
			// changed.
			final, ferr := s.store.ReadDeposit(ctx, dep.DepositID)
			if ferr != nil {
				return CreditResult{}, ferr
			}
			return CreditResult{Deposit: final, Skipped: true,
				Reason: "this payment was already credited and has since been reversed: " + note}, nil
		}
		reasons := make([]string, 0, len(failures))
		for _, f := range failures {
			s.metrics.VerificationRefused.WithLabelValues(f.field).Inc()
			reasons = append(reasons, f.String())
		}
		detail := strings.Join(reasons, "; ")
		log.Error().
			Str("deposit_id", dep.DepositID).
			Str("source", facts.Source).
			Str("disagreements", detail).
			Msg("refusing to credit a deposit whose provider payment disagrees with its quote")
		return CreditResult{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "the provider payment for deposit " + dep.DepositID +
				" disagrees with its quote (" + detail + ")",
			Rule: "B3-verify", Alert: billingcontract.AlertPage,
			// Terminal: the payload will say the same thing on every redelivery,
			// so retrying is not a recovery path — a human has to look.
			Terminal: true,
		}
	}

	res, err := s.store.SettleDeposit(ctx, billing.SettleDepositCommand{
		DepositID: dep.DepositID,
		Verified:  facts,
	})
	if err != nil {
		return CreditResult{}, err
	}
	outcome := "credited"
	if res.Duplicate {
		outcome = "replayed"
	}
	s.metrics.DepositsCredited.WithLabelValues(outcome).Inc()
	log.Info().
		Str("deposit_id", dep.DepositID).
		Str("source", facts.Source).
		Str("outcome", outcome).
		Str("debt_repaid", res.DebtRepaid.String()).
		Str("spendable", res.Spendable.String()).
		Msg("deposit settlement command applied")
	return CreditResult{Applied: !res.Duplicate, Deposit: res.Deposit}, nil
}

// resolveDeposit finds the deposit a set of provider facts belongs to.
//
// The order is by decreasing authority: our own UNIQUE columns first, the
// payload's metadata last. Metadata is caller-writable at the provider — the
// donor made it the identity index and had to defend the resulting query
// against injection and case-folding — so it resolves nothing here that a
// unique column could resolve, and when it is the only thing available the
// subsequent `verify` still compares it against the row it selected.
// resolution records HOW a deposit was found, because the answer changes what
// the caller is allowed to do with it. It is a return value rather than a field
// on the facts so it cannot be set by whoever built the facts.
type resolution int

const (
	// resolvedByProviderID means one of OUR unique columns matched: the object
	// carries an id we created, so the attribution is unforgeable.
	resolvedByProviderID resolution = iota
	// resolvedByMetadata means only the payload's `tokamak_deposit_id` matched,
	// i.e. the row was selected using a value the payer could write.
	resolvedByMetadata
)

func (s *Service) resolveDeposit(ctx context.Context, facts billing.ProviderPaymentFacts) (billing.Deposit, resolution, error) {
	type lookup struct {
		name string
		id   string
		how  resolution
		fn   func(context.Context, string) (billing.Deposit, error)
	}
	byID := func(ctx context.Context, id string) (billing.Deposit, error) {
		return s.store.ReadDeposit(ctx, id)
	}
	// Every provider-id lookup is (provider, id), never id alone (MP-2). Facts
	// with no provider can only come from in-process code, so the provider-id
	// lookups are simply unavailable to them and the metadata path — with its
	// binding gate — is all that remains.
	provider := facts.Provider
	resolver, _ := s.store.(depositResolver)
	var candidates []lookup
	if resolver != nil && provider != "" {
		candidates = append(candidates,
			lookup{"checkout_session", facts.CheckoutSessionID, resolvedByProviderID,
				func(ctx context.Context, id string) (billing.Deposit, error) {
					return resolver.ReadDepositByCheckoutSession(ctx, provider, id)
				}},
			lookup{"payment_intent", facts.PaymentIntentID, resolvedByProviderID,
				func(ctx context.Context, id string) (billing.Deposit, error) {
					return resolver.ReadDepositByPaymentIntent(ctx, provider, id)
				}},
		)
	}
	// The CHARGE, for B4a. It is the most reliable link a dispute or a dashboard
	// refund has to us — an id the provider created and we bound at settlement,
	// UNIQUE per provider on the deposit — and it is tried after the session and
	// the intent only because a payment event that carries all three resolves
	// identically through any of them.
	if s.disputes != nil && provider != "" {
		candidates = append(candidates,
			lookup{"charge", facts.ChargeID, resolvedByProviderID,
				func(ctx context.Context, id string) (billing.Deposit, error) {
					return s.disputes.ReadDepositByCharge(ctx, provider, id)
				}})
	}
	candidates = append(candidates, lookup{"metadata", facts.DepositID, resolvedByMetadata, byID})

	var lastErr error
	for _, c := range candidates {
		if c.id == "" {
			continue
		}
		dep, err := c.fn(ctx, c.id)
		if err == nil {
			return dep, c.how, nil
		}
		pe := billing.AsProtocolError(err)
		if pe == nil || pe.Code != billing.CodeDepositNotFound {
			return billing.Deposit{}, c.how, err
		}
		lastErr = err
	}
	if lastErr != nil {
		return billing.Deposit{}, resolvedByMetadata, lastErr
	}
	// No identifier at all. This is a real case rather than a defensive one:
	// one Stripe account can serve more than this service, so an event that
	// names nothing we know is not ours. It is NOT an error, and the caller
	// records it as an unattributable event.
	return billing.Deposit{}, resolvedByMetadata, &billing.ProtocolError{
		Code: billing.CodeDepositNotFound, Status: http.StatusNotFound,
		Message: "the provider event carries no identifier that resolves to a deposit",
		NoStore: true,
	}
}

// depositResolver is the optional provider-id lookup half of the store.
//
// It is asserted rather than required on billing.DepositStore because those two
// methods exist purely for event attribution and have no business on the port a
// test fake has to implement in full. A fake that omits them makes the command
// fall back to metadata resolution, which is exactly what happens in production
// for a payment-intent event with no known intent id.
type depositResolver interface {
	ReadDepositByCheckoutSession(ctx context.Context, provider billing.ProviderName, sessionID string) (billing.Deposit, error)
	ReadDepositByPaymentIntent(ctx context.Context, provider billing.ProviderName, intentID string) (billing.Deposit, error)
}

// Reconcile brings ONE deposit closer to terminal, using the provider as the
// authority. It is the SWEEP's per-deposit body, and the only entry point that
// may CREATE anything.
//
// The create is the sweep's alone for a reason. A deposit with no session is one
// whose create crashed before or during the provider call — the donor's scanner
// skipped exactly those rows (`externalId == ""` was a bare `continue`, and its
// own comment admits a row could stay PENDING "forever") — and re-driving it
// under the persisted idempotency key and the persisted request body either
// returns the original session or creates the only one. Nothing about an
// incoming EVENT justifies that: see [Service.reconcileExisting].
func (s *Service) Reconcile(ctx context.Context, dep billing.Deposit) (billing.Deposit, error) {
	if !dep.HasProviderObject() && !dep.Nonterminal() {
		// A negative-terminal deposit with no provider object, visited under the
		// grace window. There is nothing to ask the provider about — no object ever
		// existed — and re-driving a create for a payment the provider already
		// refused would create a NEW chance to pay against a deposit the customer
		// has moved on from.
		return dep, nil
	}
	if !dep.HasProviderObject() {
		return s.redriveCheckout(ctx, dep)
	}
	return s.reconcileExisting(ctx, dep)
}

// reconcileExisting asks the provider about the payment this deposit ALREADY
// owns, and never creates one.
//
// This is the operation every event-driven path uses, and the distinction from
// [Service.Reconcile] is the whole point. A stored event asserting "this deposit
// was paid" used to reach a code path that, for a deposit with no session, would
// CREATE one — so an event claiming a payment could mint a fresh payable session
// for a purchase nobody had paid for. An assertion of payment is the last thing
// that should be allowed to create a way to pay.
//
// A deposit with no persisted provider object is therefore a refusal here rather
// than a re-drive: there is nothing to confirm the claim against, and confirming
// is the only thing this operation does.
func (s *Service) reconcileExisting(ctx context.Context, dep billing.Deposit) (billing.Deposit, error) {
	if !dep.HasProviderObject() {
		return dep, billing.ErrUnconfirmablePayment(dep.DepositID,
			"this deposit has no recorded checkout session or payment intent, so there is no provider "+
				"object to re-read; an event that asserts a payment must never be allowed to create one")
	}
	facts, err := s.readAuthoritative(ctx, dep)
	if err != nil {
		return dep, err
	}
	// MP-15 / plan §5.8: a separately-confirmed intent found still awaiting a
	// payment method with a persisted confirm request is a confirm of UNKNOWN
	// outcome. On a provider whose idempotency retention is undocumented it is
	// parked, never re-confirmed automatically.
	if parked, perr := s.parkAmbiguousConfirm(ctx, dep, facts); perr != nil {
		return parked, perr
	}
	// P2: an intent nobody confirmed does not expire on its own the way a session
	// does. Past the session TTL it is cancelled AT THE PROVIDER, and the
	// provider's word after the cancel is what gets recorded — never a local
	// guess at a terminal status.
	facts = s.abandonStaleIntent(ctx, dep, facts)
	if facts.Paid {
		res, cerr := s.creditDeposit(ctx, dep, facts)
		if cerr != nil {
			return dep, cerr
		}
		if !res.Skipped {
			return res.Deposit, nil
		}
	}
	// Not settled. Record what the provider says through the monotone
	// transition, which refuses a regression on its own — so a stale read
	// cannot undo a newer webhook.
	status := statusFromFacts(facts)
	if status == billing.PaymentSucceeded {
		// Unreachable: this line is below the `facts.Paid` branch, and
		// statusFromFacts only answers SUCCEEDED for a paid payment. It is
		// clamped rather than passed on because SUCCEEDED is reachable only
		// through the settlement command (deposits_succeeded_iff_credited), so
		// attempting it here would refuse — and a refusal is the wrong signal for
		// "the provider says paid and something above already handled it".
		log.Warn().Str("deposit_id", dep.DepositID).Str("source", facts.Source).
			Msg("reconcile reached the status branch with a settled payment; leaving the deposit alone")
		return dep, nil
	}
	updated, err := s.store.AdvanceDeposit(ctx, billing.AdvanceDepositCommand{
		DepositID:          dep.DepositID,
		To:                 status,
		ProviderSessionID:  facts.CheckoutSessionID,
		ProviderPaymentID:  facts.PaymentIntentID,
		ProviderCustomerID: facts.CustomerID,
		// The provider's OWN terminal verdict ends a park: there is nothing left
		// for a human to decide about a payment the provider has cancelled or
		// refused. A nonterminal read leaves the park exactly as it was.
		ClearPark: dep.Parked() && status.IsTerminal(),
		Now:       s.now(),
	})
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Code == billing.CodeDepositTerminal {
			// The transition was refused as non-monotone, which means the stored
			// state is already at least as advanced. Nothing to do, and not a
			// failure — `updated` carries the truthful current state.
			return updated, nil
		}
		return dep, err
	}
	return updated, nil
}

// parkAmbiguousConfirm is plan §5.8's recovery rule for a SEPARATE confirm
// (MP-15) whose outcome was lost.
//
// The shape it looks for is exact: the deposit is anchored on an intent, the
// provider confirms in a second call, the purchase operation has a PERSISTED
// confirm request — which is written only immediately before the confirm is
// sent — and the authoritative read says the intent is still awaiting a payment
// method. That combination means a confirm was sent and its answer never
// recorded. Re-sending it would be a second charge attempt under a key whose
// retention the provider does not document (plan §10 Q1), so the deposit is
// PARKED with `confirm_ambiguous`; the operator's reconcile verb re-reads it —
// SUCCEEDED credits through the ordinary path, still-unconfirmed offers the
// cancel the abandonment path also performs after the checkout TTL — and no
// second payment is ever minted. A browser-confirmed intent has no persisted
// confirm request and is untouched here.
//
// Inside a DOCUMENTED retention window a re-confirm under the same key is a
// replay and the deposit is left to the ordinary path.
// confirmInFlightGrace is how long after its request was persisted a separate
// confirm is presumed still in flight (an HTTP call plus the drain's own
// stamp), before a missing outcome counts as lost.
const confirmInFlightGrace = 5 * time.Minute

func (s *Service) parkAmbiguousConfirm(ctx context.Context, dep billing.Deposit, facts billing.ProviderPaymentFacts) (billing.Deposit, error) {
	if dep.Parked() || facts.Paid || !dep.AnchoredOnPaymentIntent() || dep.ProviderPaymentID == "" {
		return dep, nil
	}
	// A deposit that already recorded a TERMINAL verdict has no lost outcome: a
	// declined separate confirm leaves the intent payable at the provider
	// (REQUIRES_PAYMENT_METHOD) and the persisted confirm request in place, and
	// the terminal-grace re-read would otherwise read exactly the shape below
	// and park a decline as ambiguous — a false page, and a FAILED deposit
	// hidden from the sweep.
	if dep.PaymentStatus.IsTerminal() {
		return dep, nil
	}
	if statusFromFacts(facts) != billing.PaymentCheckoutCreated {
		return dep, nil
	}
	provider, perr := s.providerFor(dep)
	if perr != nil {
		return dep, nil
	}
	if !provider.Capabilities().SeparateConfirm {
		return dep, nil
	}
	op, oerr := s.purchaseOperationFor(ctx, dep)
	if oerr != nil || len(op.ProviderConfirmRequest) == 0 {
		return dep, nil
	}
	// The confirm request is persisted IMMEDIATELY before the confirm is sent and
	// stamps the operation's updated_at, so an operation younger than the grace is
	// a confirm that may still be in flight — its answer is not lost, it has not
	// arrived. Only an outcome missing past the grace is ambiguous. Keyed off the
	// confirm's own timestamp, not the deposit's age or the retention policy:
	// for a provider whose retention is unknown the policy never permits a
	// re-drive, which would have parked (and paged) every in-flight confirm.
	// Measured on the DATABASE clock at both ends (the stamp and UpdatedAge), so
	// skew between the replica that sent the confirm and the one sweeping cannot
	// shrink the grace.
	if op.UpdatedAge < confirmInFlightGrace {
		return dep, nil
	}
	if provider.IdempotencyPolicy().ReDriveAllowed(s.now().Sub(dep.CreatedAt)) {
		return dep, nil
	}
	reason := "confirm_ambiguous: a saved-card confirm was sent for payment intent " + dep.ProviderPaymentID +
		" and its outcome was never recorded; the provider still reports the intent awaiting a payment method, " +
		"and its idempotency retention is undocumented, so it is not re-confirmed automatically"
	refusal := &billing.ProtocolError{
		Code: billing.CodeOperatorReview, Status: http.StatusConflict,
		Message: "deposit " + dep.DepositID + " has a confirm of unknown outcome on payment intent " +
			dep.ProviderPaymentID + "; it is parked rather than re-confirmed (MP-15, plan §5.8). " +
			"POST /internal/v1/ops/deposits/" + dep.DepositID + "/reconcile re-reads it: a settled intent " +
			"credits, an unconfirmed one is cancelled after the checkout TTL",
		Rule: "MP-15-confirm-ambiguous", Alert: billingcontract.AlertPage, Terminal: true,
	}
	return s.park(ctx, dep, reason, refusal)
}

// statusFromFacts is the sweep's status verdict.
//
// It prefers the provider's OWN mapped status, which is what makes the sweep
// able to terminate: an expired, unpaid session maps to CANCELLED, so an
// abandoned checkout leaves the queue without needing a
// `checkout.session.expired` webhook to have arrived. Without that the sweep
// could only ever conclude "not paid yet", and every abandoned purchase would be
// swept indefinitely and closable only by hand.
//
// The fallback is deliberately CONSERVATIVE, and that direction matters more
// than the terminating one. A source that carried no usable status maps to a
// nonterminal state, because guessing a terminal one abandons a payment that may
// still land — and abandoning a real payment is the single outcome no later
// process can repair.
func statusFromFacts(facts billing.ProviderPaymentFacts) billing.PaymentStatus {
	if facts.Paid {
		return billing.PaymentSucceeded
	}
	if facts.Status.Valid() {
		return facts.Status
	}
	if facts.PaymentIntentID == "" && facts.CheckoutSessionID != "" {
		// A session with no payment intent has not been paid for at all, and no
		// status came through to say whether it is still open. Nonterminal.
		return billing.PaymentCheckoutCreated
	}
	return billing.PaymentProcessing
}

// AgeAlert is the age-based alert of plan §5 B3. It logs and it moves a gauge —
// both, because a log line is what an on-call engineer reads at 3am and a gauge
// is what pages them in the first place.
func (s *Service) AgeAlert(kind string, count int, oldest time.Duration, threshold time.Duration) {
	switch kind {
	case "deposit":
		s.metrics.NonterminalDeposits.Set(float64(count))
		s.metrics.OldestNonterminalAgeSeconds.Set(oldest.Seconds())
	case "inbox":
		s.metrics.StuckInboxEvents.Set(float64(count))
	}
	if oldest >= threshold && count > 0 {
		log.Error().
			Str("kind", kind).
			Int("count", count).
			Dur("oldest_age", oldest).
			Dur("threshold", threshold).
			Msg("billing has unresolved provider state older than the alert threshold")
	}
}
