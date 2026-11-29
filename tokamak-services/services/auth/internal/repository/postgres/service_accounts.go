package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/serviceaccount"
	"tokamak/contract/capturecap"
)

// Agents on service accounts.
//
// Every write here runs in one transaction with the rows it depends on, and
// every write is audited (rbac_audit_log, target_kind = 'service_account').
// Authorization is the application service's job (serviceaccount.Authority):
// these methods trust their caller and scope every statement to orgID so a
// public id from another organization reads as not found.

const auditTargetServiceAccount = "service_account"

// CreateServiceAccountParams is one agent plus its optional first key.
type CreateServiceAccountParams struct {
	Account  serviceaccount.Account
	FirstKey *apikey.Key
}

// ServiceAccountUpdate is a partial edit. Nil fields are left alone.
type ServiceAccountUpdate struct {
	ExpectedRevision int64
	Name             *string
	Description      *string
	CaptureMode      *capturecap.Cap
}

// ServiceAccountEvent is one audit row about an agent.
type ServiceAccountEvent struct {
	OccurredAt time.Time       `json:"occurred_at"`
	Action     string          `json:"action"`
	ActorID    int64           `json:"actor_id,omitempty"`
	ActorName  string          `json:"actor_name,omitempty"`
	Detail     json.RawMessage `json:"detail,omitempty"`
}

var serviceAccountColumns = `sa.id, sa.public_id, sa.name, sa.description, sa.organization_id, COALESCE(sa.team_id, 0),
  COALESCE(sa.principal_user_id, 0), COALESCE(sa.created_by, 0),
  COALESCE(NULLIF(cu.name, ''), cu.email, ''),
  (cu.id IS NOT NULL AND NOT EXISTS (
     SELECT 1 FROM memberships m
     WHERE m.user_id = cu.id AND m.organization_id = sa.organization_id
       AND m.status = 'active' AND m.deleted_at IS NULL)),
  sa.revision, sa.disabled_at, sa.deleted_at, sa.created_at, sa.updated_at,
  (SELECT count(*) FROM api_keys k WHERE k.service_account_id = sa.id
     AND k.revoked_at IS NULL AND k.disabled_at IS NULL AND k.expires_at > now()),
  (SELECT max(k.last_used_at) FROM api_keys k WHERE k.service_account_id = sa.id),
  sa.capture_mode`

func scanServiceAccount(row interface{ Scan(...any) error }) (serviceaccount.Account, error) {
	var a serviceaccount.Account
	var captureMode string
	err := row.Scan(&a.ID, &a.PublicID, &a.Name, &a.Description, &a.OrganizationID, &a.TeamID,
		&a.PrincipalUserID, &a.CreatedBy, &a.CreatedByName, &a.CreatedByLeft,
		&a.Revision, &a.DisabledAt, &a.DeletedAt, &a.CreatedAt, &a.UpdatedAt,
		&a.ActiveKeys, &a.LastUsedAt, &captureMode)
	a.CaptureMode = capturecap.Cap(captureMode)
	return a, err
}

// ListServiceAccounts returns an organization's live agents, by name.
func (s *Store) ListServiceAccounts(ctx context.Context, orgID int64) ([]serviceaccount.Account, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+serviceAccountColumns+`
FROM service_accounts sa
LEFT JOIN users cu ON cu.id = sa.created_by
WHERE sa.organization_id = $1 AND sa.deleted_at IS NULL AND sa.principal_user_id IS NOT NULL
ORDER BY sa.name`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list service accounts: %w", err)
	}
	defer rows.Close()
	var out []serviceaccount.Account
	for rows.Next() {
		a, err := scanServiceAccount(rows)
		if err != nil {
			return nil, fmt.Errorf("scan service account: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetServiceAccount resolves one live agent of orgID by public id.
func (s *Store) GetServiceAccount(ctx context.Context, orgID int64, publicID string) (serviceaccount.Account, error) {
	if s == nil {
		return serviceaccount.Account{}, ErrNoCredential
	}
	return getServiceAccount(ctx, s.db, orgID, publicID, false)
}

func getServiceAccount(ctx context.Context, q rowQuerier, orgID int64, publicID string, lock bool) (serviceaccount.Account, error) {
	query := `
SELECT ` + serviceAccountColumns + `
FROM service_accounts sa
LEFT JOIN users cu ON cu.id = sa.created_by
WHERE sa.organization_id = $1 AND sa.public_id = $2 AND sa.deleted_at IS NULL AND sa.principal_user_id IS NOT NULL`
	if lock {
		query += " FOR UPDATE OF sa"
	}
	a, err := scanServiceAccount(q.QueryRowContext(ctx, query, orgID, publicID))
	if errors.Is(err, sql.ErrNoRows) {
		return serviceaccount.Account{}, serviceaccount.ErrNotFound
	}
	if err != nil {
		return serviceaccount.Account{}, fmt.Errorf("get service account: %w", err)
	}
	return a, nil
}

// TeamInOrganization reports whether teamID is a team of orgID. Core owns
// teams; auth knows them through their team-scope assignments, and every team
// has at least its owner's.
func (s *Store) TeamInOrganization(ctx context.Context, orgID, teamID int64) (bool, error) {
	if s == nil || orgID <= 0 || teamID <= 0 {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM rbac_assignments
               WHERE scope_kind = 'team' AND scope_id = $1 AND organization_id = $2)`, teamID, orgID).Scan(&ok)
	return ok, err
}

// TeamsInOrganization narrows teamIDs to the teams of orgID, the same test as
// TeamInOrganization for many ids in one round trip. Team ids are global, so a
// caller's team buckets can name teams of other organizations; those drop out.
func (s *Store) TeamsInOrganization(ctx context.Context, orgID int64, teamIDs []int64) ([]int64, error) {
	if s == nil || orgID <= 0 || len(teamIDs) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT scope_id FROM rbac_assignments
WHERE scope_kind = 'team' AND organization_id = $1 AND scope_id = ANY($2)
ORDER BY scope_id`, orgID, teamIDs)
	if err != nil {
		return nil, fmt.Errorf("teams in organization: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OrganizationBillingSubject returns the org's public id, the payer every
// agent key is bound to. Archived or deleted organizations answer not found.
func (s *Store) OrganizationBillingSubject(ctx context.Context, orgID int64) (string, error) {
	if s == nil {
		return "", ErrNoCredential
	}
	var subject string
	err := s.db.QueryRowContext(ctx, `
SELECT public_id FROM organizations WHERE id = $1 AND archived_at IS NULL AND deleted_at IS NULL`, orgID).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", serviceaccount.ErrNotFound
	}
	return subject, err
}

// CreateServiceAccount writes the backing principal, the account and its
// optional first key in one transaction, then audits.
func (s *Store) CreateServiceAccount(ctx context.Context, p CreateServiceAccountParams) (serviceaccount.Account, apikey.Key, error) {
	if s == nil {
		return serviceaccount.Account{}, apikey.Key{}, ErrNoCredential
	}
	a := p.Account
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return serviceaccount.Account{}, apikey.Key{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var principalID int64
	if err := tx.QueryRowContext(ctx, `
INSERT INTO users (auth_provider, issuer, subject, name, principal_kind, active_organization_id)
VALUES ('service_account', $1, $2, $3, 'service', $4)
RETURNING id`, serviceaccount.PrincipalIssuer, a.PublicID, a.Name, a.OrganizationID).Scan(&principalID); err != nil {
		return serviceaccount.Account{}, apikey.Key{}, fmt.Errorf("create agent principal: %w", err)
	}
	var id int64
	err = tx.QueryRowContext(ctx, `
INSERT INTO service_accounts (public_id, name, description, organization_id, team_id, created_by, principal_user_id, capture_mode)
VALUES ($1, $2, $3, $4, NULLIF($5, 0), NULLIF($6, 0), $7, $8)
RETURNING id`, a.PublicID, a.Name, a.Description, a.OrganizationID, a.TeamID, a.CreatedBy,
		principalID, a.CaptureMode.Stored()).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return serviceaccount.Account{}, apikey.Key{}, serviceaccount.ErrNameTaken
		}
		return serviceaccount.Account{}, apikey.Key{}, fmt.Errorf("create service account: %w", err)
	}
	var key apikey.Key
	if p.FirstKey != nil {
		k := *p.FirstKey
		k.ServiceAccountID, k.PrincipalUserID = id, principalID
		k.OrganizationID, k.TeamID = a.OrganizationID, a.TeamID
		if key, err = insertAPIKey(ctx, tx, k); err != nil {
			return serviceaccount.Account{}, apikey.Key{}, err
		}
	}
	created, err := getServiceAccount(ctx, tx, a.OrganizationID, a.PublicID, false)
	if err != nil {
		return serviceaccount.Account{}, apikey.Key{}, err
	}
	if err := tx.Commit(); err != nil {
		return serviceaccount.Account{}, apikey.Key{}, err
	}
	s.auditServiceAccount(ctx, a.CreatedBy, "service_account.created", id, map[string]any{
		"name": a.Name, "team_id": a.TeamID, "first_key": key.Name, "capture_mode": a.CaptureMode.Stored(),
	})
	return created, key, nil
}

// UpdateServiceAccount applies a partial edit under the revision CAS.
func (s *Store) UpdateServiceAccount(ctx context.Context, orgID int64, publicID string, upd ServiceAccountUpdate, actorID int64) (serviceaccount.Account, error) {
	if s == nil {
		return serviceaccount.Account{}, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := getServiceAccount(ctx, tx, orgID, publicID, true)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	if cur.Revision != upd.ExpectedRevision {
		return serviceaccount.Account{}, serviceaccount.ErrRevisionStale
	}
	name, desc, captureMode := cur.Name, cur.Description, cur.CaptureMode.Stored()
	if upd.Name != nil {
		name = *upd.Name
	}
	if upd.Description != nil {
		desc = *upd.Description
	}
	if upd.CaptureMode != nil {
		captureMode = upd.CaptureMode.Stored()
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE service_accounts
SET name = $2, description = $3, capture_mode = $4, revision = revision + 1, updated_at = now()
WHERE id = $1`, cur.ID, name, desc, captureMode); err != nil {
		if isUniqueViolation(err) {
			return serviceaccount.Account{}, serviceaccount.ErrNameTaken
		}
		return serviceaccount.Account{}, fmt.Errorf("update service account: %w", err)
	}
	if name != cur.Name {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET name = $2, updated_at = now() WHERE id = $1`, cur.PrincipalUserID, name); err != nil {
			return serviceaccount.Account{}, err
		}
	}
	out, err := getServiceAccount(ctx, tx, orgID, publicID, false)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return serviceaccount.Account{}, err
	}
	// A capture change is its own audit event: who lowered or raised an
	// agent's recording is what an organization asks about later.
	captureChanged := captureMode != cur.CaptureMode.Stored()
	if captureChanged {
		s.auditServiceAccount(ctx, actorID, "service_account.capture_mode_changed", cur.ID, map[string]any{
			"from": cur.CaptureMode.Stored(), "to": captureMode,
		})
	}
	if !captureChanged || name != cur.Name || desc != cur.Description {
		s.auditServiceAccount(ctx, actorID, "service_account.updated", cur.ID, map[string]any{
			"name": name, "description_changed": desc != cur.Description,
		})
	}
	return out, nil
}

// SetServiceAccountDisabled disables or re-enables an agent. Disabling
// refuses every key at once: ValidateAPIKey requires the account live.
func (s *Store) SetServiceAccountDisabled(ctx context.Context, orgID int64, publicID string, disabled bool, actorID int64) (serviceaccount.Account, error) {
	if s == nil {
		return serviceaccount.Account{}, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := getServiceAccount(ctx, tx, orgID, publicID, true)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE service_accounts
SET disabled_at = CASE WHEN $2 THEN COALESCE(disabled_at, now()) ELSE NULL END, updated_at = now()
WHERE id = $1`, cur.ID, disabled); err != nil {
		return serviceaccount.Account{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE users SET disabled_at = CASE WHEN $2 THEN COALESCE(disabled_at, now()) ELSE NULL END,
  disabled_source = CASE WHEN $2 THEN disabled_source END, updated_at = now()
WHERE id = $1 AND principal_kind = 'service'`, cur.PrincipalUserID, disabled); err != nil {
		return serviceaccount.Account{}, err
	}
	out, err := getServiceAccount(ctx, tx, orgID, publicID, false)
	if err != nil {
		return serviceaccount.Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return serviceaccount.Account{}, err
	}
	action := "service_account.enabled"
	if disabled {
		action = "service_account.disabled"
	}
	s.auditServiceAccount(ctx, actorID, action, cur.ID, nil)
	return out, nil
}

// DeleteServiceAccount revokes every key and soft-deletes the agent. The
// backing principal stays (disabled) so usage history keeps resolving.
func (s *Store) DeleteServiceAccount(ctx context.Context, orgID int64, publicID string, actorID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := getServiceAccount(ctx, tx, orgID, publicID, true)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE api_keys SET revoked_at = now(), updated_at = now()
WHERE service_account_id = $1 AND revoked_at IS NULL`, cur.ID)
	if err != nil {
		return err
	}
	revoked, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `
UPDATE service_accounts SET deleted_at = now(), disabled_at = COALESCE(disabled_at, now()), updated_at = now()
WHERE id = $1`, cur.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE users SET disabled_at = COALESCE(disabled_at, now()), updated_at = now()
WHERE id = $1 AND principal_kind = 'service'`, cur.PrincipalUserID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.auditServiceAccount(ctx, actorID, "service_account.deleted", cur.ID, map[string]any{"name": cur.Name, "keys_revoked": revoked})
	return nil
}

// ListServiceAccountKeys returns every key an agent has held, newest first.
func (s *Store) ListServiceAccountKeys(ctx context.Context, accountID int64) ([]apikey.Key, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+apiKeyColumns+`
FROM api_keys
WHERE service_account_id = $1
ORDER BY created_at DESC
LIMIT 100`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list agent keys: %w", err)
	}
	defer rows.Close()
	var out []apikey.Key
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// CreateServiceAccountKey mints one more key for an existing agent.
func (s *Store) CreateServiceAccountKey(ctx context.Context, key apikey.Key) (apikey.Key, error) {
	if s == nil {
		return apikey.Key{}, ErrNoCredential
	}
	if key.ServiceAccountID <= 0 {
		return apikey.Key{}, apikey.ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return apikey.Key{}, err
	}
	defer func() { _ = tx.Rollback() }()
	created, err := insertAPIKey(ctx, tx, key)
	if err != nil {
		return apikey.Key{}, err
	}
	if err := tx.Commit(); err != nil {
		return apikey.Key{}, err
	}
	s.auditServiceAccount(ctx, key.ActorUserID, "service_account.key_created", key.ServiceAccountID, map[string]any{
		"key_id": created.ID, "key_name": created.Name, "expires_at": created.ExpiresAt,
	})
	return created, nil
}

// RevokeServiceAccountKey revokes one key of one agent.
func (s *Store) RevokeServiceAccountKey(ctx context.Context, accountID int64, keyID string, actorID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	var name string
	err := s.db.QueryRowContext(ctx, `
UPDATE api_keys SET revoked_at = now(), updated_at = now()
WHERE id::text = $2 AND service_account_id = $1 AND revoked_at IS NULL
RETURNING name`, accountID, strings.TrimSpace(keyID)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return serviceaccount.ErrKeyNotFound
	}
	if err != nil {
		return err
	}
	s.auditServiceAccount(ctx, actorID, "service_account.key_revoked", accountID, map[string]any{"key_id": keyID, "key_name": name})
	return nil
}

// ListServiceAccountActivity returns an agent's audit trail, newest first.
func (s *Store) ListServiceAccountActivity(ctx context.Context, accountID int64) ([]ServiceAccountEvent, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT l.occurred_at, l.action, COALESCE(l.actor_id, 0), COALESCE(NULLIF(u.name, ''), u.email, ''), COALESCE(l.after, 'null'::jsonb)
FROM rbac_audit_log l
LEFT JOIN users u ON u.id = l.actor_id
WHERE l.target_kind = $1 AND l.target_id = $2
ORDER BY l.occurred_at DESC, l.id DESC
LIMIT 100`, auditTargetServiceAccount, accountID)
	if err != nil {
		return nil, fmt.Errorf("list agent activity: %w", err)
	}
	defer rows.Close()
	var out []ServiceAccountEvent
	for rows.Next() {
		var e ServiceAccountEvent
		var detail []byte
		if err := rows.Scan(&e.OccurredAt, &e.Action, &e.ActorID, &e.ActorName, &detail); err != nil {
			return nil, err
		}
		if string(detail) != "null" {
			e.Detail = detail
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// IsServiceAccountKey reports whether rawKey is a live agent key. The auth
// dispatcher uses it to keep agent keys off account routes without a full
// credential validation (and its last_used_at write) on every such request.
func (s *Store) IsServiceAccountKey(ctx context.Context, rawKey string) (bool, error) {
	if s == nil {
		return false, nil
	}
	rawKey = strings.TrimSpace(rawKey)
	if !looksLikeAPIKey(rawKey) {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM api_keys WHERE hash = $1 AND service_account_id IS NOT NULL)`, hashAPIKey(rawKey)).Scan(&ok)
	return ok, err
}

func (s *Store) auditServiceAccount(ctx context.Context, actorID int64, action string, accountID int64, after map[string]any) {
	entry := auditEntry{Action: action, TargetKind: auditTargetServiceAccount, TargetID: accountID}
	if actorID > 0 {
		entry.ActorID = &actorID
	}
	if after != nil {
		entry.After = jsonObject(after)
	}
	s.recordAudit(ctx, entry)
}
