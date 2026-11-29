package application

// The auth side of the personal-org provisioning handshake
// (docs/architecture/billing-subject-contract.md §2).
//
// WHAT LIVES HERE: the intent record, its state machine, and the key-side
// effects of each transition (bind on activation, revoke on close).
//
// WHAT DOES NOT: creating the organization. Core owns organizations and mints
// the immutable public_id (PP-1); auth must never do either. This service
// exposes the two endpoints core drives — list actionable intents, apply one
// transition — and nothing that would let auth take that ownership.

import (
	"context"
	"errors"
	"time"

	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

// OrgProvisioningRepository is the store port for intents.
type OrgProvisioningRepository interface {
	FindProvisioningIntent(ctx context.Context, id string) (orgprovisioning.Intent, bool, error)
	ListProvisioningIntentsByState(ctx context.Context, state billingcontract.ProvisioningState, limit int) ([]orgprovisioning.Intent, error)
	TransitionProvisioningIntent(ctx context.Context, id string, next orgprovisioning.Intent, fromVersion int64) (orgprovisioning.Intent, bool, error)
	ExpireProvisioningIntents(ctx context.Context, now time.Time, limit int) ([]orgprovisioning.Intent, error)
}

// OrgProvisioningService applies transitions requested by core.
type OrgProvisioningService struct {
	repo                 OrgProvisioningRepository
	provisioningDeadline time.Duration
	// provisioningEnabled gates the web-bootstrap entry point
	// (org_provisioning_bootstrap.go); see SetProvisioningEnabled.
	provisioningEnabled bool
}

func NewOrgProvisioningService(repo OrgProvisioningRepository, deadline time.Duration) *OrgProvisioningService {
	if repo == nil {
		return nil
	}
	if deadline <= 0 {
		deadline = billingcontract.DefaultProvisioningDeadlineSeconds * time.Second
	}
	return &OrgProvisioningService{repo: repo, provisioningDeadline: deadline}
}

// ErrProvisioningUnavailable is returned when the service is not wired.
var ErrProvisioningUnavailable = errors.New("org provisioning is unavailable on this instance")

// Get reads one intent.
func (s *OrgProvisioningService) Get(ctx context.Context, id string) (orgprovisioning.Intent, error) {
	if s == nil || s.repo == nil {
		return orgprovisioning.Intent{}, ErrProvisioningUnavailable
	}
	intent, ok, err := s.repo.FindProvisioningIntent(ctx, id)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	if !ok {
		return orgprovisioning.Intent{}, orgprovisioning.ErrNotFound
	}
	return intent, nil
}

// List returns intents in one state, oldest deadline first. This is how core
// finds work: intents in REQUESTED need an org created, intents in
// PROVISIONED_CORE need their auth mirror confirmed, and so on.
func (s *OrgProvisioningService) List(ctx context.Context, state billingcontract.ProvisioningState, limit int) ([]orgprovisioning.Intent, error) {
	if s == nil || s.repo == nil {
		return nil, ErrProvisioningUnavailable
	}
	return s.repo.ListProvisioningIntentsByState(ctx, state, limit)
}

// Transition validates and applies one state change.
//
// Idempotency has two layers, and both are needed because they answer
// different failure modes:
//
//   - the OPTIMISTIC VERSION check (Transition.ExpectedVersion) catches a
//     redelivered command whose effect already landed, and reports it as a
//     conflict the caller resolves by re-reading;
//   - the SAME-STATE short circuit below catches a redelivery that carries no
//     version, or one where the caller re-read first and is re-asserting a
//     state already reached. The state machine has no self-loops, so without
//     this the second delivery of "set ACTIVE" would be refused as an illegal
//     transition — turning at-least-once delivery into a permanent error for
//     an operation that in fact succeeded.
//
// The short circuit is safe precisely because the key-side effects are
// idempotent: activation binds only unbound keys, closure revokes only live
// ones.
func (s *OrgProvisioningService) Transition(ctx context.Context, id string, req orgprovisioning.Transition) (orgprovisioning.Intent, error) {
	if s == nil || s.repo == nil {
		return orgprovisioning.Intent{}, ErrProvisioningUnavailable
	}
	current, err := s.Get(ctx, id)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	if current.State == req.State {
		// A redelivery of a state already reached. Before calling it a no-op,
		// check everything that could make it NOT one — the version the caller
		// expected, and whether the payload agrees with what is recorded:
		//
		//   * a stale ExpectedVersion means the caller is acting on a view of
		//     the intent that has since moved, so it must re-read rather than
		//     be told "already done";
		//   * a DIFFERENT org or subject is not a duplicate, it is PP-3's
		//     public_id divergence and a hard stop;
		//   * a different failure REASON on a FAILED redelivery (e.g.
		//     auth_permanent arriving over an existing timeout) is a genuinely
		//     different fact, and silently keeping the first one would lose the
		//     operator-actionable half of PP-5's table.
		//
		// Note that a same-state delivery does NOT replay the key-side effect.
		// It does not need to under normal operation — state change and effect
		// commit in one transaction — but it also cannot HEAL a row left
		// inconsistent by a prior version, a manual repair, or corruption.
		// Repair is a separate, deliberate operation, not a side effect of a
		// retry.
		if req.ExpectedVersion > 0 && req.ExpectedVersion != current.StateVersion {
			return orgprovisioning.Intent{}, orgprovisioning.ErrVersionConflict
		}
		if err := s.assertNoDisagreement(current, req); err != nil {
			return orgprovisioning.Intent{}, err
		}
		return current, nil
	}
	if err := orgprovisioning.Validate(current, req); err != nil {
		return orgprovisioning.Intent{}, err
	}
	now := time.Now().UTC()
	// A revival (back to REQUESTED, PP-6) must get a fresh deadline, or the
	// reaper closes it again on its next sweep.
	retryDeadline := time.Time{}
	if req.State == billingcontract.ProvisioningRequested {
		retryDeadline = now.Add(s.provisioningDeadline)
	}
	next := orgprovisioning.Merge(current, req, now, retryDeadline)
	updated, ok, err := s.repo.TransitionProvisioningIntent(ctx, id, next, current.StateVersion)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	if !ok {
		// The conditional write missed: someone else advanced the intent
		// between the read and the write. Report a conflict rather than
		// retrying, so the caller re-reads and decides against fresh state.
		return orgprovisioning.Intent{}, orgprovisioning.ErrVersionConflict
	}
	return updated, nil
}

func (s *OrgProvisioningService) assertNoDisagreement(current orgprovisioning.Intent, req orgprovisioning.Transition) error {
	if req.BillingSubjectID != "" && current.BillingSubjectID != "" &&
		req.BillingSubjectID != current.BillingSubjectID {
		return orgprovisioning.ErrSubjectMismatch
	}
	if req.OrganizationID != 0 && current.OrganizationID != 0 &&
		req.OrganizationID != current.OrganizationID {
		return orgprovisioning.ErrSubjectMismatch
	}
	if req.Reason != billingcontract.ReasonNone && current.FailureReason != billingcontract.ReasonNone &&
		req.Reason != current.FailureReason {
		return orgprovisioning.ErrReasonMismatch
	}
	return nil
}

// SweepExpired drives every intent past its deadline to FAILED(timeout) and
// revokes the keys waiting on it (PP-5). Returns the intents it closed.
func (s *OrgProvisioningService) SweepExpired(ctx context.Context, now time.Time) ([]orgprovisioning.Intent, error) {
	if s == nil || s.repo == nil {
		return nil, ErrProvisioningUnavailable
	}
	return s.repo.ExpireProvisioningIntents(ctx, now, 0)
}
