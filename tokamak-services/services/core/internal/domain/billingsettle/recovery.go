package billingsettle

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ErrEvidenceUnavailable distinguishes a storage failure from an invalid request.
// The live handler may still complete the ordinary atomic settlement in this case.
var ErrEvidenceUnavailable = errors.New("settlement evidence storage unavailable")

// SettlementEvidence keeps the live provider observation independently of the
// settlement transaction. Remember is first-write-wins; replay cannot replace
// the original observation with an estimate or a different outcome.
type SettlementEvidence interface {
	Remember(context.Context, uuid.UUID, SettleRequest) (*SettleRequest, error)
	Recall(context.Context, uuid.UUID) (*SettleRequest, error)
}

// Remember preserves the live tail before any settlement write can roll back.
// It changes no balance, attempt state, fence, usage row or resolution.
func (s *Settler) Remember(ctx context.Context, req SettleRequest) (SettleRequest, error) {
	if s.deps.Evidence == nil {
		return req, nil
	}
	if req.Attempt == nil || !req.Outcome.Valid() {
		return req, fmt.Errorf("billingsettle: cannot preserve an invalid settlement request")
	}
	if s.deps.UOW.InTransaction(ctx) {
		return req, fmt.Errorf("billingsettle: recovery evidence must commit outside a settlement transaction")
	}
	// These policy/plan lookups are pure, local calculations, not database reads.
	// Validate before remembering, and validate again when Settle replays against
	// its current attempt so persisted evidence cannot bypass settlement rules.
	policy, err := PolicyFor(PolicyVersion(req.Attempt.SettlementPolicyVersion))
	if err != nil {
		return req, err
	}
	row, err := policy.RowFor(req.Attempt.RouteProducer, req.Outcome)
	if err != nil {
		return req, err
	}
	if plan, err := s.plan(req.Attempt, row, req); err != nil {
		s.tripForRefusedPlan(ctx, req.Attempt, plan, req)
		return req, err
	}
	saved, err := s.deps.Evidence.Remember(ctx, req.Attempt.ExecutionID, req)
	if err != nil {
		return req, fmt.Errorf("%w: preserve provider evidence: %w", ErrEvidenceUnavailable, err)
	}
	if saved == nil {
		return req, fmt.Errorf("%w: evidence store returned no observation", ErrEvidenceUnavailable)
	}
	// The observation is immutable; settlement authority always comes from the
	// current attempt and the current operation time, never the archived fence.
	saved.Attempt, saved.Now = req.Attempt, req.Now
	return *saved, nil
}
