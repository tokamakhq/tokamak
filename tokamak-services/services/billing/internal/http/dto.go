package httpapi

import (
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Wire amounts are DECIMAL STRINGS, never JSON numbers.
//
// A JSON number is an IEEE-754 double in every mainstream parser, so
// `0.000000000123` survives the encoder and not the decoder. Strings make the
// value exact end to end and make a malformed amount a 422 at the boundary
// rather than a silently rounded charge — money.Parse accepts at most 12
// fraction digits and refuses anything it cannot represent exactly.

// authorizeRequest is POST /internal/v1/authorizations.
type authorizeRequest struct {
	ChargeEventID  string `json:"charge_event_id"`
	SubjectID      string `json:"billing_subject_id"`
	MaxAmount      string `json:"max_amount"`
	Currency       string `json:"currency"`
	PricingVersion string `json:"pricing_version"`
	// OperationEpoch is AZ-17's immutable creation instant — when core CREATED
	// the operation, not when it sent it and not a retry timestamp.
	OperationEpoch time.Time `json:"operation_epoch"`
	OpID           string    `json:"op_id"`
	// DeadlineAt is informational (AZ-23). Its expiry causes no state
	// transition; billing has no timer that releases a hold.
	DeadlineAt *time.Time `json:"deadline_at,omitempty"`
}

// resolveRequest is the resolution envelope of AZ §2 / AT-19c. Both resolutions
// carry the SAME fields: `release_reason` and `evidence_kind` are required on a
// RELEASE and EMPTY — not absent — on a CAPTURE (AZ-6b), and `customer_charge`
// is carried explicitly as "0" on a RELEASE rather than omitted (AZ-6c).
type resolveRequest struct {
	Resolution              string `json:"resolution"`
	ExecutionID             string `json:"execution_id"`
	ClientRequestID         string `json:"client_request_id"`
	Currency                string `json:"currency"`
	RatedActualKnown        bool   `json:"rated_actual_known"`
	RatedActual             string `json:"rated_actual"`
	CustomerCharge          string `json:"customer_charge"`
	AuthorizedAmount        string `json:"authorized_amount"`
	LossKind                string `json:"loss_kind"`
	LossAmount              string `json:"loss_amount"`
	LossEstimate            string `json:"loss_estimate"`
	ExposureBound           string `json:"exposure_bound"`
	ReleaseReason           string `json:"release_reason"`
	EvidenceKind            string `json:"evidence_kind"`
	PricingVersion          string `json:"pricing_version"`
	SettlementPolicyVersion string `json:"settlement_policy_version"`
	// FenceToken is the token the finalizer that produced this resolution holds
	// (AZ-22). Billing records the highest ever seen and refuses a lower one.
	FenceToken int64 `json:"fence_token"`
	// OperationEpoch and OccurredAt are both part of AT-19c's envelope and both
	// travel: the epoch drives the replay horizon, and `occurred_at` is the
	// sender's own timestamp. Neither is in the semantic core (AZ-20d), so
	// recording them cannot make a legitimate redelivery look divergent — but
	// re-deriving `occurred_at` at receipt time, which is what omitting it forced,
	// meant the stored envelope was not the one that was sent (AT-19a).
	OperationEpoch time.Time `json:"operation_epoch"`
	OccurredAt     time.Time `json:"occurred_at"`
	OpID           string    `json:"op_id"`
}

// cancelRequest is POST .../cancel.
type cancelRequest struct {
	CancelReason string `json:"cancel_reason"`
	// NonContactProof is core's assertion that the provider was never contacted
	// (AZ-10). Billing records it verbatim; it cannot verify it, which is
	// exactly why its absence is refused.
	NonContactProof string    `json:"non_contact_proof"`
	OperationEpoch  time.Time `json:"operation_epoch"`
	OpID            string    `json:"op_id"`
}

// strandRequest is POST .../strand.
type strandRequest struct {
	StrandReason   string    `json:"strand_reason"`
	OperationEpoch time.Time `json:"operation_epoch"`
	OpID           string    `json:"op_id"`
}

// lateEvidenceRequest is POST /internal/v1/charges/{chargeEventId}/late-evidence.
//
// It carries ONLY the assertion. AT-37f makes every baseline — `settled_rated`,
// `settled_charge`, `authorized_amount`, the cumulative booked loss and issued
// credit — billing-owned state loaded inside the applying transaction, because a
// caller that under-reports the prior booked loss gets the loss booked twice and
// one that over-reports it suppresses a real loss.
type lateEvidenceRequest struct {
	EvidenceID   string `json:"evidence_id"`
	ExecutionID  string `json:"execution_id"`
	RevisedRated string `json:"revised_rated"`
	// LossKind and LossAmount classify the CUMULATIVE loss the record asserts,
	// and are checked against the figure derived from owned state — a caller
	// cannot assert a classification the arithmetic does not support.
	LossKind   string `json:"loss_kind"`
	LossAmount string `json:"loss_amount"`
}

// obligationsDTO is AZ-29a's returned obligation set. It is DATA in the
// response, not a predicate the caller may consult, because a boolean nobody
// calls is a breaker that never trips.
type obligationsDTO struct {
	TripOverageBreaker  bool   `json:"trip_overage_breaker"`
	AlertPlatformLoss   bool   `json:"alert_platform_loss"`
	RecordRealizedLoss  string `json:"record_realized_loss"`
	ReduceBookedLoss    string `json:"reduce_booked_loss"`
	IssueCustomerCredit string `json:"issue_customer_credit"`
}

func obligationsToDTO(o billing.Obligations) obligationsDTO {
	return obligationsDTO{
		TripOverageBreaker:  o.TripOverageBreaker,
		AlertPlatformLoss:   o.AlertPlatformLoss,
		RecordRealizedLoss:  o.RecordRealizedLoss.String(),
		ReduceBookedLoss:    o.ReduceBookedLoss.String(),
		IssueCustomerCredit: o.IssueCustomerCredit.String(),
	}
}

type allocationDTO struct {
	GrantID string `json:"grant_id"`
	Ordinal int    `json:"ordinal"`
	Amount  string `json:"amount"`
}

// operationResponse is the truthful-state answer to every authorization
// operation.
//
// `state` is the ACTUAL stored state, which is not always the state the
// operation asked for: AZ-14 requires a money-equivalent terminal mismatch to
// answer 200 with the REAL state so the sender stops retrying. `decided_by`
// names the ADR-0001 §6a precedence step that answered, so an operator can see
// WHICH guard fired rather than inferring it from the code.
type operationResponse struct {
	ChargeEventID string `json:"charge_event_id"`
	State         string `json:"state"`
	Code          string `json:"code"`
	DecidedBy     string `json:"decided_by"`
	StoredResult  bool   `json:"stored_result"`
	Reserved      string `json:"reserved"`
	// Currency denominates `reserved` and `customer_charge`.
	//
	// It is present on EVERY grant, including a replayed one, because core fails
	// closed without it: an amount with no currency is not a money value, and a
	// hold denominated in something other than the attempt's currency does not
	// bound the request at all — every later comparison against it (the AT-20
	// settlement validation, the AT-28d cap) would be arithmetic between two
	// different units.
	//
	// ADR-0001 fixes each operation's REQUEST payload and the status/code it must
	// be answered with, but it does not enumerate the response body, so this field
	// is core's stated requirement rather than something the ADR already said.
	Currency       string           `json:"currency,omitempty"`
	CustomerCharge string           `json:"customer_charge"`
	Allocations    []allocationDTO  `json:"allocations"`
	Obligations    obligationsDTO   `json:"obligations"`
	Wallet         *creditsResponse `json:"wallet,omitempty"`
}

func operationToDTO(res billing.OperationResult, wallet *creditsResponse) operationResponse {
	allocs := make([]allocationDTO, 0, len(res.Allocations))
	for _, a := range res.Allocations {
		allocs = append(allocs, allocationDTO{GrantID: a.GrantID, Ordinal: a.Ordinal, Amount: a.Amount.String()})
	}
	return operationResponse{
		ChargeEventID:  res.ChargeEventID,
		State:          string(res.State),
		Code:           res.Code,
		DecidedBy:      res.DecidedBy,
		StoredResult:   res.StoredResult,
		Reserved:       res.Reserved.String(),
		Currency:       res.Currency,
		CustomerCharge: res.CustomerCharge.String(),
		Allocations:    allocs,
		Obligations:    obligationsToDTO(res.Obligations),
		Wallet:         wallet,
	}
}

// ── The core-facing subject-status shape ────────────────────────────────────
//
// GET /internal/v1/subjects/{billing_subject_id}/status answers all three
// pre-flight facts in ONE round trip, because plan §4.3 budgets core's admission
// pre-flight at exactly one billing RTT plus one core INSERT.
//
// Every amount is a DECIMAL STRING for the same reason every other amount on this
// service's wire is: a JSON number is a float64 in most decoders, and a float
// money value is a rounding error waiting for a large enough figure.

type subjectStatusResponse struct {
	BillingSubjectID string           `json:"billing_subject_id"`
	Activation       activationDTO    `json:"activation"`
	Status           *statusLeaseDTO  `json:"status,omitempty"`
	Credits          statusCreditsDTO `json:"credits"`
}

// activationDTO is the plan §4.8 activation entry.
type activationDTO struct {
	Mode  string `json:"mode"`
	Epoch int64  `json:"epoch"`
	// ValidUntil is AUTHORITY-ISSUED and is never omitted. Core refuses an entry
	// without one rather than defaulting it, because r4-1 makes the bound
	// something only the authority can know and a core-invented expiry is the
	// stale-SHADOW hazard with a plausible timestamp on it.
	ValidUntil time.Time `json:"valid_until"`
}

// statusLeaseDTO is the ADR-0001 §10 lease.
//
// It is a POINTER on the response and `omitempty`, because the lease is
// OPTIONAL: a subject this deployment may not honestly certify — a lifecycle
// state that refuses free traffic, a tombstoned wallet — gets activation and no
// lease, and core degrades to "free models are refused 503" rather than to a
// failed status read. An empty object would be worse than an absent one: core
// keys the lease's presence on a non-empty `lease_id`, so a zero-valued lease is
// an absent one with extra bytes.
type statusLeaseDTO struct {
	LeaseID string `json:"lease_id"`
	// BillingSubjectID is on the LEASE, not merely on the envelope around it.
	//
	// AZ-32 fixes the lease's shape as
	// `{lease_id, billing_subject_id, status, freeze_epoch, issued_at, not_after}`,
	// and the enclosing response's own `billing_subject_id` does not satisfy it:
	// a lease is a value core RETAINS and re-checks later (AZ-33), so it outlives
	// the envelope it arrived in. Once detached, a lease carrying no subject is one
	// whose binding rests on whatever map key the holder happened to file it under
	// — and a lease that certifies "OK" for the wrong subject is free inference
	// billed to nobody, which is exactly the cross-subject confusion BS-3 and AZ-21
	// exist to make unrepresentable.
	//
	// The derived `lease_id` is not a substitute. It commits to the subject
	// (leaseIDFor hashes it in), but a hash is not a readable binding: a holder
	// cannot check it without recomputing every input, and nothing downstream does.
	BillingSubjectID string `json:"billing_subject_id"`
	Status           string `json:"status"`
	// FreezeEpoch is AZ-34's monotone counter. It is bumped on every freeze,
	// unfreeze and debt-crossing transition, which is what invalidates every
	// outstanding lease with a lower epoch WITHOUT billing having to reach the
	// replicas holding them.
	FreezeEpoch int64     `json:"freeze_epoch"`
	IssuedAt    time.Time `json:"issued_at"`
	NotAfter    time.Time `json:"not_after"`
}

// statusCreditsDTO is the balance projection. No admission decision is taken
// from it on either side — the authoritative answer to "can this be afforded" is
// the Authorize call — but it is what lets the refusal for a free model under
// debt be the 402 the plan §4.7 debt row requires rather than an opaque 503.
type statusCreditsDTO struct {
	LedgerBalance   string `json:"ledger_balance"`
	Available       string `json:"available"`
	Reserved        string `json:"reserved"`
	OutstandingDebt string `json:"outstanding_debt"`
}

func subjectStatusToDTO(a billing.SubjectStatusAnswer) subjectStatusResponse {
	out := subjectStatusResponse{
		BillingSubjectID: a.BillingSubjectID,
		Activation: activationDTO{
			Mode:       string(a.Activation.Mode),
			Epoch:      a.Activation.Epoch,
			ValidUntil: a.Activation.ValidUntil.UTC(),
		},
		Credits: statusCreditsDTO{
			LedgerBalance:   a.LedgerBalance.String(),
			Available:       a.Available.String(),
			Reserved:        a.Reserved.String(),
			OutstandingDebt: a.OutstandingDebt.String(),
		},
	}
	if a.Lease != nil {
		out.Status = &statusLeaseDTO{
			LeaseID: a.Lease.LeaseID,
			// From the LEASE, not from `a.BillingSubjectID`. They are equal today, and
			// reading the envelope's copy would be the one way to make them stop being
			// equal without anything failing: the field would then describe the request
			// rather than the lease, which is the opposite of what a holder needs.
			BillingSubjectID: a.Lease.BillingSubjectID,
			Status:           string(a.Lease.Status),
			FreezeEpoch:      a.Lease.FreezeEpoch,
			IssuedAt:         a.LeaseIssuedAt.UTC(),
			NotAfter:         a.LeaseNotAfter.UTC(),
		}
	}
	return out
}

// creditsResponse is the plan §4.6 / §5 row B2 credits shape, byte-for-byte the
// field list the parity surface promises.
//
// `available` is COMPUTED on read (LG-4) and has no column: a stored
// `available` is two writers on one number, which is the classic drift bug, and
// admission must never decide on a cached one.
type creditsResponse struct {
	LedgerBalance        string    `json:"ledger_balance"`
	Available            string    `json:"available"`
	Reserved             string    `json:"reserved"`
	OutstandingDebt      string    `json:"outstanding_debt"`
	PurchasedPrincipal   string    `json:"purchased_principal"`
	LifetimeSettledSpend string    `json:"lifetime_settled_spend"`
	Version              int64     `json:"version"`
	AsOf                 time.Time `json:"as_of"`
	// ActivationState and Frozen are not in the parity list but are the two
	// facts a caller needs to interpret a zero available balance: "you have no
	// credit" and "your wallet is frozen" are different answers.
	ActivationState string `json:"activation_state"`
	Frozen          bool   `json:"frozen"`
	// FrozenAt and FrozenReason are B4a's addition, and they are the difference
	// between a UI that can explain a freeze and one that can only display it.
	// Plan §4.7 requires a frozen wallet's balance to stay VISIBLE with deposits
	// still allowed, which only makes sense if the customer can be told why the
	// rest is refused.
	FrozenAt     *time.Time `json:"frozen_at,omitempty"`
	FrozenReason string     `json:"frozen_reason,omitempty"`

	// Currency names the unit every amount above is denominated in.
	//
	// It was absent, and its absence was a stack note: the figures are all in
	// the deployment's single configured currency IMPLICITLY, so a client had to
	// take the unit from its own build-time configuration. A deployment that
	// sells in something other than what the UI was built with then rendered the
	// right digits under the wrong symbol — which is not a rendering bug, it is a
	// statement about money that is false.
	Currency string `json:"currency"`

	// Purchase is the ACTIVE fee schedule's bounds, so a client can validate an
	// amount and quote a fee against the same row the service will price the
	// purchase with. It is omitted — rather than defaulted — when no schedule
	// covers this currency: a balance is readable on a deployment that cannot
	// sell anything, and inventing bounds would be the silent fallback plan §5
	// forbids everywhere else.
	Purchase *purchaseBoundsResponse `json:"purchase,omitempty"`
}

// purchaseBoundsResponse is the fee schedule as a client needs it: what may be
// bought, and what it will cost on top.
//
// The amounts are decimal strings in MAJOR units, like every other amount on
// this surface, and the minor-unit integers travel beside them because a client
// building a purchase request needs the cent-aligned figure the service will
// quote against.
//
// THE RATE IS PUBLISHED AS THE RATIONAL IT IS, not as a decimal. 5.5% is held as
// 55000/1000000 precisely because neither a float nor basis points can carry
// every rate finance might ratify (billing.FeeSchedule explains which loses
// what), and rendering it into a decimal on the way out would put the lossiness
// back in at the last step. A client that wants "5.5%" computes
// `numerator * 100 / denominator`; a client that wants to PREDICT the fee has
// the rounding mode too, so it can reproduce
// `max(round(C * num/den, mode), min_fee)` exactly rather than approximately.
type purchaseBoundsResponse struct {
	FeeScheduleID      string `json:"fee_schedule_id"`
	FeeScheduleVersion int    `json:"fee_schedule_version"`
	Currency           string `json:"currency"`
	MinAmount          string `json:"min_amount"`
	MaxAmount          string `json:"max_amount"`
	MinAmountMinor     int64  `json:"min_amount_minor"`
	MaxAmountMinor     int64  `json:"max_amount_minor"`
	MinorUnitScale     int    `json:"minor_unit_scale"`
	FeeRateNumerator   int64  `json:"fee_rate_numerator"`
	FeeRateDenominator int64  `json:"fee_rate_denominator"`
	RoundingMode       string `json:"rounding_mode"`
	MinFee             string `json:"min_fee"`
	MinFeeMinor        int64  `json:"min_fee_minor"`
	CollectsTax        bool   `json:"collects_tax"`
}

// feeScheduleToBounds renders the schedule, or refuses. A bound that cannot be
// converted out of minor units is a corrupt schedule row, and publishing a
// partial one would let a client validate an amount against a number the service
// will not honour.
func feeScheduleToBounds(fs billing.FeeSchedule) (*purchaseBoundsResponse, error) {
	minAmount, err := money.FromMinor(fs.MinPrincipalMinor, fs.MinorUnitScale)
	if err != nil {
		return nil, billing.ErrInternal("render fee schedule min", err)
	}
	maxAmount, err := money.FromMinor(fs.MaxPrincipalMinor, fs.MinorUnitScale)
	if err != nil {
		return nil, billing.ErrInternal("render fee schedule max", err)
	}
	minFee, err := money.FromMinor(fs.MinFeeMinor, fs.MinorUnitScale)
	if err != nil {
		return nil, billing.ErrInternal("render fee schedule min fee", err)
	}
	return &purchaseBoundsResponse{
		FeeScheduleID:      fs.ID,
		FeeScheduleVersion: fs.Version,
		Currency:           fs.Currency,
		MinAmount:          minAmount.String(),
		MaxAmount:          maxAmount.String(),
		MinAmountMinor:     fs.MinPrincipalMinor,
		MaxAmountMinor:     fs.MaxPrincipalMinor,
		MinorUnitScale:     fs.MinorUnitScale,
		FeeRateNumerator:   fs.RateNumerator,
		FeeRateDenominator: fs.RateDenominator,
		RoundingMode:       string(fs.RoundingMode),
		MinFee:             minFee.String(),
		MinFeeMinor:        fs.MinFeeMinor,
		CollectsTax:        fs.CollectsTax,
	}, nil
}

func walletToCredits(w billing.Wallet, asOf time.Time) (*creditsResponse, error) {
	reserved, err := w.Reserved()
	if err != nil {
		return nil, billing.ErrInternal("compute reserved", err)
	}
	available, err := w.Available()
	if err != nil {
		return nil, billing.ErrInternal("compute available", err)
	}
	return &creditsResponse{
		LedgerBalance:   w.LedgerBalance.String(),
		Available:       available.String(),
		Reserved:        reserved.String(),
		OutstandingDebt: w.OutstandingDebt.String(),
		// Rendered verbatim: these two are already the exact decimal strings
		// Postgres produced for their numeric(24,12) columns, and they are
		// unbounded accumulators that never enter the int64 money type.
		PurchasedPrincipal:   orZeroDecimal(w.PurchasedPrincipal),
		LifetimeSettledSpend: orZeroDecimal(w.LifetimeSettledSpend),
		Version:              w.Version,
		AsOf:                 asOf,
		ActivationState:      string(w.ActivationState),
		Frozen:               w.Frozen(),
		FrozenAt:             w.FrozenAt,
		FrozenReason:         w.FrozenReason,
	}, nil
}

// orZeroDecimal renders an unset accumulator in the same canonical form the
// database would have produced, so a wallet that has never purchased anything
// and one that has are shaped identically on the wire.
func orZeroDecimal(s string) string {
	if s == "" {
		return money.Zero.String()
	}
	return s
}

// parseAmount is the one place a wire amount becomes money. A malformed or
// over-precise amount is a 422 naming the field, never a rounded value.
func parseAmount(field, raw string) (money.Amount, error) {
	if raw == "" {
		// Empty is NOT zero. AZ-20a treats an absent core field as divergent,
		// and AZ-6c requires customer_charge to be carried explicitly even when
		// it is zero — so an omitted amount is a malformed message, not a
		// default.
		return 0, billing.ErrInvalidRequest(field + " must be present as a decimal string (an absent amount is not zero)")
	}
	v, err := money.Parse(raw)
	if err != nil {
		return 0, billing.ErrInvalidRequest(field + ": " + err.Error())
	}
	return v, nil
}

// toResolution builds the typed resolution from the wire request.
//
// It parses every field into ONE value (AZ-20e): both the semantic core and the
// money record are projections of it, so the comparison and the validation can
// never see contradictory inputs — a field map saying the charge is 0.40 beside
// a money struct saying 3.00 would pass both checks on its own view.
func (r resolveRequest) toResolution(now time.Time) (billing.Resolution, error) {
	kind := billingcontract.SettlementResolution(r.Resolution)
	if kind != billingcontract.ResolutionCapture && kind != billingcontract.ResolutionRelease {
		// AZ-20f: a payload that disagrees with its operation is NONCANONICAL,
		// not divergent — it is not a valid intent at all, so answering it with
		// a comparison verdict would name the wrong fault.
		return billing.Resolution{}, &billing.ProtocolError{
			Code: billingcontract.CodeNoncanonicalPayload, Status: 422,
			Message: "resolution must be CAPTURE or RELEASE",
			Rule:    "AZ-20f", Alert: billingcontract.AlertPage, NoStore: true,
		}
	}
	res := billing.Resolution{
		Kind:                    kind,
		ExecutionID:             r.ExecutionID,
		ClientRequestID:         r.ClientRequestID,
		Currency:                r.Currency,
		PricingVersion:          r.PricingVersion,
		SettlementPolicyVersion: r.SettlementPolicyVersion,
		ReleaseReason:           r.ReleaseReason,
		EvidenceKind:            billingcontract.EvidenceKind(r.EvidenceKind),
		RatedActualKnown:        r.RatedActualKnown,
		LossKind:                billingcontract.LossKind(r.LossKind),
		FenceToken:              r.FenceToken,
		OccurredAt:              r.OccurredAt,
		ResolvedAt:              now,
	}
	for _, f := range []struct {
		dst  *money.Amount
		name string
		raw  string
	}{
		{&res.RatedActual, "rated_actual", r.RatedActual},
		{&res.CustomerCharge, "customer_charge", r.CustomerCharge},
		{&res.AuthorizedAmount, "authorized_amount", r.AuthorizedAmount},
		{&res.LossAmount, "loss_amount", r.LossAmount},
		{&res.LossEstimate, "loss_estimate", r.LossEstimate},
		{&res.ExposureBound, "exposure_bound", r.ExposureBound},
	} {
		v, err := parseAmount(f.name, f.raw)
		if err != nil {
			return billing.Resolution{}, err
		}
		*f.dst = v
	}
	return res, nil
}
