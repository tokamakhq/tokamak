package httpapi

import (
	"context"
	"github.com/rs/zerolog/log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// API is the HTTP adapter over billing.Store. Per AGENTS.md R1 it converts
// DTOs, validates input (R3) and calls the domain — it holds no business logic
// of its own.
type API struct {
	Store billing.Store
	// Now is injected so the replay-horizon and epoch guards are testable
	// without sleeping.
	Now func() time.Time
	// SubjectResolver maps an inbound gateway identity onto a billing subject.
	SubjectResolver *SubjectResolver
	// StatusPolicy carries the two authority-issued bounds the status route
	// publishes. It is validated at boot, so a handler never has to decide what
	// to do with an unusable one.
	StatusPolicy billing.StatusPolicy
	// Lifecycle consumes the org-lifecycle facts core POSTs (BS-16). Nil means
	// the ingest route answers 503 rather than pretending to have applied one.
	Lifecycle LifecycleIngest
	// Currency is the one currency this deployment sells credit in
	// (TOKAMAK_BILLING_CURRENCY). Every amount on the credits surface is
	// denominated in it, and until D2 that was true only implicitly.
	Currency string
	// FeeSchedules resolves the ACTIVE schedule so the credits surface can
	// publish the bounds a purchase will be validated and priced against.
	//
	// It is a separate, one-method port rather than the whole DepositStore
	// because the credits surface is not the deposit surface: a deployment with
	// no Stripe credential mounts no deposit routes but still answers balances,
	// and the fee schedule is a database row rather than a provider capability.
	// Nil means "this build cannot answer it", and the response omits the bounds
	// rather than inventing them.
	FeeSchedules FeeScheduleSource
	// SubjectKinds answers whether the caller is a personal account, for the fee
	// tier (P2). Nil prices against `any`.
	SubjectKinds billing.SubjectKindReader
}

// FeeScheduleSource is the credits surface's view of the fee-schedule table.
// The tier flag (P2) makes the published bounds the ones THIS caller will be
// priced against, rather than the `any` fallback's.
type FeeScheduleSource interface {
	ActiveFeeSchedule(ctx context.Context, currency string, at time.Time, isPersonal bool) (billing.FeeSchedule, error)
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
}

// PostAuthorization is POST /internal/v1/authorizations.
//
// Idempotent on charge_event_id, refuses over a tombstone, and applies the
// guard precedence of ADR-0001 §6a exactly — the whole precedence is evaluated
// inside the store's single transaction, so the answer a caller sees and the
// state billing committed cannot disagree.
//
// A protocol refusal is a 4xx/410 with its own code, and it is NOT an error in
// the transport sense: the transaction still committed (a refused fenced
// operation must durably advance the highest-seen fence, AZ-22d), so the handler
// writes the refusal from the same result the store returned rather than from a
// separate error path.
func (a *API) PostAuthorization(c *gin.Context) {
	var req authorizeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	if req.ChargeEventID == "" {
		writeError(c, billing.ErrInvalidRequest("charge_event_id is required; billing never mints it (AZ-6)"))
		return
	}
	if req.Currency == "" || req.PricingVersion == "" {
		writeError(c, billing.ErrInvalidRequest("currency and pricing_version are part of the authorization's semantic core and are required"))
		return
	}
	if req.OperationEpoch.IsZero() {
		// AZ-17: the epoch is what the replay horizon is evaluated against. A
		// zero value would read as 1970 and 410 every request, so refusing it as
		// malformed is the honest answer.
		writeError(c, billing.ErrInvalidRequest("operation_epoch is required (AZ-17)"))
		return
	}
	maxAmount, err := parseAmount("max_amount", req.MaxAmount)
	if err != nil {
		writeError(c, err)
		return
	}

	res, err := a.Store.Authorize(c.Request.Context(), billing.AuthorizeCommand{
		ChargeEventID:  req.ChargeEventID,
		SubjectID:      req.SubjectID,
		MaxAmount:      maxAmount,
		Currency:       req.Currency,
		PricingVersion: req.PricingVersion,
		OperationEpoch: req.OperationEpoch.UTC(),
		OpID:           req.OpID,
		DeadlineAt:     req.DeadlineAt,
		Now:            a.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	a.writeOperation(c, res)
}

// PostResolve is POST /internal/v1/authorizations/{chargeEventId}/resolve.
//
// It takes the shared CAPTURE/RELEASE envelope (AT-19c) and validates the money
// equations including the RatedActualKnown coherence rules (AT-28l) — a KNOWN
// zero rated cost and NO rated figure are different facts that both leave
// `rated_actual` at zero, and conflating them let a known-zero result be dressed
// as a positive ESTIMATED loss.
func (a *API) PostResolve(c *gin.Context) {
	chargeEventID := c.Param("chargeEventId")
	if chargeEventID == "" {
		writeError(c, billing.ErrInvalidRequest("charge_event_id path parameter is required"))
		return
	}
	var req resolveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	if req.OperationEpoch.IsZero() {
		writeError(c, billing.ErrInvalidRequest("operation_epoch is required (AZ-17)"))
		return
	}
	if req.OccurredAt.IsZero() {
		// AT-19c lists it in the envelope and AT-19a makes the envelope
		// immutable, so billing cannot supply it: a receipt-time substitute
		// would mean the stored resolution is not the one that was sent.
		writeError(c, billing.ErrInvalidRequest("occurred_at is required on a resolution (AT-19c)"))
		return
	}
	now := a.now()
	resolution, err := req.toResolution(now)
	if err != nil {
		writeError(c, err)
		return
	}
	res, err := a.Store.Resolve(c.Request.Context(), billing.ResolveCommand{
		ChargeEventID:  chargeEventID,
		Resolution:     resolution,
		OperationEpoch: req.OperationEpoch.UTC(),
		OpID:           req.OpID,
		Now:            now,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	a.writeOperation(c, res)
}

// PostCancel is POST /internal/v1/authorizations/{chargeEventId}/cancel.
//
// AZ-7: a cancel with no existing row creates a terminal CANCELLED TOMBSTONE
// and answers 200 — never 404. That is what makes cancel a complete
// compensation for "I sent an Authorize and never learned its outcome": the
// tombstone is what a reordered Authorize then hits (AZ-8).
func (a *API) PostCancel(c *gin.Context) {
	chargeEventID := c.Param("chargeEventId")
	if chargeEventID == "" {
		writeError(c, billing.ErrInvalidRequest("charge_event_id path parameter is required"))
		return
	}
	var req cancelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	if req.OperationEpoch.IsZero() {
		writeError(c, billing.ErrInvalidRequest("operation_epoch is required (AZ-17)"))
		return
	}
	// R3, and AZ-10. Billing records core's non-contact assertion verbatim and
	// cannot verify it, which is exactly why its ABSENCE has to be refused at the
	// boundary: an unattributed cancel is a free request nobody can account for.
	// The store checks it again — a validation that exists only at the transport
	// layer is one an internal caller can bypass.
	if strings.TrimSpace(req.CancelReason) == "" {
		writeError(c, billing.ErrInvalidRequest("cancel_reason is required"))
		return
	}
	if strings.TrimSpace(req.NonContactProof) == "" {
		writeError(c, &billing.ProtocolError{
			Code: billing.CodeInvalidRequest, Status: http.StatusUnprocessableEntity,
			Message: "non_contact_proof is required on a cancel (AZ-10)",
			Rule:    "AZ-10", Alert: billingcontract.AlertWarn, NoStore: true,
		})
		return
	}
	res, err := a.Store.Cancel(c.Request.Context(), billing.CancelCommand{
		ChargeEventID:   chargeEventID,
		CancelReason:    req.CancelReason,
		NonContactProof: req.NonContactProof,
		OperationEpoch:  req.OperationEpoch.UTC(),
		OpID:            req.OpID,
		Now:             a.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	a.writeOperation(c, res)
}

// PostStrand is POST /internal/v1/authorizations/{chargeEventId}/strand.
//
// STRANDED is not terminal (AZ-1) and the hold deliberately STAYS. It is the
// enforcement point for "deadline expiry is operational, never financial": a
// stranded hold resolves only to CAPTURE or to an audited, evidence-backed
// RELEASE, and AZ-9 refuses a Cancel over it.
func (a *API) PostStrand(c *gin.Context) {
	chargeEventID := c.Param("chargeEventId")
	if chargeEventID == "" {
		writeError(c, billing.ErrInvalidRequest("charge_event_id path parameter is required"))
		return
	}
	var req strandRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	if req.OperationEpoch.IsZero() {
		writeError(c, billing.ErrInvalidRequest("operation_epoch is required (AZ-17)"))
		return
	}
	res, err := a.Store.Strand(c.Request.Context(), billing.StrandCommand{
		ChargeEventID:  chargeEventID,
		StrandReason:   req.StrandReason,
		OperationEpoch: req.OperationEpoch.UTC(),
		OpID:           req.OpID,
		Now:            a.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	a.writeOperation(c, res)
}

// writeOperation renders a truthful-state answer, refusal or not.
func (a *API) writeOperation(c *gin.Context, res billing.OperationResult) {
	logProblem(res.Code, res.Problem)
	logAlert(res.Alert, res.Code, res.Problem, "authorization operation "+res.Code)
	if res.NoStore {
		c.Header("Cache-Control", "no-store")
	}
	if res.HTTPStatus >= 400 {
		// A refusal still reports the ACTUAL state, so the caller can see what
		// billing holds without a second round trip. AZ-6b guarantees the state
		// is unchanged by the refusal itself.
		rule, detail := splitRule(res.Problem)
		c.AbortWithStatusJSON(res.HTTPStatus, gin.H{
			"error": errorBody{Code: res.Code, Message: detail, Rule: rule},
			"state": string(res.State),
			// The obligations survive a refusal on purpose (AZ-29a / AT-28f): a
			// capped capture that fails validation still owes its breaker trip,
			// because the mispricing is real whether or not the record was
			// well-formed.
			"obligations": obligationsToDTO(res.Obligations),
		})
		return
	}
	var wallet *creditsResponse
	if res.Wallet.OrgPublicID != "" {
		w, err := walletToCredits(res.Wallet, a.now())
		if err != nil {
			writeError(c, err)
			return
		}
		wallet = w
	}
	c.JSON(res.HTTPStatus, operationToDTO(res, wallet))
}

// PostLateEvidence is POST /internal/v1/charges/{chargeEventId}/late-evidence.
//
// Option B of ADR-0002 §8: the correction is derived and committed under one
// read, keyed on the PAIR (charge_event_id, evidence_id), with the totals
// RE-DERIVED rather than trusted and the customer credit discharged as an LG-18
// downward correction in the same transaction.
func (a *API) PostLateEvidence(c *gin.Context) {
	chargeEventID := c.Param("chargeEventId")
	if chargeEventID == "" {
		writeError(c, billing.ErrInvalidRequest("charge_event_id path parameter is required"))
		return
	}
	var req lateEvidenceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	revised, err := parseAmount("revised_rated", req.RevisedRated)
	if err != nil {
		writeError(c, err)
		return
	}
	lossAmount, err := parseAmount("loss_amount", req.LossAmount)
	if err != nil {
		writeError(c, err)
		return
	}

	out, err := a.Store.ApplyLateEvidence(c.Request.Context(), billing.LateEvidenceCommand{
		Evidence: billing.LateEvidence{
			EvidenceID:    req.EvidenceID,
			ExecutionID:   req.ExecutionID,
			ChargeEventID: chargeEventID,
			RevisedRated:  revised,
			LossKind:      billingcontract.LossKind(req.LossKind),
			LossAmount:    lossAmount,
		},
		Now: a.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}

	logProblem(out.Outcome.Code, out.Outcome.Problem)
	logAlert(out.Outcome.Alert, out.Outcome.Code, "AT-37", out.Outcome.Problem)
	if out.Outcome.HTTPStatus >= 400 {
		c.AbortWithStatusJSON(out.Outcome.HTTPStatus, errorEnvelope{Error: errorBody{
			Code: out.Outcome.Code, Message: out.Outcome.Problem, Rule: "AT-37",
		}})
		return
	}
	var wallet *creditsResponse
	if out.Wallet.OrgPublicID != "" {
		w, werr := walletToCredits(out.Wallet, a.now())
		if werr != nil {
			writeError(c, werr)
			return
		}
		wallet = w
	}
	c.JSON(out.Outcome.HTTPStatus, gin.H{
		"charge_event_id": chargeEventID,
		"evidence_id":     req.EvidenceID,
		"code":            out.Outcome.Code,
		"stored_result":   out.Outcome.Stored,
		// AT-37h's four derived quantities, all four returned, because a
		// consumer that sees only the obligations cannot tell a delta from a
		// total.
		"cumulative_credit":     out.Result.CumulativeCredit.String(),
		"effective_net_payment": out.Result.EffectiveNetPayment.String(),
		"cumulative_loss":       out.Result.CumulativeLoss.String(),
		"revised_rated":         out.Result.RevisedRated.String(),
		"obligations":           obligationsToDTO(out.Result.Obligations),
		"credit_effect_id":      out.CreditEffectID,
		"wallet":                wallet,
	})
}

// GetCredits is GET /v1/billing/credits — the gateway-facing parity surface.
//
// It answers the plan §4.6 field list, with `available` COMPUTED (LG-4) rather
// than read from a column. The wallet is resolved from the delegation JWT's
// identity, never from a caller-supplied org: PB-5 rejects request-time org
// selection outright, because a caller-selectable payer is spoofable and is not
// a security boundary.
func (a *API) GetCredits(c *gin.Context) {
	subjectID, err := a.SubjectResolver.Resolve(c)
	if err != nil {
		writeError(c, err)
		return
	}
	wallet, err := a.Store.ReadWallet(c.Request.Context(), subjectID)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe.Code != billing.CodeWalletNotFound {
			writeError(c, err)
			return
		}
		// A subject with no wallet is not an error to the customer: an org that
		// has never been enrolled holds nothing. Provisioning it here (rather
		// than answering 404) is what makes the endpoint safe to call from a UI
		// before the first deposit, and ProvisionWallet is concurrency-safe
		// under the org_public_id UNIQUE constraint.
		provisioned, _, perr := a.Store.ProvisionWallet(c.Request.Context(), subjectID)
		if perr != nil {
			writeError(c, perr)
			return
		}
		wallet = provisioned
	}
	body, err := walletToCredits(wallet, a.now())
	if err != nil {
		writeError(c, err)
		return
	}
	body.Currency = a.Currency
	// THE BOUNDS ARE BEST-EFFORT AND THE BALANCE IS NOT.
	//
	// A missing or unreadable fee schedule means this deployment cannot sell
	// credit right now. It does not mean the customer cannot see what they hold,
	// and failing the balance read on it would turn a purchasing outage into a
	// billing-page outage — including for the org that is trying to find out why
	// its requests are being refused. The bounds are omitted and the client falls
	// back to refusing to quote, which is the correct client behaviour anyway.
	if a.FeeSchedules != nil && a.Currency != "" {
		personal := false
		if a.SubjectKinds != nil {
			if p, kerr := a.SubjectKinds.SubjectIsPersonal(c.Request.Context(), subjectID); kerr == nil {
				personal = p
			}
		}
		if fs, ferr := a.FeeSchedules.ActiveFeeSchedule(
			c.Request.Context(), a.Currency, a.now(), personal); ferr == nil {
			bounds, berr := feeScheduleToBounds(fs)
			if berr != nil {
				log.Error().Err(berr).Str("fee_schedule_id", fs.ID).
					Msg("active fee schedule cannot be rendered; credits omits its bounds")
			} else {
				body.Purchase = bounds
			}
		} else if pe := billing.AsProtocolError(ferr); pe.Code != billing.CodeNoFeeSchedule {
			log.Error().Err(ferr).Str("currency", a.Currency).
				Msg("reading the active fee schedule failed; credits omits its bounds")
		}
	}
	c.JSON(http.StatusOK, body)
}

// GetSubjectStatus is GET /internal/v1/subjects/{billingSubjectId}/status.
//
// It is the CORE-facing pre-flight read, and it answers three facts in one round
// trip because plan §4.3 budgets core's admission pre-flight at exactly one
// billing RTT: the plan §4.8 activation entry with its authority-issued
// `valid_until` and epoch, the ADR-0001 §10 status lease that lets a free model
// be admitted as FREE_STATUS_APPROVED instead of refused 503 (AT-5), and the
// balance projection that turns a free-model refusal under debt into the 402 the
// plan §4.7 debt row requires.
//
// It is a READ. It provisions nothing: an unprovisioned subject is 503, not a
// wallet created as a side effect of somebody asking about it — provisioning on
// read would turn a misrouted request into a payer.
//
// EVERY refusal is a 4xx/5xx with the shared envelope, and core reads all of
// them as "billing unavailable", including a 404. That is deliberate on both
// sides: enrolment is the ACTIVATION STATE, and a response core could not read
// tells it nothing about that state, so "no wallet, therefore not enrolled,
// therefore proceed unbilled" is exactly the reasoning that un-bills an enforced
// org during a routing mistake.
func (a *API) GetSubjectStatus(c *gin.Context) {
	subjectID := c.Param("billingSubjectId")
	// R3, and BS-2. Validated here as well as in the store, because a validation
	// that exists only in one layer is one the other layer's next caller skips.
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		writeError(c, billing.ErrInvalidRequest(
			"the billing subject in the path is malformed: "+err.Error()))
		return
	}
	// THE ANCHOR IS SAMPLED BEFORE THE READ, and it is passed at FULL precision.
	//
	// BEFORE, because the lease certifies the state the snapshot shows, so its
	// `issued_at` must not postdate that snapshot. Sampling after would let this
	// sequence happen — read OK at freeze epoch 4, a reversal commits IN_DEBT at
	// epoch 5, and only then is an OK lease stamped with an `issued_at` LATER than
	// the debt crossing. A replica that has not yet observed epoch 5 has no way to
	// tell that the lease describes a state which had already changed, and it
	// serves free traffic that owed a 402. Anchoring first makes the lease honestly
	// retrospective: it says "as of this instant", and the instant precedes the
	// read.
	//
	// UNTRUNCATED, because the projection needs both resolutions of "now" and only
	// it knows which is which: the raw instant orders a scheduled cutover against
	// the raw `activation_effective_at` column, and a truncated copy of it is what
	// every published timestamp derives from. Truncating here would hand it one
	// value for two questions, which is how a cutover 300ms away came to look
	// already past.
	sampledAt := a.now().UTC()

	snap, err := a.Store.ReadSubjectStatus(c.Request.Context(), subjectID)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe.Code == billing.CodeWalletNotFound {
			// 503, never 404-as-"not enrolled". Authorize already answers 503 for an
			// unprovisioned subject for the same reason, and answering the two
			// differently would let a status read be more permissive than the
			// authorization it precedes.
			writeError(c, billing.ErrUnavailable(
				"no wallet is provisioned for billing subject "+subjectID+" yet, so its "+
					"activation state is not established"))
			return
		}
		writeError(c, err)
		return
	}
	answer, err := billing.ProjectSubjectStatus(subjectID, snap, a.StatusPolicy, sampledAt)
	if err != nil {
		writeError(c, err)
		return
	}
	// A WITHHELD LEASE SAYS WHY, here, because nowhere else can.
	//
	// The projection declines a lease only when the lease it just built fails the
	// AZ-35 bound it is checked against — a self-check on this service's own
	// arithmetic. Every other symptom of that shows up on the CORE side, as
	// free-model traffic refused 503 with nothing on this side explaining it.
	if answer.LeaseDeclined != "" {
		log.Warn().
			Str("billing_subject_id", subjectID).
			Str("problem", answer.LeaseDeclined).
			Msg("no status lease issued: the lease this service built fails its own AZ-35 " +
				"bound, so core will refuse free admission for this subject")
	}
	// no-store on every answer. The response carries an authority-issued expiry
	// and a lease bound to an instant, so a cached copy served after either has
	// passed is precisely the stale entry the two-phase activation design exists
	// to make impossible.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, subjectStatusToDTO(answer))
}

// GetAuthorization is GET /internal/v1/authorizations/{chargeEventId}, the
// read-only truthful-state view reconciliation and an operator queue need. A
// STRANDED row is the one an operator has to act on, and AZ-1 forbids any sweep
// from treating it as terminal, so it has to be visible.
func (a *API) GetAuthorization(c *gin.Context) {
	chargeEventID := c.Param("chargeEventId")
	auth, err := a.Store.ReadAuthorization(c.Request.Context(), chargeEventID)
	if err != nil {
		writeError(c, err)
		return
	}
	if auth == nil {
		writeError(c, &billing.ProtocolError{
			Code: billingcontract.CodeUnknownAuthorization, Status: http.StatusNotFound,
			Message: "no authorization exists for this charge_event_id",
			Rule:    "AZ-16",
		})
		return
	}
	held, err := auth.HoldTotal()
	if err != nil {
		writeError(c, billing.ErrInternal("sum hold", err))
		return
	}
	body := gin.H{
		"charge_event_id":    auth.ChargeEventID,
		"billing_subject_id": auth.OrgPublicID,
		"state":              string(auth.State),
		"is_tombstone":       auth.IsTombstone,
		"max_amount":         auth.MaxAmount.String(),
		"currency":           auth.Currency,
		"pricing_version":    auth.PricingVersion,
		"operation_epoch":    auth.OperationEpoch,
		"highest_fence_seen": auth.HighestFenceSeen,
		"held":               held.String(),
		"obligations":        obligationsToDTO(auth.Obligations),
	}
	if auth.StoredResolution != nil {
		r := auth.StoredResolution
		body["resolution"] = gin.H{
			"resolution":                string(r.Kind),
			"execution_id":              r.ExecutionID,
			"client_request_id":         r.ClientRequestID,
			"rated_actual_known":        r.RatedActualKnown,
			"rated_actual":              r.RatedActual.String(),
			"customer_charge":           r.CustomerCharge.String(),
			"authorized_amount":         r.AuthorizedAmount.String(),
			"loss_kind":                 string(r.LossKind),
			"loss_amount":               r.LossAmount.String(),
			"loss_estimate":             r.LossEstimate.String(),
			"exposure_bound":            r.ExposureBound.String(),
			"release_reason":            r.ReleaseReason,
			"evidence_kind":             string(r.EvidenceKind),
			"settlement_policy_version": r.SettlementPolicyVersion,
			"fence_token":               r.FenceToken,
			"resolved_at":               r.ResolvedAt,
		}
	}
	c.JSON(http.StatusOK, body)
}
