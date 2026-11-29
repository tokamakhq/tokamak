package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/apikey"
)

// Agent classification persistence.
//
// SetAPIKeyAgent is the ONE write. It is a compare-and-set on agent_revision
// so two owners' tabs cannot silently overwrite each other: the caller names
// the revision it read, and a row that has moved on matches nothing. The
// audit row is written by trigger from the updated key, so this statement and
// the mint statement leave the same trail without a second INSERT here.
//
// The WHERE deliberately touches only the columns the edit is about. Payer,
// class, team binding, disabled_at and expires_at are neither read nor
// written, so a classification edit can never revive a revoked key (excluded
// by the predicate), enable a disabled one, or move a binding.

// SetAPIKeyAgent updates only the agent classification of a LIVE key whose
// current agent_revision equals expectedRevision. Empty agentType clears the
// assignment (Unassigned). ok=false means no row matched: the key is missing,
// revoked, or its revision moved; the caller re-reads to tell which.
func (s *Store) SetAPIKeyAgent(ctx context.Context, keyID string, expectedRevision int64, agentType, agentLabel, agentKey string, actorUserID int64) (apikey.Key, bool, error) {
	if s == nil {
		return apikey.Key{}, false, ErrNoCredential
	}
	if _, err := uuid.Parse(keyID); err != nil {
		// Same reason as BindAPIKey: a non-UUID cannot use the primary key and
		// would raise 22P02 instead of "no such key".
		return apikey.Key{}, false, nil
	}
	key, err := scanAPIKey(s.db.QueryRowContext(ctx, `
UPDATE api_keys
SET agent_type = NULLIF($3, ''),
    agent_label = NULLIF($4, ''),
    agent_key = NULLIF($5, ''),
    agent_revision = agent_revision + 1,
    agent_assigned_at = now(),
    agent_assigned_by = NULLIF($6, 0),
    updated_at = now()
WHERE id = $1::uuid
  AND revoked_at IS NULL
  AND agent_revision = $2
RETURNING `+apiKeyColumns, keyID, expectedRevision, strings.TrimSpace(agentType), agentLabel, strings.TrimSpace(agentKey), actorUserID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, fmt.Errorf("set auth api key agent: %w", err)
	}
	return key, true, nil
}

// AgentKeyView is one key of an organization as the Agents projection sees
// it: enough to count linked keys and owners per agent and, for a caller who
// is separately authorized, to name the key and its owner. No hash, no
// secret, no prefix/suffix.
type AgentKeyView struct {
	ID            string
	Name          string
	Kind          string
	IsSystem      bool
	OwnerUserID   int64
	OwnerEmail    string
	OwnerName     string
	DefaultTeamID int64
	AgentType     string
	AgentLabel    string
	AgentKey      string
	AgentRevision int64
	RevokedAt     *time.Time
	DisabledAt    *time.Time
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// ListOrganizationAgentKeys returns every key BOUND to the organization
// (organization_id = orgID), classified or not, with its owner's identity.
// Revoked keys are included so a caller can distinguish "assigned on a dead
// key" from "no key": the projection decides what to show. Service-account
// keys have no user owner and read OwnerUserID 0.
func (s *Store) ListOrganizationAgentKeys(ctx context.Context, orgID int64) ([]AgentKeyView, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT k.id::text, k.name, k.kind, k.is_system, COALESCE(k.user_id, 0),
       COALESCE(u.email, ''), COALESCE(u.name, ''), COALESCE(k.default_team_id, 0),
       COALESCE(k.agent_type, ''), COALESCE(k.agent_label, ''), COALESCE(k.agent_key, ''), COALESCE(k.agent_revision, 0),
       k.revoked_at, k.disabled_at, k.expires_at, k.created_at
FROM api_keys k
LEFT JOIN users u ON u.id = k.user_id
WHERE k.organization_id = $1
ORDER BY k.created_at ASC, k.id ASC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list organization agent keys: %w", err)
	}
	defer rows.Close()
	return scanAgentKeyViews(rows)
}

// ListUserAgentKeys returns the caller's own keys bound to the organization,
// the "me" projection. Ownership is the predicate, so nothing here can reach
// a colleague's key.
func (s *Store) ListUserAgentKeys(ctx context.Context, userID, orgID int64) ([]AgentKeyView, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT k.id::text, k.name, k.kind, k.is_system, COALESCE(k.user_id, 0),
       COALESCE(u.email, ''), COALESCE(u.name, ''), COALESCE(k.default_team_id, 0),
       COALESCE(k.agent_type, ''), COALESCE(k.agent_label, ''), COALESCE(k.agent_key, ''), COALESCE(k.agent_revision, 0),
       k.revoked_at, k.disabled_at, k.expires_at, k.created_at
FROM api_keys k
LEFT JOIN users u ON u.id = k.user_id
WHERE k.user_id = $1 AND k.organization_id = $2
ORDER BY k.created_at ASC, k.id ASC`, userID, orgID)
	if err != nil {
		return nil, fmt.Errorf("list user agent keys: %w", err)
	}
	defer rows.Close()
	return scanAgentKeyViews(rows)
}

func scanAgentKeyViews(rows *sql.Rows) ([]AgentKeyView, error) {
	out := []AgentKeyView{}
	for rows.Next() {
		var v AgentKeyView
		if err := rows.Scan(&v.ID, &v.Name, &v.Kind, &v.IsSystem, &v.OwnerUserID,
			&v.OwnerEmail, &v.OwnerName, &v.DefaultTeamID,
			&v.AgentType, &v.AgentLabel, &v.AgentKey, &v.AgentRevision,
			&v.RevokedAt, &v.DisabledAt, &v.ExpiresAt, &v.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan agent key view: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AgentIdentityView is one agent identity that has EVER been assigned in an
// organization, with the most recent label it carried. It is how a retired
// custom agent (usage recorded, no current key) keeps its name.
type AgentIdentityView struct {
	AgentKey       string
	AgentType      string
	AgentLabel     string
	LastAssignedAt time.Time
}

// The audit rows are read by organization because this projection IS an
// organization view. An unbound key (legacy, or pending provisioning) has
// no organization, so its audit rows carry NULL and stay outside every
// organization's history; such keys cannot be classified through SetAgent
// (RequireBoundForMutation), and a pending key classified at mint surfaces
// through its own row once the intent activates and binds the organization.
// ListOrganizationAgentIdentities reads the assignment audit for every
// identity the organization has used, newest label first per identity.
func (s *Store) ListOrganizationAgentIdentities(ctx context.Context, orgID int64) ([]AgentIdentityView, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT ON (agent_key) agent_key, COALESCE(agent_type, ''), COALESCE(agent_label, ''), assigned_at
FROM api_key_agent_revisions
WHERE organization_id = $1 AND agent_key IS NOT NULL
ORDER BY agent_key, assigned_at DESC, revision DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list organization agent identities: %w", err)
	}
	defer rows.Close()
	out := []AgentIdentityView{}
	for rows.Next() {
		var v AgentIdentityView
		if err := rows.Scan(&v.AgentKey, &v.AgentType, &v.AgentLabel, &v.LastAssignedAt); err != nil {
			return nil, fmt.Errorf("scan agent identity: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
