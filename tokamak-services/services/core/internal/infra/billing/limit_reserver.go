package billing

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
)

// LimitReserver adapts the existing usage-limit machinery to the admission
// coordinator's port.
//
// It binds to *usagelimits.Service rather than to the usagelimitguard helper
// functions, and that choice matters twice over. The helpers are gin-coupled
// (ResolveSubject reads request headers) and, more importantly, Cancel and
// Finalize there SWALLOW their errors — they return nothing. The coordinator's
// compensation depends on knowing whether the release actually happened: it only
// writes CANCELLED when both compensating sides succeeded, because CANCELLED
// asserts "compensated" and a false terminal claim stops anyone looking again.
// An adapter over the error-swallowing helpers would report every compensation
// as successful, which is precisely the assertion that must not be made blindly.
type LimitReserver struct {
	svc *usagelimits.Service
}

var _ billingadmission.LimitReserver = (*LimitReserver)(nil)

// NewLimitReserver wraps the usage-limit service.
func NewLimitReserver(svc *usagelimits.Service) *LimitReserver {
	return &LimitReserver{svc: svc}
}

// Reserve takes a pre-flight reservation, joining the caller's transaction.
//
// A refused reservation is returned as Allowed=false with the typed
// LimitExceededError, NOT as an error. The distinction is what lets the handler
// keep rendering the existing 429 envelope with its rate-limit headers, instead
// of the billing refusal envelope: a usage limit and a credit limit are different
// facts with different remedies, and collapsing them would tell a customer with
// plenty of credit to buy more.
func (r *LimitReserver) Reserve(ctx context.Context, req billingadmission.LimitReserveRequest) (billingadmission.LimitReservation, error) {
	if r == nil || r.svc == nil {
		// No usage-limit service configured: there is nothing to reserve and
		// nothing to compensate. Reporting "allowed with no group" is honest —
		// BornState(false) then commits the attempt as CREATED rather than
		// LIMIT_RESERVED, which is exactly the AT-6 distinction.
		return billingadmission.LimitReservation{Allowed: true}, nil
	}

	subject := usagelimits.Subject{UserID: req.UserID, TeamID: req.TeamID, Agent: req.Agent, Tags: req.Tags, MalformedTagKeys: req.MalformedTagKeys}
	if req.OrganizationID != nil {
		subject.OrganizationID = req.OrganizationID
	}

	amount := usagelimits.Amount{
		Requests:    1,
		TotalTokens: req.EstimatedInputToks + req.EstimatedOutputToks,
	}

	if req.EstimatedCostUSD != nil {
		amount.CostUSD = *req.EstimatedCostUSD
	} else {
		// Billing-disabled deployments retain the router's best-effort estimate;
		// actual usage still settles through the same reservation group.
		amount.CostUSD = usagetracking.EstimateCost(usagetracking.UsageEvent{Model: req.Model, Provider: req.Provider, InputTokens: int(req.EstimatedInputToks), OutputTokens: int(req.EstimatedOutputToks), TotalTokens: int(amount.TotalTokens)})
	}
	result, err := r.svc.CheckAndReserve(ctx, usagelimits.CheckRequest{
		Subject: subject,
		Match: usagelimits.Match{
			Provider: req.Provider,
			Model:    req.Model,
			Source:   req.Source,
			OrgKey:   req.OrgKey,
		},
		Amount: amount,
	})
	if err != nil {
		// A breach is a DECISION, not a failure: the transaction rolls back, no
		// attempt row survives, and the handler renders 429. Classifying it as an
		// infrastructure failure instead would answer 503 to a customer who is
		// simply over their own limit.
		var breach *usagelimits.LimitExceededError
		if errors.As(err, &breach) {
			return billingadmission.LimitReservation{Allowed: false, Err: err}, nil
		}
		return billingadmission.LimitReservation{}, fmt.Errorf("usage-limit reservation failed: %w", err)
	}
	if result == nil {
		// No matching policy. Nothing reserved, nothing to release.
		return billingadmission.LimitReservation{Allowed: true}, nil
	}
	if !result.Allowed {
		return billingadmission.LimitReservation{
			Allowed: false,
			Err:     &usagelimits.LimitExceededError{Result: result},
		}, nil
	}
	reservation := billingadmission.LimitReservation{
		Allowed: true,
		GroupID: result.ReservationGroupID,
	}
	if h := usagelimits.HeadroomAfter(result, amount); h != nil {
		reservation.Headroom = &billingadmission.BudgetHeadroom{RemainingUSD: h.RemainingUSD, ResetAt: h.ResetAt}
	}
	return reservation, nil
}

// Cancel releases a reservation and REPORTS whether it worked.
//
// The coordinator retries the whole compensation on failure rather than tracking
// which half landed, so this must be idempotent — releasing an
// already-released group is a normal, expected call, and the underlying
// CancelReservationGroup no-ops on a blank or unknown group.
func (r *LimitReserver) Cancel(ctx context.Context, groupID string) error {
	if r == nil || r.svc == nil || groupID == "" {
		return nil
	}
	if err := r.svc.CancelReservationGroup(ctx, groupID); err != nil {
		return fmt.Errorf("cancel usage-limit reservation %s: %w", groupID, err)
	}
	return nil
}

// FinalizeEstimate discharges a reservation with the pre-flight estimate.
//
// It exists for the case C1 will need and the existing chat handler already
// implements: the provider WAS reached but no usage row was written, so the
// reservation must be finalized at the estimate rather than cancelled. Cancelling
// there would give back capacity for work that actually happened.
//
// It is deliberately NOT part of the billingadmission.LimitReserver port. That
// port exists for the compensation lattice, whose only two outcomes are "reserve"
// and "release"; a finalize belongs to the settlement path, and AT-17 requires it
// to happen inside the settle transaction alongside the resolution and the
// token_usage row. Putting it on the admission port would invite a handler to
// finalize outside that transaction.
func (r *LimitReserver) FinalizeEstimate(ctx context.Context, groupID string, totalTokens int64, cost decimal.Decimal) error {
	if r == nil || r.svc == nil || groupID == "" {
		return nil
	}
	return r.svc.FinalizeReservationGroup(ctx, groupID, usagelimits.Amount{
		Requests:    1,
		TotalTokens: totalTokens,
		CostUSD:     cost,
	})
}
