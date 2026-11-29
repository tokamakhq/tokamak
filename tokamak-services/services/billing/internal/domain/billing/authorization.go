package billing

import (
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Authorization is the durable credit authorization. `charge_event_id` is its
// primary key and is minted by CORE, once, in the attempt's opening transaction
// (AZ-6) — billing never mints it, so a lost Authorize response always leaves
// core holding the key it needs to compensate.
type Authorization struct {
	ChargeEventID string
	WalletID      string
	OrgPublicID   string
	State         billingcontract.AuthorizationState
	IsTombstone   bool

	MaxAmount      money.Amount
	Currency       string
	PricingVersion string

	// ExecutionID and ClientRequestID are the attribution fields of the stored
	// resolution, kept on the row as well because AT-35 makes execution_id the
	// uniqueness key for a settlement resolution and EX-3 makes it the join
	// between the metering half and the money half. Empty until resolved.
	ExecutionID     string
	ClientRequestID string

	// OperationEpoch is the instant core CREATED the operation (AZ-17), not the
	// instant it was sent and not a retry timestamp.
	OperationEpoch time.Time
	// HighestFenceSeen is billing-side durable state per charge_event_id
	// (AZ-22b). It survives the terminal transition, so a fenced-out resolution
	// arriving after the row is already CAPTURED is still refused on FENCE
	// grounds and the alert names the real fault.
	HighestFenceSeen int64
	// DeadlineAt is informational only (AZ-23). Billing has no timer that
	// releases a hold.
	DeadlineAt *time.Time

	// StoredResolution is the terminal resolution, present exactly when the row
	// reached CAPTURED or RELEASED. It is what AZ-12's stored-result comparison
	// is made against.
	StoredResolution *Resolution

	StrandReason    string
	StrandedAt      *time.Time
	CancelReason    string
	NonContactProof string
	CancelledAt     *time.Time

	// Obligations the stored resolution returned (AZ-29a / AT-28e).
	Obligations Obligations

	// Allocations is the grant-allocated hold. AZ-3: a row in ACTIVE with no
	// allocations, or allocations with no row, must not be observable.
	Allocations []Allocation
}

// HoldTotal is the reserved amount this authorization accounts for while it is
// ACTIVE or STRANDED. A hold is grant-allocated, so the total is the sum of its
// allocations rather than the ceiling.
func (a Authorization) HoldTotal() (money.Amount, error) {
	amounts := make([]money.Amount, 0, len(a.Allocations))
	for _, al := range a.Allocations {
		amounts = append(amounts, al.Amount)
	}
	return money.Sum(amounts...)
}

// Obligations mirrors billingcontract.SettlementObligations with this service's
// money type. They are RETURNED to the caller as data (AZ-29a / AT-28e), never
// exposed as a predicate a caller may forget to consult: a boolean nobody calls
// is a breaker that never trips.
type Obligations struct {
	TripOverageBreaker  bool
	AlertPlatformLoss   bool
	RecordRealizedLoss  money.Amount
	ReduceBookedLoss    money.Amount
	IssueCustomerCredit money.Amount
}

// Any reports whether the caller has anything to discharge.
func (o Obligations) Any() bool {
	return o.TripOverageBreaker || o.AlertPlatformLoss ||
		!o.RecordRealizedLoss.IsZero() || !o.ReduceBookedLoss.IsZero() ||
		!o.IssueCustomerCredit.IsZero()
}

func obligationsFrom(o billingcontract.SettlementObligations) Obligations {
	return Obligations{
		TripOverageBreaker:  o.TripOverageBreaker,
		AlertPlatformLoss:   o.AlertPlatformLoss,
		RecordRealizedLoss:  money.FromProtocol(o.RecordRealizedLoss),
		ReduceBookedLoss:    money.FromProtocol(o.ReduceBookedLoss),
		IssueCustomerCredit: money.FromProtocol(o.IssueCustomerCredit),
	}
}

// Resolution is the settlement resolution envelope (AZ §2's "resolution
// envelope, defined once" / AT-19c), carried with this service's money type.
//
// Both resolutions carry the SAME field set. `ReleaseReason` and `EvidenceKind`
// are present in both shapes — required on a RELEASE and EMPTY, not absent, on
// a CAPTURE (AZ-6b) — because a nullable field that is sometimes absent and
// sometimes empty is two shapes wearing one name, and a consumer cannot tell a
// malformed capture from a well-formed one. `CustomerCharge` is carried
// explicitly as zero on a RELEASE (AZ-6c) rather than omitted: a release
// asserts a money record too, and that record is validated.
type Resolution struct {
	Kind                    billingcontract.SettlementResolution
	ExecutionID             string
	ClientRequestID         string
	Currency                string
	PricingVersion          string
	SettlementPolicyVersion string
	ReleaseReason           string
	EvidenceKind            billingcontract.EvidenceKind

	RatedActualKnown bool
	RatedActual      money.Amount
	CustomerCharge   money.Amount
	AuthorizedAmount money.Amount
	LossKind         billingcontract.LossKind
	LossAmount       money.Amount
	LossEstimate     money.Amount
	ExposureBound    money.Amount

	FenceToken int64
	// OccurredAt is the envelope's own timestamp (AT-19c). AZ-20d lists it on
	// the NON-semantic exclusion list — clock skew between core replicas must not
	// make an identical resolution look divergent — so it is stored for audit and
	// never compared.
	OccurredAt time.Time
	ResolvedAt time.Time
}

// payload projects onto the contract's single typed payload, from which BOTH
// the semantic core and the money record are derived (AZ-20e). Carrying them as
// independent inputs would let them contradict each other — the comparison map
// could say the charge is 0.40 while the money struct says 3.00, and each check
// would pass on its own view.
func (r Resolution) payload() billingcontract.ResolutionPayload {
	return billingcontract.ResolutionPayload{
		Resolution:              r.Kind,
		ExecutionID:             r.ExecutionID,
		ClientRequestID:         r.ClientRequestID,
		Currency:                r.Currency,
		PricingVersion:          r.PricingVersion,
		SettlementPolicyVersion: r.SettlementPolicyVersion,
		ReleaseReason:           r.ReleaseReason,
		Money: billingcontract.SettlementMoney{
			RatedActualKnown: r.RatedActualKnown,
			EvidenceKind:     r.EvidenceKind,
			RatedActual:      r.RatedActual.Protocol(),
			CustomerCharge:   r.CustomerCharge.Protocol(),
			AuthorizedAmount: r.AuthorizedAmount.Protocol(),
			LossKind:         r.LossKind,
			LossAmount:       r.LossAmount.Protocol(),
			LossEstimate:     r.LossEstimate.Protocol(),
			ExposureBound:    r.ExposureBound.Protocol(),
		},
	}
}

// SemanticCore renders the fields ADR-0001 §6 compares on retry. Exposed so a
// test can assert the core is what the projection says it is, and so an audit
// can see exactly what was compared.
func (r Resolution) SemanticCore() map[string]string { return r.payload().SemanticCore() }

// OperationInput is everything the ADR-0001 §6a guards read for one operation.
// It is a single struct so precedence is evaluated as one pure call rather than
// as scattered early returns whose order is an accident of the code.
type OperationInput struct {
	Op billingcontract.AuthorizationOp

	// Existing is the row billing durably holds, or nil when there is none.
	Existing *Authorization

	// Incoming carries the typed resolution for Capture/Release.
	Incoming *Resolution

	// AuthorizeCore is the Authorize operation's semantic core:
	// (billing_subject_id, max_amount, currency, pricing_version).
	AuthorizeCore map[string]string

	Now            time.Time
	OperationEpoch time.Time
	ReplayHorizon  time.Duration
	ClockSkew      time.Duration
	IncomingFence  int64
}

// Verdict is the guard outcome plus the obligations the caller MUST discharge.
type Verdict struct {
	billingcontract.ResolvedOperation
}

// AuthorizeSemanticCore builds the Authorize core. It lives here rather than at
// the HTTP boundary because the amount rendering has to match the rendering
// used for the STORED core, and one function guarantees that.
func AuthorizeSemanticCore(subjectID string, maxAmount money.Amount, currency, pricingVersion string) map[string]string {
	return map[string]string{
		"billing_subject_id": subjectID,
		"max_amount":         maxAmount.String(),
		"currency":           currency,
		"pricing_version":    pricingVersion,
	}
}

// storedAuthorizeCore rebuilds the core of the Authorize that created a row, so
// a retry can be compared against it. Rebuilding from the persisted columns
// rather than storing a serialized blob is deliberate: a blob can drift out of
// step with the columns the rest of the system reads, and then the comparison
// answers a question about the blob instead of about the authorization.
func storedAuthorizeCore(a *Authorization) map[string]string {
	if a == nil || a.IsTombstone {
		// A tombstone has no Authorize core: no Authorize ever created it.
		// Returning nil makes ComparePayloads answer PayloadNA, and the
		// CANCELLED row's transition entry (AZ-8) is payload-insensitive.
		return nil
	}
	return AuthorizeSemanticCore(a.OrgPublicID, a.MaxAmount, a.Currency, a.PricingVersion)
}

// EvaluateOperation applies ADR-0001 §6a's guard precedence in the one
// normative order, by delegating to the projection's ResolveOperation.
//
// Delegating rather than reimplementing is the whole point: the order is
// contract, not implementation detail — steps 2 and 4 in the wrong order break
// disaster recovery, steps 3 and 4 in the wrong order bury a settlement bug in
// retention noise, and steps 5 and 6 in the wrong order let a fenced-out
// writer's coincidentally-equal payload win. A second implementation of that
// order is a second thing to keep right.
func EvaluateOperation(in OperationInput) Verdict {
	from := billingcontract.AuthorizationAbsent
	var storedResolution *billingcontract.ResolutionPayload
	var highestFence int64
	if in.Existing != nil {
		from = in.Existing.State
		highestFence = in.Existing.HighestFenceSeen
		if in.Existing.StoredResolution != nil {
			p := in.Existing.StoredResolution.payload()
			storedResolution = &p
		}
	}
	var incoming *billingcontract.ResolutionPayload
	if in.Incoming != nil {
		p := in.Incoming.payload()
		incoming = &p
	}

	req := billingcontract.OperationRequest{
		From:               from,
		Op:                 in.Op,
		StoredResolution:   storedResolution,
		IncomingResolution: incoming,
		StoredCore:         storedAuthorizeCore(in.Existing),
		IncomingCore:       in.AuthorizeCore,
		// AgeSeconds is now - operation_epoch; negative means a future epoch.
		AgeSeconds:       int64(in.Now.Sub(in.OperationEpoch) / time.Second),
		HorizonSeconds:   int64(in.ReplayHorizon / time.Second),
		ClockSkewSeconds: int64(in.ClockSkew / time.Second),
		FenceToken:       in.IncomingFence,
		HighestFenceSeen: highestFence,
	}
	return Verdict{ResolveOperation(req)}
}

// ResolveOperation is a thin alias kept package-local so the delegation above
// reads as one call and the projection import stays in one place.
func ResolveOperation(req billingcontract.OperationRequest) billingcontract.ResolvedOperation {
	return billingcontract.ResolveOperation(req)
}

// Obligations projects the verdict's obligations onto this service's money type.
func (v Verdict) Obligations() Obligations { return obligationsFrom(v.ResolvedOperation.Obligations) }

// Refused reports whether the verdict is a refusal. AZ-6b: a refusal MUST NOT
// mutate state — every 4xx cell of the §2a table leaves the row exactly as it
// was — with the single exception of the highest-seen fence, which AZ-22d
// requires to advance even on a refused fenced operation.
func (v Verdict) Refused() bool { return v.HTTPStatus >= 400 }

// RetentionPolicy is AZ-11's pair of retention windows, validated at boot.
type RetentionPolicy struct {
	ReplayHorizon        time.Duration
	TombstoneRetention   time.Duration
	ClientRetryBudget    time.Duration
	DispatcherRetention  time.Duration
	DisasterReplayWindow time.Duration
	ClockSkew            time.Duration
}

// DefaultRetentionPolicy is ADR-0001 AZ-11's recommended setting. The values are
// config, not contract; the INEQUALITIES between them are contract.
func DefaultRetentionPolicy() RetentionPolicy {
	return RetentionPolicy{
		ReplayHorizon:        30 * 24 * time.Hour,
		TombstoneRetention:   400 * 24 * time.Hour,
		ClientRetryBudget:    1 * time.Hour,
		DispatcherRetention:  7 * 24 * time.Hour,
		DisasterReplayWindow: 30 * 24 * time.Hour,
		ClockSkew:            2 * time.Minute,
	}
}

// Validate enforces AZ-I10 at boot: lowering tombstone_retention below
// replay_horizon MUST be rejected.
//
// The first inequality is load-bearing and easy to get wrong. If a tombstone is
// reaped while its charge_event_id is still inside the replay horizon, a
// delayed Authorize creates a NEW authorization over an operation that was
// already compensated — so the compensation silently stops being complete.
func (p RetentionPolicy) Validate() error {
	problem, ok := billingcontract.RetentionPolicy{
		ReplayHorizonSeconds:     int64(p.ReplayHorizon / time.Second),
		TombstoneRetentionSecond: int64(p.TombstoneRetention / time.Second),
		ClientRetryBudgetSeconds: int64(p.ClientRetryBudget / time.Second),
		DispatcherRetentionSec:   int64(p.DispatcherRetention / time.Second),
		DisasterReplayWindowSec:  int64(p.DisasterReplayWindow / time.Second),
	}.Validate()
	if !ok {
		return &ProtocolError{
			Code:    "invalid_retention_policy",
			Status:  500,
			Message: problem,
			Rule:    "AZ-I10",
		}
	}
	return nil
}
