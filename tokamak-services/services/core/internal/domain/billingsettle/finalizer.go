package billingsettle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// ── The fenced finalizer (ADR-0002 §5, §8) ──────────────────────────────────
//
// It resolves the attempts nothing else will: the ones whose handler died, whose
// provider call failed after dispatch, or whose previous finalizer crashed
// holding the fence. Each one is a customer's credit reserved on the billing side
// until something resolves it, and AT-11 makes an UNCERTAIN row an OPEN ALERT
// rather than a queue entry — so the finalizer's job is to make the backlog
// drain, not to make it tidy.
//
// FOUR RULES, each of which is a defect if dropped:
//
//  1. IT CLAIMS THE FENCE FIRST, with a strictly higher token (AT-23). The claim
//     is what excludes a live handler and every other finalizer: the settle
//     transaction is guarded on `settlement_fence_token = :held`, so once this
//     worker has raised the token, a handler still holding the old one commits
//     nothing and emits no envelope (AT-19a).
//
//  2. IT QUERIES THE PROVIDER WHERE IT CAN, and prefers authoritative evidence
//     over local inference (AT-26). Where it cannot — which is every provider in
//     this build, because none of core's clients exposes a generation lookup — it
//     falls back to the CHILD RECORD committed before the outbound call, and
//     records that it did so in `evidence_kind`. AT-26 requires the fallback to be
//     recorded, not merely permitted.
//
//  3. IT RESOLVES EXACTLY ONCE (AT-34), and the enforcement is structural: the
//     resolution table's execution_id primary key. A second finalizer that got
//     past the fence would still fail there.
//
//  4. AT THE EVIDENCE WINDOW'S EXPIRY WITH NOTHING, IT RELEASES (AT-36): an
//     audited RELEASE at EXPOSURE_ONLY for the full ceiling, the route flagged,
//     the customer unblocked. It is the one place the platform deliberately eats
//     an unknown rather than hold a customer's credit indefinitely, and the
//     conservative direction is the customer's — nobody is charged for a
//     generation nobody can evidence.
//
// WHAT IT DELIBERATELY WILL NOT DO is settle an attempt whose evidence window is
// still open and whose evidence it could not obtain. Doing so would turn every
// transient provider outage into a wave of platform-absorbed releases, which is
// AT-34's window existing for no reason. Those rows stay UNCERTAIN and keep
// alarming, which is what AT-11 asks for.

// FinalizerConfig holds the sweep knobs.
type FinalizerConfig struct {
	// Batch bounds one pass so a backlog cannot hold a connection open
	// indefinitely.
	Batch int

	// Lease is how long a fence claim is exclusive. It MUST exceed the provider
	// query's own timeout, or the claim expires while the query is in flight and a
	// second finalizer raises the token — at which point the first one's settle
	// matches zero rows and its whole pass was wasted.
	Lease time.Duration

	// OwnerID names this worker in the claims it takes, so a stuck lease can be
	// traced to a process rather than merely observed.
	OwnerID string
}

func (c FinalizerConfig) withDefaults() FinalizerConfig {
	if c.Batch <= 0 {
		c.Batch = 50
	}
	if c.Lease <= 0 {
		c.Lease = 2 * time.Minute
	}
	if c.OwnerID == "" {
		c.OwnerID = "billing-finalizer"
	}
	return c
}

// Finalizer resolves abandoned attempts.
type Finalizer struct {
	settler   *Settler
	attempts  billingattempt.Repository
	providers billingattempt.ProviderRepository
	evidence  ProviderEvidence
	clock     Clock
	cfg       FinalizerConfig
	log       zerolog.Logger
}

// NewFinalizer wires the sweeper.
func NewFinalizer(
	settler *Settler,
	attempts billingattempt.Repository,
	providers billingattempt.ProviderRepository,
	evidence ProviderEvidence,
	clock Clock,
	cfg FinalizerConfig,
	log zerolog.Logger,
) *Finalizer {
	return &Finalizer{
		settler: settler, attempts: attempts, providers: providers,
		evidence: evidence, clock: clock, cfg: cfg.withDefaults(),
		log: log.With().Str("component", "billing-settlement-finalizer").Logger(),
	}
}

// FinalizeResult reports one pass.
type FinalizeResult struct {
	Claimed   int
	Settled   int
	Deferred  int
	Failed    int
	FencedOut int

	// Backlog is how many attempts are still UNCERTAIN after the pass. AT-11 makes
	// it an open alert rather than a gauge somebody may consult.
	Backlog int64
}

// Sweep claims and resolves one batch.
//
// PER-ATTEMPT FAILURES DO NOT ABORT THE PASS. One attempt whose provider is
// unreachable must not stop every other attempt's hold from being released, and
// the failure is durable on the row rather than held in this worker.
func (f *Finalizer) Sweep(ctx context.Context) (FinalizeResult, error) {
	var out FinalizeResult
	if f == nil || f.attempts == nil || f.settler == nil {
		return out, nil
	}
	now := f.clock.Now()

	candidates, err := f.attempts.ListFinalizable(ctx, now, f.cfg.Batch)
	if err != nil {
		return out, fmt.Errorf("billingsettle: list finalizable attempts: %w", err)
	}
	for i := range candidates {
		a := candidates[i]
		f.finalizeOne(ctx, &a, now, &out)
	}
	if backlog, err := f.attempts.CountUncertain(ctx); err == nil {
		out.Backlog = backlog
	}
	return out, nil
}

// finalizeOne claims the fence, gathers evidence and settles.
func (f *Finalizer) finalizeOne(ctx context.Context, a *billingattempt.Attempt, now time.Time, out *FinalizeResult) {
	// 1. THE FENCE, FIRST AND STRICTLY HIGHER.
	//
	// The token is `current + 1` rather than a timestamp or a random value: AT-23
	// requires it to strictly exceed the stored one and billing refuses a lower one
	// (AZ-22), so it has to be an ordering the two sides agree on. A worker that
	// cannot name the token it holds cannot carry it in the envelope either (AT-25).
	token := a.SettlementFenceToken + 1
	claimed, err := f.attempts.ClaimFence(ctx, billingattempt.FenceClaim{
		ExecutionID: a.ExecutionID,
		NewToken:    token,
		OwnerID:     f.cfg.OwnerID,
		LeaseUntil:  now.Add(f.cfg.Lease),
		Now:         now,
	})
	if err != nil {
		out.Failed++
		f.log.Warn().Err(err).Str("execution_id", a.ExecutionID.String()).
			Msg("could not claim the settlement fence")
		return
	}
	if !claimed {
		// Somebody else holds a live lease. Not a failure: it is what the lease is
		// for, and the other worker is doing the work.
		out.FencedOut++
		return
	}
	out.Claimed++
	a.SettlementFenceToken = token

	// A complete live observation takes precedence over partial child evidence.
	// Reuse the original outcome and request dimensions, but the newly claimed fence.
	if f.settler.deps.Evidence != nil {
		req, err := f.settler.deps.Evidence.Recall(ctx, a.ExecutionID)
		if err != nil {
			out.Failed++
			f.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).Msg("could not read durable settlement evidence")
			return
		}
		if req != nil {
			req.Attempt, req.Now = a, now
			_, err = f.settler.Settle(ctx, *req)
			if errors.Is(err, ErrFencedOut) {
				out.FencedOut++
			} else if err != nil {
				out.Failed++
				f.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).Msg("could not replay durable settlement evidence")
			} else {
				out.Settled++
			}
			return
		}
	}

	// 2. EVIDENCE. Authoritative first (AT-26), then the child record, then
	// nothing.
	observed, serving, failed, source, err := f.gather(ctx, a)
	if err != nil {
		out.Failed++
		f.log.Warn().Err(err).Str("execution_id", a.ExecutionID.String()).
			Msg("could not gather settlement evidence")
		return
	}

	// 3. THE OUTCOME, derived from what the evidence says rather than from the
	// attempt state — the state says how far the machine got.
	var outcome Outcome
	hint := ""
	switch {
	case observed.RatedActualKnown:
		// Evidence exists. Whatever interrupted the request, the provider did work
		// and reported it, so the evidenced cost is chargeable (AT-39 rows 3–5). The
		// row used is the disconnect one because that is what an interrupted
		// generation with obtainable usage IS — the finalizer never sees a request
		// that completed cleanly on the handler's own path.
		outcome = OutcomeClientDisconnect
		hint = "finalizer_evidence_" + source

	case f.windowExpired(a, now):
		// AT-36. The audited discretionary release.
		outcome = OutcomeEvidenceWindowExpired
		hint = "evidence_window_expired"

	default:
		// The window is still open and there is nothing to rate. Settling now would
		// turn every transient provider outage into a wave of platform-absorbed
		// releases, which is AT-34's window existing for no reason. The row stays
		// UNCERTAIN and keeps alarming (AT-11).
		out.Deferred++
		f.recordDeferral(ctx, a, token)
		return
	}

	res, err := f.settler.Settle(ctx, SettleRequest{
		Attempt:  a,
		Outcome:  outcome,
		Observed: observed,
		// BOTH HALVES OF THE SERVING IDENTITY, from the one read that produced the
		// evidence. Naming the provider and letting the pricing version fall back to
		// the parent's is what made an abandoned fallback trip the primary's triple.
		ServingProvider:       serving.ProviderKey,
		ServingPricingVersion: serving.PricingVersion,
		// AT-14's safety half: a provider that failed after doing work still cost the
		// platform money, and if it alone exceeded the hold its own triple is
		// mispriced. See SettleRequest.FailedInteractions.
		FailedInteractions: failed,
		Usage:              usageRowFor(a, observed),
		ReleaseReasonHint:  hint,
		Now:                f.clock.Now(),
	})
	switch {
	case errors.Is(err, ErrFencedOut):
		// A higher token took over between the claim and the commit. Abort without
		// retrying under the old token (AT-24).
		out.FencedOut++
		return
	case errors.Is(err, ErrAlreadySettled):
		// Somebody settled it. That is the outcome this pass wanted.
		out.Settled++
		return
	case err != nil:
		out.Failed++
		f.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).
			Msg("could not settle an abandoned attempt; the hold is still standing")
		return
	}
	out.Settled++
	if outcome == OutcomeEvidenceWindowExpired {
		// AT-36 is AUDITED precisely because it is discretionary. Error level with a
		// stable event name, and it names the amount so the standing exposure is
		// countable rather than merely visible.
		f.log.Error().
			Str("event", DiscretionaryReleaseEvent).
			Str("alert", "page").
			Str("execution_id", a.ExecutionID.String()).
			Str("billing_subject_id", a.BillingSubjectID).
			Str("route_producer", string(a.RouteProducer)).
			Str("exposure_bound", Canonical(res.Resolution.Money.ExposureBound)).
			Msg("the evidence window expired with nothing to rate: the hold is released, the " +
				"customer is not charged, and the platform absorbs the ceiling as EXPOSURE " +
				"(AT-36). This is a discretionary loss and the route needs review")
	}
}

// DiscretionaryReleaseEvent is the stable log event name an alert rule keys on.
const DiscretionaryReleaseEvent = "billing_settlement_discretionary_release"

// recordDeferral notes why an attempt was left unsettled.
//
// It writes the reason onto the row rather than only logging it, because the row
// is what the next operator reads (AT-33's argument applied to the finalizer): a
// log line says what one pass decided, and the row says what the attempt is
// waiting for.
//
// An attempt already at UNCERTAIN needs no transition to stay there — ADR-0002 §2
// has no self-edge, deliberately, because a machine that permits self-edges cannot
// tell "no change" from "change refused" — so there is nothing to apply and
// nothing to record beyond the log line.
func (f *Finalizer) recordDeferral(ctx context.Context, a *billingattempt.Attempt, token int64) {
	from := uncertainSources(a.State)
	if len(from) == 0 {
		f.log.Debug().Str("execution_id", a.ExecutionID.String()).
			Msg("no evidence yet and the AT-34 window is still open; the attempt stays UNCERTAIN")
		return
	}
	if _, err := f.attempts.Apply(ctx, billingattempt.Transition{
		ExecutionID:    a.ExecutionID,
		From:           from,
		To:             billingcontract.AttemptUncertain,
		HeldFenceToken: &token,
		LastError: "no settlement evidence yet and the AT-34 evidence window is still open; " +
			"deferring rather than absorbing a cost nobody has established",
	}); err != nil && !errors.Is(err, billingattempt.ErrStateConflict) {
		f.log.Debug().Err(err).Str("execution_id", a.ExecutionID.String()).
			Msg("could not record the settlement deferral")
	}
}

// windowExpired reports whether AT-34's evidence window has closed.
//
// A NIL window is treated as NOT expired, and the direction is deliberate: the
// window is written on the DISPATCHING edge, so a nil one on a post-dispatch row
// should not happen — and if it does, the absence of a deadline is not evidence
// that time has run out. Treating it as expired would release holds for live
// requests.
func (f *Finalizer) windowExpired(a *billingattempt.Attempt, now time.Time) bool {
	return a.EvidenceWindowUntil != nil && !now.Before(*a.EvidenceWindowUntil)
}

// uncertainSources are the states a deferral may re-assert UNCERTAIN from.
func uncertainSources(current billingcontract.AttemptState) []billingcontract.AttemptState {
	if current == billingcontract.AttemptUncertain {
		return nil
	}
	return []billingcontract.AttemptState{
		billingcontract.AttemptProviderAccepted,
		billingcontract.AttemptSettling,
	}
}

// usageRowFor builds the analytics row for a finalizer-driven settlement.
//
// IT CARRIES NO USER AGENT, NO CLIENT NAME AND NO CONVERSATION. Those are
// request-scoped facts and the request is long gone; inventing them would put
// fabricated analytics beside a real charge. What it does carry is what the money
// half needs — the token counts, and (stamped by the settler) the execution id
// and the customer charge — because AT-17 makes the usage row part of the
// settlement and a settlement with no usage row is a charge the customer cannot
// see.
//
// `Source` is not "proxy": a row written by the finalizer was not observed by a
// request handler, and an operator looking at an anomaly should be able to tell
// the two apart without joining to the attempt.
func usageRowFor(a *billingattempt.Attempt, obs Observed) UsageRow {
	return UsageRow{
		// THE ATTRIBUTION COMES FROM THE ATTEMPT, which is the only reason it is
		// stored there (see billingattempt.Attempt). token_usage.user_id, model and
		// provider are NOT NULL with no foreign key, so a row written without them
		// would not be a missing row but a WRONG one — user "0" with an empty model,
		// in a table whose three rollups are maintained by INSERT triggers and cannot
		// be recomputed.
		UserID:         a.UsageUserID,
		OrganizationID: a.UsageOrganizationID,
		Model:          a.UsageModel,
		Provider:       a.UsageProvider,

		Source:             "settlement_finalizer",
		PromptTokens:       obs.PromptTokens,
		CompletionTokens:   obs.CompletionTokens,
		CacheReadTokens:    obs.CacheReadTokens,
		CacheWriteTokens:   obs.CacheWriteTokens,
		CacheWrite1hTokens: obs.CacheWrite1hTokens,
		Cost:               decimal.Zero,
	}
}
