package application

import (
	"context"
	"errors"
	"fmt"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/contract/agentattr"
)

// ErrAgentUnsupported is returned when the configured repository cannot
// persist agent classification (a store predating the schema or a
// fake without the capability). Availability, not a client mistake.
var ErrAgentUnsupported = errors.New("agent classification is unavailable on this deployment")

// AgentRepository is the optional store capability behind the agent
// classification edit. Asserted at runtime like IsDefaultTeamMember so the
// core APIKeyRepository interface — and every fake of it — stays untouched.
type AgentRepository interface {
	SetAPIKeyAgent(ctx context.Context, keyID string, expectedRevision int64, agentType, agentLabel, agentKey string, actorUserID int64) (apikey.Key, bool, error)
}

// SetAgentInput is the classification-only edit. ExpectedRevision is the
// agent_revision the caller read; the write is refused when it has moved.
type SetAgentInput struct {
	AgentType        string
	AgentLabel       string
	ExpectedRevision int64
}

// normalizeAgent validates a caller-supplied (type, label) pair into the
// stored triple. Every refusal is wrapped in ErrInvalidRequest so the HTTP
// layer answers 400 with the precise reason and never a 500.
func normalizeAgent(rawType, rawLabel string) (agentType, agentLabel, agentKey string, err error) {
	typ, label, key, nerr := agentattr.Normalize(rawType, rawLabel)
	if nerr != nil {
		return "", "", "", fmt.Errorf("%w: %w", apikey.ErrInvalidRequest, nerr)
	}
	return string(typ), label, key, nil
}

// SetAgent changes ONLY the agent classification of one of the caller's own
// keys (contract: PUT /auth/api-keys/{id}/agent).
//
// Eligibility, each tested:
//   - another user's key → ErrNotFound (never probeable);
//   - revoked → ErrRevoked (terminal; the row is excluded from the write too);
//   - legacy unbound → ErrBindingRequired, the documented rule that an unbound
//     key's other properties cannot change until it is bound;
//   - management class → ErrAgentNotApplicable, it can never produce inference;
//   - disabled or expired keys MAY be classified: the edit is metadata and
//     enables nothing;
//   - system keys MAY be classified: they carry real inference traffic.
//
// A stale ExpectedRevision is ErrAgentRevisionStale; a row that vanished or
// was revoked between the read and the write is classified by re-reading.
func (s *APIKeyService) SetAgent(ctx context.Context, user identity.User, keyID string, in SetAgentInput) (apikey.Key, error) {
	if s == nil || s.repo == nil {
		return apikey.Key{}, ErrAuthDisabled
	}
	agentRepo, ok := s.repo.(AgentRepository)
	if !ok {
		return apikey.Key{}, ErrAgentUnsupported
	}
	key, err := s.findOwnedKey(ctx, user, keyID)
	if err != nil {
		return apikey.Key{}, err
	}
	if key.RevokedAt != nil {
		return apikey.Key{}, apikey.ErrRevoked
	}
	if err := apikey.RequireBoundForMutation(key); err != nil {
		return apikey.Key{}, err
	}
	if key.Kind == apikey.KindManagement {
		return apikey.Key{}, apikey.ErrAgentNotApplicable
	}
	agentType, agentLabel, agentKey, err := normalizeAgent(in.AgentType, in.AgentLabel)
	if err != nil {
		return apikey.Key{}, err
	}
	if in.ExpectedRevision < 0 {
		return apikey.Key{}, fmt.Errorf("%w: expected_revision must be zero or positive", apikey.ErrInvalidRequest)
	}
	if in.ExpectedRevision != key.AgentRevision {
		return apikey.Key{}, apikey.ErrAgentRevisionStale
	}
	updated, ok, err := agentRepo.SetAPIKeyAgent(ctx, key.ID, in.ExpectedRevision, agentType, agentLabel, agentKey, user.ID)
	if err != nil {
		return apikey.Key{}, err
	}
	if !ok {
		// The row stopped matching between the read and the write: deleted,
		// revoked, or its revision moved. Re-read rather than guess.
		current, err := s.findOwnedKey(ctx, user, key.ID)
		if err != nil {
			return apikey.Key{}, err
		}
		if current.RevokedAt != nil {
			return apikey.Key{}, apikey.ErrRevoked
		}
		if current.AgentRevision != in.ExpectedRevision {
			return apikey.Key{}, apikey.ErrAgentRevisionStale
		}
		return apikey.Key{}, apikey.ErrConflict
	}
	return updated, nil
}
