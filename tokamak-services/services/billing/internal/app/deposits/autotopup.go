package deposits

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Auto top-up (plan P2): the policy a customer sets, and the job that enforces
// it.
//
// # What makes an unattended charge safe here
//
// This is the first path in the service that moves a customer's money with no
// customer present, so its safety properties are stated up front:
//
//   - the CANDIDATE SET is a SQL predicate (ledger.ListAutoTopupCandidates):
//     enabled, below threshold, not frozen, no debt, no auto deposit in flight, a
//     default card, an active subject. The job cannot forget a conjunct.
//   - ONE CHARGE PER BUCKET. The deposit's client_operation_key is
//     `autotopup:<wallet>:<bucket>`, so two replicas racing past the lease, or a
//     process that crashed after the claim, present the SAME key and are answered
//     with the SAME purchase (the (subject, key) uniqueness of B3).
//   - ONE AUTO TOP-UP IN FLIGHT PER WALLET, across buckets. The job's lease is
//     not renewed, so a pass that outlives it can overlap the next replica's pass
//     in a DIFFERENT bucket, where the key does not dedupe. The claim
//     (ledger.CreatePurchase) refuses a second auto top-up while one is in
//     flight, under the wallet row lock every auto top-up claim takes.
//   - the charge IS a deposit. It goes through [Service.Create] with the kind set,
//     so it has a persisted provider request, a deposit-derived idempotency key,
//     a monotone status and the ordinary settlement — nothing new touches money.
//   - a DECLINE is counted and bounded. At MaxFailures the policy is switched off
//     with the provider's decline code as the reason; a transport failure counts
//     for nothing, because it says nothing about the card.
//   - the FREEZE suppresses it (freeze.go's phase-2 note): the card most likely
//     to be disputed is the one that just was.

// autoTopupPortMissing is the 503 for a store that predates the schema.
func autoTopupPortMissing() error {
	return &billing.ProtocolError{
		Code: billing.CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: "auto top-up needs the auto top-up port, which this store does not implement",
		Rule:    "P2-wiring", Alert: billingcontract.AlertPage, Retryable: true,
	}
}

// AutoTopupAvailable reports whether the job can run on this store.
func (s *Service) AutoTopupAvailable() bool {
	return s.autoTopup != nil && s.paymentMethods != nil
}

// ReadAutoTopup is the GET.
func (s *Service) ReadAutoTopup(ctx context.Context, subjectID string) (billing.AutoTopupPolicy, error) {
	if s.autoTopup == nil {
		return billing.AutoTopupPolicy{}, autoTopupPortMissing()
	}
	return s.autoTopup.ReadAutoTopup(ctx, subjectID)
}

// SetAutoTopupRequest is the PUT's input. Amounts are DECIMAL STRINGS.
type SetAutoTopupRequest struct {
	SubjectID string
	Enabled   bool
	Threshold string
	Amount    string
}

// SetAutoTopup validates and stores the policy. The amount is validated against
// the fee schedule that applies to the caller — the same bounds a purchase is
// refused on — because the job's charge IS a purchase and a policy naming an
// amount the schedule refuses would fail on every pass.
func (s *Service) SetAutoTopup(ctx context.Context, req SetAutoTopupRequest) (billing.AutoTopupPolicy, error) {
	if s.autoTopup == nil {
		return billing.AutoTopupPolicy{}, autoTopupPortMissing()
	}
	if err := billing.ValidateSubjectID(req.SubjectID); err != nil {
		return billing.AutoTopupPolicy{}, err
	}
	// One sample of the clock for the whole PUT: the stored Now and the quote
	// the enable is validated against must describe the same instant, or a
	// schedule boundary falling between two reads would validate the amount
	// against one schedule and record the policy at a time the other governs.
	now := s.now()
	cmd := billing.SetAutoTopupCommand{SubjectID: req.SubjectID, Enabled: req.Enabled, Now: now}
	if raw := strings.TrimSpace(req.Threshold); raw != "" {
		v, err := money.Parse(raw)
		if err != nil {
			return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest("threshold: " + err.Error())
		}
		if v.IsNegative() {
			return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest("threshold must not be negative")
		}
		// ZERO CAN NEVER FIRE. The job's claim compares
		// `greatest(0, available) < threshold`, and the left side is never
		// negative, so a policy at "0" is Enabled=true with a safety net that
		// does not exist — the customer reads "top up when I hit zero" and the
		// wallet runs dry with the rule armed. Refused only while ENABLING: a
		// form that switches the feature off round-trips zeroed figures, and
		// turning something off must not be blocked by validating it.
		if req.Enabled && v.IsZero() {
			return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest(
				"threshold must be positive to enable auto top-up: the top-up fires when the " +
					"available balance falls below it, and a balance is never below zero")
		}
		cmd.Threshold = v
	} else if req.Enabled {
		return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest("threshold is required to enable auto top-up")
	}
	if raw := strings.TrimSpace(req.Amount); raw != "" {
		// The amount is only a purchase instruction while auto top-up is ON, so
		// only then is it quoted. TURNING SOMETHING OFF MUST NOT BE BLOCKED BY
		// VALIDATION OF THE THING BEING TURNED OFF: a client that disables by
		// sending the whole settings object back with zeroed figures — which is
		// what a form does — would otherwise be refused "amount must be
		// positive" and have no way to switch the feature off at all. Format is
		// still checked below, so a garbage string is still a 400.
		if req.Enabled {
			// Through the quote path, so the refusal is the purchase's refusal —
			// D4's bounds and cent alignment, against the caller's tier.
			if _, _, _, err := s.quoteFor(ctx, req.SubjectID, s.cfg.Currency, raw, now); err != nil {
				return billing.AutoTopupPolicy{}, err
			}
		}
		v, err := money.Parse(raw)
		if err != nil {
			return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest("amount: " + err.Error())
		}
		cmd.Amount = v
	} else if req.Enabled {
		return billing.AutoTopupPolicy{}, billing.ErrInvalidRequest("amount is required to enable auto top-up")
	}
	return s.autoTopup.SetAutoTopup(ctx, cmd)
}

// AutoTopupResult reports one pass.
type AutoTopupResult struct {
	Candidates int
	Charged    int
	Declined   int
	Replayed   int
	Errors     int
}

// RunAutoTopup is one pass of the job. `interval` sizes the idempotency bucket:
// every attempt for one wallet inside one interval presents the same client key.
func (s *Service) RunAutoTopup(ctx context.Context, interval time.Duration) (AutoTopupResult, error) {
	var out AutoTopupResult
	if !s.AutoTopupAvailable() {
		return out, nil
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	now := s.now()
	candidates, err := s.autoTopup.ListAutoTopupCandidates(ctx, now, 100)
	if err != nil {
		s.metrics.AutotopupRuns.WithLabelValues("error").Inc()
		return out, err
	}
	out.Candidates = len(candidates)
	// The bucket is the run's identity for idempotency across replicas. A
	// sub-second interval would divide by zero; the env loader refuses one, and
	// this refuses it for any future programmatic caller rather than panicking
	// inside a money loop.
	seconds := int64(interval / time.Second)
	if seconds <= 0 {
		seconds = 1
	}
	bucket := now.Unix() / seconds
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		outcome := s.topUpOne(ctx, c, bucket)
		s.metrics.AutotopupRuns.WithLabelValues(outcome).Inc()
		switch outcome {
		case "charged":
			out.Charged++
		case "declined", "disabled":
			out.Declined++
		case "replayed":
			out.Replayed++
		default:
			out.Errors++
		}
	}
	if n, cerr := s.autoTopup.CountAutoTopupDisabled(ctx); cerr == nil {
		s.metrics.AutotopupDisabledWallets.Set(float64(n))
	}
	return out, nil
}

// topUpOne charges one wallet and records the outcome. It returns the metric
// label.
func (s *Service) topUpOne(ctx context.Context, c billing.AutoTopupCandidate, bucket int64) string {
	res, err := s.Create(ctx, CreateRequest{
		SubjectID:       c.SubjectID,
		ClientOpKey:     billing.AutoTopupClientKey(c.WalletID, bucket),
		Amount:          c.Amount.String(),
		Currency:        s.cfg.Currency,
		Kind:            billing.DepositKindAutoTopup,
		Provider:        c.DefaultCard.Provider,
		PaymentMethodID: c.DefaultCard.ProviderPaymentMethodID,
		OffSession:      true,
	})
	if err != nil {
		pe := billing.AsProtocolError(err)
		code := ""
		if pe != nil {
			code = pe.Code
		}
		if autoTopupAmountRefused(pe) {
			return s.disableUnpurchasableAutoTopup(ctx, c, code, err)
		}
		if code == billing.CodeCardUnusable {
			// The provider holds the card and will not charge it (a paused or
			// unverified consent, plan §5.8). That IS a verdict about the card, so
			// it counts as a decline against the policy.
			return s.recordAutoTopupDecline(ctx, c, "", code)
		}
		// A refusal of the moment or a provider failure. Neither says anything
		// about the CARD, so neither counts towards the failure limit: the next
		// pass tries again.
		log.Warn().Err(err).Str("billing_subject_id", c.SubjectID).Str("code", code).
			Msg("auto top-up attempt did not reach the provider's verdict")
		return "error"
	}
	if res.Replayed {
		return "replayed"
	}
	if res.FailureCode != "" {
		return s.recordAutoTopupDecline(ctx, c, res.DepositID, res.FailureCode)
	}
	if _, rerr := s.autoTopup.RecordAutoTopupOutcome(ctx, billing.AutoTopupOutcomeCommand{
		SubjectID: c.SubjectID, DepositID: res.DepositID, Now: s.now(),
	}); rerr != nil {
		log.Error().Err(rerr).Str("billing_subject_id", c.SubjectID).Msg("could not record the auto top-up outcome")
	}
	log.Info().Str("billing_subject_id", c.SubjectID).Str("deposit_id", res.DepositID).
		Str("status", res.Status).Str("amount", c.Amount.String()).Msg("auto top-up charged")
	return "charged"
}

// recordAutoTopupDecline counts a card verdict against the policy and returns
// the metric label.
func (s *Service) recordAutoTopupDecline(ctx context.Context, c billing.AutoTopupCandidate, depositID, reason string) string {
	policy, rerr := s.autoTopup.RecordAutoTopupOutcome(ctx, billing.AutoTopupOutcomeCommand{
		SubjectID: c.SubjectID, DepositID: depositID, Failed: true,
		Reason: reason, MaxFailures: s.cfg.AutoTopupMaxFailures, Now: s.now(),
	})
	if rerr != nil {
		log.Error().Err(rerr).Str("billing_subject_id", c.SubjectID).Msg("could not record the auto top-up decline")
		return "error"
	}
	if !policy.Enabled {
		log.Warn().Str("billing_subject_id", c.SubjectID).Str("reason", policy.DisabledReason).
			Int("failures", policy.Failures).
			Msg("auto top-up switched off after repeated declines")
		return "disabled"
	}
	return "declined"
}

// autoTopupAmountRefused tells a PERMANENT refusal from a passing one.
//
// SetAutoTopup validates the amount against the fee schedule once, at set-time.
// If finance tightens the schedule afterwards — a higher minimum, a lower
// maximum — the stored amount is refused by [Service.Create]'s quote on every
// pass, before any provider call. That refusal is a 422: the request is
// well-formed and this deployment will not sell that amount, and nothing about
// the next pass changes it. Left as an "error" it would never count towards
// MaxFailures (by design — it is not a card verdict), so the policy would stay
// armed, the job would refuse it every thirty seconds forever, and the customer
// would learn nothing.
//
// The 422 is the whole test, and it is deliberately not a list of codes: every
// 422 the purchase path can produce for a job-built request is a function of
// the stored amount and this deployment's schedule, and none of them is
// transient. Everything else — the 409 for a wallet that stopped qualifying, a
// 5xx from the store or the provider — is a condition of the moment and stays
// on the retry path.
func autoTopupAmountRefused(pe *billing.ProtocolError) bool {
	return pe != nil && pe.Status == http.StatusUnprocessableEntity && !pe.Retryable
}

// disableUnpurchasableAutoTopup switches the policy off with
// [billing.AutoTopupDisabledAmountNotPurchasable] and says so at error level:
// this is a customer whose safety net has silently stopped working and who has
// to act (choose a new amount) to get it back, which is what the reason on the
// GET tells them. It returns the metric label.
func (s *Service) disableUnpurchasableAutoTopup(ctx context.Context, c billing.AutoTopupCandidate, code string, cause error) string {
	policy, rerr := s.autoTopup.RecordAutoTopupOutcome(ctx, billing.AutoTopupOutcomeCommand{
		SubjectID: c.SubjectID, Failed: true, Permanent: true,
		Reason: billing.AutoTopupDisabledAmountNotPurchasable, MaxFailures: s.cfg.AutoTopupMaxFailures, Now: s.now(),
	})
	if rerr != nil {
		log.Error().Err(rerr).Str("billing_subject_id", c.SubjectID).
			Msg("could not switch off an auto top-up whose amount the fee schedule refuses")
		return "error"
	}
	log.Error().Err(cause).Str("billing_subject_id", c.SubjectID).Str("code", code).
		Str("amount", c.Amount.String()).Str("reason", policy.DisabledReason).Str("alert", "alert").
		Msg("auto top-up switched off: the stored amount is one the fee schedule now refuses, so every pass would refuse it")
	return "disabled"
}
