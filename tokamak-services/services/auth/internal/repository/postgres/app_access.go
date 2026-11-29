package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/mcpgrant"
)

// Connected applications: enablement, directory tokens,
// delegations, the member snapshot and the change feed.

// rolesSubquery is a person's live role codes in one organization, at org
// or team scope.
const rolesSubquery = `COALESCE((SELECT jsonb_agg(DISTINCT a.role_code ORDER BY a.role_code) FROM rbac_assignments a
 WHERE a.principal_kind = 'user' AND a.principal_id = u.id::text AND a.organization_id = o.id
 AND a.role_code IS NOT NULL AND (a.expires_at IS NULL OR a.expires_at > now())), '[]'::jsonb)`

// EligibilityFacts answers, for one person, every organization they are an
// active member of, or only orgPublicID when it is set. An organization the
// person is not a member of comes back without a membership, so the caller
// cannot tell it from one that does not exist.
func (s *Store) EligibilityFacts(ctx context.Context, userID int64, applicationID, orgPublicID string) ([]appaccess.OrganizationFacts, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT o.id, o.public_id, o.name, o.is_personal, (o.archived_at IS NOT NULL OR o.deleted_at IS NOT NULL),
       m.id, m.role_name, `+rolesSubquery+`,
       EXISTS (SELECT 1 FROM organization_applications oa WHERE oa.organization_id = o.id AND oa.application_id = $2)
FROM memberships m
JOIN organizations o ON o.id = m.organization_id
JOIN users u ON u.id = m.user_id
WHERE m.user_id = $1 AND m.status = 'active' AND m.deleted_at IS NULL
  AND u.deleted_at IS NULL AND u.disabled_at IS NULL
  AND ($3 = '' OR o.public_id = $3)
ORDER BY o.name, o.id`, userID, applicationID, orgPublicID)
	if err != nil {
		return nil, fmt.Errorf("read eligibility facts: %w", err)
	}
	defer rows.Close()
	var out []appaccess.OrganizationFacts
	for rows.Next() {
		var f appaccess.OrganizationFacts
		var roles []byte
		if err := rows.Scan(&f.OrganizationID, &f.OrganizationPub, &f.OrganizationName, &f.Personal, &f.Archived,
			&f.MembershipID, &f.Role, &roles, &f.ApplicationOn); err != nil {
			return nil, fmt.Errorf("scan eligibility facts: %w", err)
		}
		if err := json.Unmarshal(roles, &f.Roles); err != nil {
			return nil, fmt.Errorf("decode roles: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UserAccountState is a person's account state: active, suspended or
// deleted. found is false for an unknown (issuer, subject).
func (s *Store) UserAccountState(ctx context.Context, issuer, subject string) (userID int64, publicID, state string, found bool, err error) {
	var disabled, deleted bool
	err = s.db.QueryRowContext(ctx, `SELECT id, public_id, disabled_at IS NOT NULL, deleted_at IS NOT NULL
 FROM users WHERE issuer = $1 AND subject = $2`, issuer, subject).Scan(&userID, &publicID, &disabled, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", false, nil
	}
	if err != nil {
		return 0, "", "", false, fmt.Errorf("read account state: %w", err)
	}
	switch {
	case deleted:
		state = "deleted"
	case disabled:
		state = "suspended"
	default:
		state = "active"
	}
	return userID, publicID, state, true, nil
}

// OrganizationApplications lists the applications enabled in an organization.
func (s *Store) OrganizationApplications(ctx context.Context, organizationID int64) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT application_id, enabled_at FROM organization_applications WHERE organization_id = $1`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list organization applications: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// ApplicationEnabled reports whether a live organization has the application on.
func (s *Store) ApplicationEnabled(ctx context.Context, organizationID int64, applicationID string) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organization_applications oa JOIN organizations o ON o.id = oa.organization_id
 WHERE oa.organization_id = $1 AND oa.application_id = $2 AND o.archived_at IS NULL AND o.deleted_at IS NULL)`, organizationID, applicationID).Scan(&on)
	if err != nil {
		return false, fmt.Errorf("read application enablement: %w", err)
	}
	return on, nil
}

// SetApplicationEnabled turns an application on or off for an organization.
// Turning it off revokes the organization's directory and application-bound
// MCP tokens and its members' delegations in the same transaction, so nothing issued
// under the old enablement outlives it.
func (s *Store) SetApplicationEnabled(ctx context.Context, organizationID int64, applicationID string, enabled bool, actorID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin application enablement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT archived_at IS NULL AND deleted_at IS NULL FROM organizations WHERE id = $1 FOR UPDATE`, organizationID).Scan(&live); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrNotFound
		}
		return fmt.Errorf("lock organization: %w", err)
	}
	if !live {
		return appaccess.ErrForbidden
	}
	var changed int64
	if enabled {
		res, err := tx.ExecContext(ctx, `INSERT INTO organization_applications (organization_id, application_id, enabled_by)
 VALUES ($1, $2, NULLIF($3, 0)) ON CONFLICT DO NOTHING`, organizationID, applicationID, actorID)
		if err != nil {
			return fmt.Errorf("enable application: %w", err)
		}
		changed, _ = res.RowsAffected()
	} else {
		res, err := tx.ExecContext(ctx, `DELETE FROM organization_applications WHERE organization_id = $1 AND application_id = $2`, organizationID, applicationID)
		if err != nil {
			return fmt.Errorf("disable application: %w", err)
		}
		changed, _ = res.RowsAffected()
		if _, err := tx.ExecContext(ctx, `UPDATE directory_tokens SET revoked_at = now()
 WHERE organization_id = $1 AND application_id = $2 AND revoked_at IS NULL`, organizationID, applicationID); err != nil {
			return fmt.Errorf("revoke directory tokens: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_service_tokens SET revoked_at = now()
 WHERE organization_id = $1 AND application_id = $2 AND revoked_at IS NULL`, organizationID, applicationID); err != nil {
			return fmt.Errorf("revoke application MCP tokens: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE application_delegations SET revoked_at = now()
 WHERE organization_id = $1 AND application_id = $2 AND revoked_at IS NULL`, organizationID, applicationID); err != nil {
			return fmt.Errorf("revoke delegations: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit application enablement: %w", err)
	}
	if changed > 0 {
		action := "application.disabled"
		if enabled {
			action = "application.enabled"
		}
		s.auditApplication(ctx, actorID, action, organizationID, map[string]any{"application_id": applicationID})
	}
	return nil
}

func (s *Store) auditApplication(ctx context.Context, actorID int64, action string, organizationID int64, after map[string]any) {
	entry := auditEntry{Action: action, TargetKind: "org", TargetID: organizationID, After: jsonObject(after)}
	if actorID > 0 {
		entry.ActorID = &actorID
	}
	s.recordAudit(ctx, entry)
}

//nolint:gosec // G101: SQL column list, not a credential
const directoryTokenColumns = `t.id::text, t.organization_id, t.application_id, t.name, COALESCE(t.created_by, 0),
 COALESCE(NULLIF(cu.name, ''), cu.email, ''), t.created_at, t.expires_at, t.revoked_at, t.last_used_at`

func scanDirectoryToken(row interface{ Scan(...any) error }) (appaccess.DirectoryToken, error) {
	var t appaccess.DirectoryToken
	err := row.Scan(&t.ID, &t.OrganizationID, &t.ApplicationID, &t.Name, &t.CreatedBy, &t.CreatedByName,
		&t.CreatedAt, &t.ExpiresAt, &t.RevokedAt, &t.LastUsedAt)
	t.Status = appaccess.CredentialStatus(t.RevokedAt, t.ExpiresAt, time.Now())
	return t, err
}

// lockApplicationOrganization takes the organization row lock that
// enablement changes hold, then reads the enablement in a statement of its
// own. Under READ COMMITTED a statement keeps the snapshot it started with
// while it waits for a lock, and a disable only locks the organization row
// (it does not update it), so a check made in the locking statement would
// still see the application enabled after the disable and its revocation
// sweep committed. ErrNotFound for an archived or missing organization.
func lockApplicationOrganization(ctx context.Context, tx *sql.Tx, organizationID int64, applicationID string) (bool, error) {
	var locked int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM organizations WHERE id = $1 AND archived_at IS NULL AND deleted_at IS NULL FOR UPDATE`,
		organizationID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, appaccess.ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("lock application organization: %w", err)
	}
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organization_applications WHERE organization_id = $1 AND application_id = $2)`,
		organizationID, applicationID).Scan(&enabled); err != nil {
		return false, fmt.Errorf("read application enablement: %w", err)
	}
	return enabled, nil
}

// CreateDirectoryToken issues a token while the application is enabled,
// serialized on the organization row with the enablement and the cap.
func (s *Store) CreateDirectoryToken(ctx context.Context, token appaccess.DirectoryToken) (appaccess.DirectoryToken, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return token, fmt.Errorf("begin directory token: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	enabled, err := lockApplicationOrganization(ctx, tx, token.OrganizationID, token.ApplicationID)
	if err != nil {
		return token, err
	}
	if !enabled {
		return token, appaccess.ErrNotEnabled
	}
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM directory_tokens WHERE organization_id = $1 AND application_id = $2
 AND revoked_at IS NULL AND expires_at > $3`, token.OrganizationID, token.ApplicationID, token.CreatedAt).Scan(&active); err != nil {
		return token, fmt.Errorf("count directory tokens: %w", err)
	}
	if active >= appaccess.MaxActiveDirectoryTokens {
		return token, appaccess.ErrTokenLimit
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO directory_tokens (id, organization_id, application_id, name, token_hash, created_by, created_at, expires_at)
 VALUES ($1, $2, $3, $4, $5, NULLIF($6, 0), $7, $8)`, token.ID, token.OrganizationID, token.ApplicationID, token.Name, token.TokenHash,
		token.CreatedBy, token.CreatedAt, token.ExpiresAt); err != nil {
		return token, fmt.Errorf("create directory token: %w", err)
	}
	created, err := scanDirectoryToken(tx.QueryRowContext(ctx, `SELECT `+directoryTokenColumns+` FROM directory_tokens t
 LEFT JOIN users cu ON cu.id = t.created_by WHERE t.id = $1`, token.ID))
	if err != nil {
		return token, fmt.Errorf("read directory token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return token, fmt.Errorf("commit directory token: %w", err)
	}
	s.auditApplication(ctx, token.CreatedBy, "application.directory_token_created", token.OrganizationID, map[string]any{
		"token_id": created.ID, "application_id": created.ApplicationID, "token_name": created.Name, "expires_at": created.ExpiresAt,
	})
	return created, nil
}

func (s *Store) ListDirectoryTokens(ctx context.Context, organizationID int64) ([]appaccess.DirectoryToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+directoryTokenColumns+` FROM directory_tokens t
 LEFT JOIN users cu ON cu.id = t.created_by WHERE t.organization_id = $1
 ORDER BY (t.revoked_at IS NULL AND t.expires_at > now()) DESC, t.created_at DESC LIMIT 100`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list directory tokens: %w", err)
	}
	defer rows.Close()
	out := []appaccess.DirectoryToken{}
	for rows.Next() {
		t, err := scanDirectoryToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) RevokeDirectoryToken(ctx context.Context, organizationID int64, tokenID string, actorID int64) error {
	var name string
	err := s.db.QueryRowContext(ctx, `UPDATE directory_tokens SET revoked_at = now()
 WHERE id::text = $1 AND organization_id = $2 AND revoked_at IS NULL RETURNING name`, tokenID, organizationID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return appaccess.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("revoke directory token: %w", err)
	}
	s.auditApplication(ctx, actorID, "application.directory_token_revoked", organizationID, map[string]any{"token_id": tokenID, "token_name": name})
	return nil
}

// ResolveDirectoryToken answers a live token whose application is still
// enabled in a live organization, or ErrForbidden.
func (s *Store) ResolveDirectoryToken(ctx context.Context, hash string, now time.Time) (appaccess.DirectoryToken, string, error) {
	var orgPublic string
	var t appaccess.DirectoryToken
	err := s.db.QueryRowContext(ctx, `SELECT t.id::text, t.organization_id, t.application_id, t.name, t.created_at, t.expires_at, o.public_id
 FROM directory_tokens t
 JOIN organizations o ON o.id = t.organization_id AND o.archived_at IS NULL AND o.deleted_at IS NULL
 JOIN organization_applications oa ON oa.organization_id = t.organization_id AND oa.application_id = t.application_id
 WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > $2`, hash, now).Scan(
		&t.ID, &t.OrganizationID, &t.ApplicationID, &t.Name, &t.CreatedAt, &t.ExpiresAt, &orgPublic)
	if errors.Is(err, sql.ErrNoRows) {
		return t, "", appaccess.ErrForbidden
	}
	if err != nil {
		return t, "", fmt.Errorf("resolve directory token: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE directory_tokens SET last_used_at = $2
 WHERE id::text = $1 AND (last_used_at IS NULL OR last_used_at < $2::timestamptz - interval '1 minute')`, t.ID, now); err != nil {
		return t, "", fmt.Errorf("record directory token use: %w", err)
	}
	t.Status = "active"
	return t, orgPublic, nil
}

const delegationColumns = `d.id::text, d.organization_id, o.public_id, d.user_id, d.application_id, d.scopes, d.created_at, d.expires_at, d.revoked_at`

func scanDelegation(row interface{ Scan(...any) error }) (appaccess.Delegation, error) {
	var d appaccess.Delegation
	var scopes []byte
	if err := row.Scan(&d.ID, &d.OrganizationID, &d.Organization, &d.UserID, &d.ApplicationID, &scopes, &d.CreatedAt, &d.ExpiresAt, &d.RevokedAt); err != nil {
		return d, err
	}
	if err := json.Unmarshal(scopes, &d.Scopes); err != nil {
		return d, fmt.Errorf("decode delegation scopes: %w", err)
	}
	d.Status = appaccess.CredentialStatus(d.RevokedAt, d.ExpiresAt, time.Now())
	return d, nil
}

// CreateDelegation records a member's consent, replacing their live one for
// the same organization and application. The application must be enabled,
// checked under the organization lock (lockApplicationOrganization), and the
// person an active member, checked while holding their membership row: a
// removal then waits for this consent to commit and its trigger revokes it,
// or commits first and this check sees the person gone.
func (s *Store) CreateDelegation(ctx context.Context, d appaccess.Delegation) (appaccess.Delegation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return d, fmt.Errorf("begin delegation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	enabled, err := lockApplicationOrganization(ctx, tx, d.OrganizationID, d.ApplicationID)
	if errors.Is(err, appaccess.ErrNotFound) {
		return d, appaccess.ErrNotMember
	}
	if err != nil {
		return d, err
	}
	var member int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
 WHERE m.organization_id = $1 AND m.user_id = $2 AND m.status = 'active' AND m.deleted_at IS NULL
   AND u.deleted_at IS NULL AND u.disabled_at IS NULL
 FOR SHARE OF m`, d.OrganizationID, d.UserID).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		return d, appaccess.ErrNotMember
	}
	if err != nil {
		return d, fmt.Errorf("lock delegation membership: %w", err)
	}
	if !enabled {
		return d, appaccess.ErrNotEnabled
	}
	if _, err := tx.ExecContext(ctx, `UPDATE application_delegations SET revoked_at = now()
 WHERE organization_id = $1 AND user_id = $2 AND application_id = $3 AND revoked_at IS NULL`, d.OrganizationID, d.UserID, d.ApplicationID); err != nil {
		return d, fmt.Errorf("replace delegation: %w", err)
	}
	scopes, err := json.Marshal(d.Scopes)
	if err != nil {
		return d, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO application_delegations (id, organization_id, user_id, application_id, scopes, created_at, expires_at)
 VALUES ($1, $2, $3, $4, $5, $6, $7)`, d.ID, d.OrganizationID, d.UserID, d.ApplicationID, scopes, d.CreatedAt, d.ExpiresAt); err != nil {
		return d, fmt.Errorf("create delegation: %w", err)
	}
	created, err := scanDelegation(tx.QueryRowContext(ctx, `SELECT `+delegationColumns+` FROM application_delegations d
 JOIN organizations o ON o.id = d.organization_id WHERE d.id = $1`, d.ID))
	if err != nil {
		return d, fmt.Errorf("read delegation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return d, fmt.Errorf("commit delegation: %w", err)
	}
	s.auditApplication(ctx, d.UserID, "application.delegation_granted", d.OrganizationID, map[string]any{
		"delegation_id": created.ID, "application_id": created.ApplicationID, "scopes": created.Scopes, "expires_at": created.ExpiresAt,
	})
	return created, nil
}

// ListDelegations lists a person's delegations, live first.
func (s *Store) ListDelegations(ctx context.Context, userID int64) ([]appaccess.Delegation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+delegationColumns+` FROM application_delegations d
 JOIN organizations o ON o.id = d.organization_id WHERE d.user_id = $1
 ORDER BY (d.revoked_at IS NULL AND d.expires_at > now()) DESC, d.created_at DESC LIMIT 100`, userID)
	if err != nil {
		return nil, fmt.Errorf("list delegations: %w", err)
	}
	defer rows.Close()
	out := []appaccess.Delegation{}
	for rows.Next() {
		d, err := scanDelegation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevokeDelegation revokes one of the caller's own delegations.
func (s *Store) RevokeDelegation(ctx context.Context, userID int64, delegationID string) error {
	var orgID int64
	var app string
	err := s.db.QueryRowContext(ctx, `UPDATE application_delegations SET revoked_at = now()
 WHERE id::text = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING organization_id, application_id`, delegationID, userID).Scan(&orgID, &app)
	if errors.Is(err, sql.ErrNoRows) {
		return appaccess.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("revoke delegation: %w", err)
	}
	s.auditApplication(ctx, userID, "application.delegation_revoked", orgID, map[string]any{"delegation_id": delegationID, "application_id": app})
	return nil
}

// ResolveDelegatedMember answers the member a token may act for: a live,
// verified, active member of the organization, holding a live delegation to
// the application, which the organization still has enabled. Anything else
// is mcpgrant.ErrDelegation.
func (s *Store) ResolveDelegatedMember(ctx context.Context, organizationID int64, applicationID, userPublicID string, now time.Time) (mcpgrant.DelegatedMember, error) {
	var m mcpgrant.DelegatedMember
	var scopes []byte
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.public_id, u.email, u.subject, d.id::text, d.scopes
 FROM application_delegations d
 JOIN users u ON u.id = d.user_id
 JOIN memberships m ON m.user_id = u.id AND m.organization_id = d.organization_id
 JOIN organizations o ON o.id = d.organization_id
 JOIN organization_applications oa ON oa.organization_id = d.organization_id AND oa.application_id = d.application_id
 WHERE d.organization_id = $1 AND d.application_id = $2 AND u.public_id = $3
   AND d.revoked_at IS NULL AND d.expires_at > $4
   AND `+mcpLiveWhere, organizationID, applicationID, userPublicID, now).Scan(&m.UserID, &m.PublicID, &m.Email, &m.Subject, &m.DelegationID, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return m, mcpgrant.ErrDelegation
	}
	if err != nil {
		return m, fmt.Errorf("resolve delegated member: %w", err)
	}
	if err := json.Unmarshal(scopes, &m.Scopes); err != nil {
		return m, fmt.Errorf("decode delegation scopes: %w", err)
	}
	return m, nil
}

// ListMembers is one page of an organization's active members, by
// membership id.
func (s *Store) ListMembers(ctx context.Context, organizationID, afterMembershipID int64, limit int) ([]appaccess.Member, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.id, u.public_id, COALESCE(u.email, ''), u.email_verified, COALESCE(u.name, ''), m.role_name, `+rolesSubquery+`,
 CASE WHEN u.deleted_at IS NOT NULL THEN 'deleted' WHEN u.disabled_at IS NOT NULL THEN 'suspended' ELSE 'active' END, m.created_at
 FROM memberships m JOIN users u ON u.id = m.user_id JOIN organizations o ON o.id = m.organization_id
 WHERE m.organization_id = $1 AND m.id > $2 AND m.status = 'active' AND m.deleted_at IS NULL AND u.principal_kind = 'human'
 ORDER BY m.id LIMIT $3`, organizationID, afterMembershipID, limit)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()
	out := []appaccess.Member{}
	for rows.Next() {
		var m appaccess.Member
		var roles []byte
		if err := rows.Scan(&m.MembershipID, &m.UserID, &m.Email, &m.EmailVerified, &m.Name, &m.Role, &roles, &m.AccountState, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		if err := json.Unmarshal(roles, &m.Roles); err != nil {
			return nil, fmt.Errorf("decode roles: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// FeedPosition is the current end of the served change feed: every event of
// a transaction older than the oldest running one. A snapshot read after it
// may already show later changes. Events from this position are invalidation
// notifications, not chronological deltas; consumers must refresh authority.
func (s *Store) FeedPosition(ctx context.Context) (appaccess.Cursor, error) {
	var xmin string
	if err := s.db.QueryRowContext(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text`).Scan(&xmin); err != nil {
		return appaccess.Cursor{}, fmt.Errorf("read feed position: %w", err)
	}
	tx, err := strconv.ParseUint(xmin, 10, 64)
	if err != nil {
		return appaccess.Cursor{}, fmt.Errorf("parse feed position: %w", err)
	}
	return appaccess.Cursor{TxID: tx}, nil
}

// ListEvents is the page of an organization's events after the cursor, from
// finished transactions only. ErrCursorExpired when pruning may have removed
// events the cursor has not seen.
//
// The floor and the page are read by one statement, so from one snapshot:
// either pruning had not committed and the page still holds every event it
// would delete, or it had and the raised floor expires the cursor. Read
// separately, a prune committing between the two could delete unseen events
// and the page would carry the cursor past them.
func (s *Store) ListEvents(ctx context.Context, organizationID int64, orgPublicID string, after appaccess.Cursor, limit int) ([]appaccess.Event, appaccess.Cursor, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.pruned_txid::text, e.id, e.txid::text, e.kind, COALESCE(e.user_public_id, ''), e.data, e.created_at
 FROM identity_event_floor f
 LEFT JOIN LATERAL (
   SELECT id, txid, kind, user_public_id, data, created_at FROM identity_events
   WHERE organization_id = $1 AND (txid, id) > ($2::text::xid8, $3::bigint)
     AND txid < pg_snapshot_xmin(pg_current_snapshot())
   ORDER BY txid, id LIMIT $4) e ON true
 WHERE f.id = 1
 ORDER BY e.txid, e.id`, organizationID, strconv.FormatUint(after.TxID, 10), after.ID, limit)
	if err != nil {
		return nil, after, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()
	out := []appaccess.Event{}
	next := after
	for rows.Next() {
		var floor string
		var id sql.NullInt64
		var tx, kind, user sql.NullString
		var data []byte
		var occurred sql.NullTime
		if err := rows.Scan(&floor, &id, &tx, &kind, &user, &data, &occurred); err != nil {
			return nil, after, fmt.Errorf("scan event: %w", err)
		}
		if pruned, _ := strconv.ParseUint(floor, 10, 64); pruned > 0 && after.TxID <= pruned {
			return nil, after, appaccess.ErrCursorExpired
		}
		if !id.Valid {
			break // the floor's row alone: no events after the cursor
		}
		e := appaccess.Event{ID: id.Int64, Kind: kind.String, UserID: user.String, OccurredAt: occurred.Time}
		if err := json.Unmarshal(data, &e.Data); err != nil {
			return nil, after, fmt.Errorf("decode event: %w", err)
		}
		txid, _ := strconv.ParseUint(tx.String, 10, 64)
		next = appaccess.Cursor{TxID: txid, ID: e.ID}
		e.Cursor = next.String()
		e.Organization = orgPublicID
		out = append(out, e)
	}
	return out, next, rows.Err()
}

// PruneEvents removes events older than the cutoff and raises the floor to
// the newest transaction pruned.
func (s *Store) PruneEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var deleted int64
	var maxTx sql.NullString
	if err := tx.QueryRowContext(ctx, `WITH gone AS (DELETE FROM identity_events WHERE created_at < $1 RETURNING txid)
 SELECT count(*), max(txid::text::numeric)::text FROM gone`, cutoff).Scan(&deleted, &maxTx); err != nil {
		return 0, fmt.Errorf("prune events: %w", err)
	}
	if deleted > 0 && maxTx.Valid {
		if _, err := tx.ExecContext(ctx, `UPDATE identity_event_floor SET pruned_txid = GREATEST(pruned_txid, $1::text::xid8), pruned_at = now() WHERE id = 1`, maxTx.String); err != nil {
			return 0, fmt.Errorf("raise feed floor: %w", err)
		}
	}
	return deleted, tx.Commit()
}

// OrganizationByPublicID resolves an organization's numeric id.
func (s *Store) OrganizationByPublicID(ctx context.Context, publicID string) (int64, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM organizations WHERE public_id = $1`, publicID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("resolve organization: %w", err)
	}
	return id, true, nil
}
