package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/mcpgrant"
)

// A service token belongs to its organization and acts as the
// organization's MCP principal. It is live only while that principal and the
// organization are live and the organization has MCP enabled.
const mcpServiceLiveJoins = `
 JOIN organizations o ON o.id = t.organization_id
 JOIN mcp_organization_settings ms ON ms.organization_id = t.organization_id
 JOIN users u ON u.id = ms.principal_user_id`

const mcpServiceLiveWhere = `ms.enabled AND u.principal_kind = 'service' AND u.issuer = '` + mcpgrant.OrganizationPrincipalIssuer + `'
 AND u.deleted_at IS NULL AND u.disabled_at IS NULL
 AND o.deleted_at IS NULL AND o.archived_at IS NULL`

//nolint:gosec // G101: SQL column list, not a credential
const mcpServiceTokenColumns = `t.id::text, COALESCE(ms.principal_user_id, 0),
 t.organization_id, t.name, t.scopes, COALESCE(t.created_by, 0), COALESCE(NULLIF(cu.name, ''), cu.email, ''),
 t.created_at, t.expires_at, t.revoked_at, t.last_used_at, COALESCE(t.application_id, '')`

func scanMCPServiceToken(row interface{ Scan(...any) error }) (mcpgrant.ServiceToken, error) {
	var token mcpgrant.ServiceToken
	var scopes []byte
	if err := row.Scan(&token.ID, &token.PrincipalUserID,
		&token.OrganizationID, &token.Name, &scopes, &token.CreatedBy, &token.CreatedByName,
		&token.CreatedAt, &token.ExpiresAt, &token.RevokedAt, &token.LastUsedAt, &token.ApplicationID); err != nil {
		return token, err
	}
	if err := json.Unmarshal(scopes, &token.Scopes); err != nil {
		return token, fmt.Errorf("decode MCP token scopes: %w", err)
	}
	return token, nil
}

// CreateMCPServiceToken issues one token to a live organization with MCP
// enabled. It serializes on the organization row with the MCP switch and the
// active-token cap, so disabling MCP cannot race a token created from an
// earlier enabled snapshot. The organization's MCP principal is created with
// its first token.
func (s *Store) CreateMCPServiceToken(ctx context.Context, token mcpgrant.ServiceToken) (mcpgrant.ServiceToken, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, mcpReadCommitted)
	if err != nil {
		return token, fmt.Errorf("begin MCP token creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Lock the organization in its own statement, then read the switch in a
	// fresh one: a statement that waits for the lock keeps its snapshot, so a
	// first settings row that a disable inserted while holding the lock would
	// stay invisible to it. FOR NO KEY UPDATE still serializes with the
	// switch (FOR UPDATE) and grant creation, while staying compatible with
	// the key-share lock a first identity-domain or legacy-email settings row
	// takes on the organization through its foreign key, so the two
	// first-row writers cannot deadlock.
	var publicID string
	err = tx.QueryRowContext(ctx, `SELECT o.public_id FROM organizations o
 WHERE o.id = $1 AND o.deleted_at IS NULL AND o.archived_at IS NULL
 FOR NO KEY UPDATE OF o`, token.OrganizationID).Scan(&publicID)
	if errors.Is(err, sql.ErrNoRows) {
		return token, mcpgrant.ErrForbidden
	}
	if err != nil {
		return token, fmt.Errorf("lock MCP token organization: %w", err)
	}
	var enabled, settingsRow bool
	var principalID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT `+mcpEnabledWhere+`, ms.organization_id IS NOT NULL, ms.principal_user_id
 FROM organizations o LEFT JOIN mcp_organization_settings ms ON ms.organization_id = o.id
 WHERE o.id = $1`, token.OrganizationID).Scan(&enabled, &settingsRow, &principalID); err != nil {
		return token, fmt.Errorf("read MCP token organization settings: %w", err)
	}
	if !enabled {
		return token, mcpgrant.ErrDisabled
	}
	if !settingsRow {
		// A personal organization is on by default with no settings row; the
		// token's principal is linked through that row, so write the default
		// down. The organization lock above serializes this with the switch.
		// A first row another setting wrote meanwhile takes the same
		// default (mcpDefaultEnabled); only the switch, which this lock
		// excludes, writes enabled = false.
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_organization_settings (organization_id, enabled, updated_by)
 VALUES ($1, true, NULLIF($2, 0)) ON CONFLICT (organization_id) DO NOTHING`, token.OrganizationID, token.CreatedBy); err != nil {
			return token, fmt.Errorf("record default organization MCP settings: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT enabled, principal_user_id FROM mcp_organization_settings WHERE organization_id = $1`, token.OrganizationID).Scan(&enabled, &principalID); err != nil {
			return token, fmt.Errorf("read default organization MCP settings: %w", err)
		}
		if !enabled {
			return token, mcpgrant.ErrDisabled
		}
	}
	if token.ApplicationID != "" {
		// The organization lock serializes issuance with application disable;
		// check after acquiring it so no new token survives that revocation.
		var applicationEnabled bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organization_applications
 WHERE organization_id = $1 AND application_id = $2)`, token.OrganizationID, token.ApplicationID).Scan(&applicationEnabled); err != nil {
			return token, fmt.Errorf("check MCP token application: %w", err)
		}
		if !applicationEnabled {
			return token, mcpgrant.ErrForbidden
		}
	}
	if !principalID.Valid {
		// One principal per organization, keyed by its public id: the unique
		// (issuer, subject) makes a retry find the same row.
		if err := tx.QueryRowContext(ctx, `INSERT INTO users (auth_provider, issuer, subject, name, principal_kind, active_organization_id)
 VALUES ('service_account', $1, $2, 'Organization MCP', 'service', $3)
 ON CONFLICT (issuer, subject) DO UPDATE SET updated_at = users.updated_at
 RETURNING id`, mcpgrant.OrganizationPrincipalIssuer, publicID, token.OrganizationID).Scan(&principalID); err != nil {
			return token, fmt.Errorf("create organization MCP principal: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_organization_settings SET principal_user_id = $2 WHERE organization_id = $1`, token.OrganizationID, principalID); err != nil {
			return token, fmt.Errorf("link organization MCP principal: %w", err)
		}
	}
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_service_tokens
 WHERE organization_id = $1 AND revoked_at IS NULL AND expires_at > $2`, token.OrganizationID, token.CreatedAt).Scan(&active); err != nil {
		return token, fmt.Errorf("count MCP tokens: %w", err)
	}
	if active >= mcpgrant.MaxActiveServiceTokens {
		return token, mcpgrant.ErrServiceTokenLimit
	}
	scopes, err := json.Marshal(token.Scopes)
	if err != nil {
		return token, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_service_tokens
 (id, organization_id, name, scopes, token_hash, created_by, created_at, expires_at, application_id)
 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''))`,
		token.ID, token.OrganizationID, token.Name, scopes, token.TokenHash, token.CreatedBy, token.CreatedAt, token.ExpiresAt, token.ApplicationID); err != nil {
		return token, fmt.Errorf("create MCP token: %w", err)
	}
	created, err := scanMCPServiceToken(tx.QueryRowContext(ctx, `SELECT `+mcpServiceTokenColumns+`
 FROM mcp_service_tokens t LEFT JOIN mcp_organization_settings ms ON ms.organization_id = t.organization_id
 LEFT JOIN users cu ON cu.id = t.created_by
 WHERE t.id = $1`, token.ID))
	if err != nil {
		return token, fmt.Errorf("read created MCP token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return token, fmt.Errorf("commit MCP token: %w", err)
	}
	s.auditMCPServiceToken(ctx, token.CreatedBy, "mcp.service_token_created", token.OrganizationID, map[string]any{
		"token_id": created.ID, "token_name": created.Name, "scopes": created.Scopes, "expires_at": created.ExpiresAt, "application_id": created.ApplicationID,
	})
	return created, nil
}

// ListMCPServiceTokens lists an organization's tokens, live ones first, then
// newest first.
func (s *Store) ListMCPServiceTokens(ctx context.Context, organizationID int64) ([]mcpgrant.ServiceToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mcpServiceTokenColumns+`
 FROM mcp_service_tokens t LEFT JOIN mcp_organization_settings ms ON ms.organization_id = t.organization_id
 LEFT JOIN users cu ON cu.id = t.created_by
 WHERE t.organization_id = $1
 ORDER BY (t.revoked_at IS NULL AND t.expires_at > now()) DESC, t.created_at DESC LIMIT 100`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list MCP tokens: %w", err)
	}
	defer rows.Close()
	tokens := make([]mcpgrant.ServiceToken, 0)
	for rows.Next() {
		token, err := scanMCPServiceToken(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

func (s *Store) RevokeMCPServiceToken(ctx context.Context, organizationID int64, tokenID string, actorID int64) error {
	var name string
	err := s.db.QueryRowContext(ctx, `UPDATE mcp_service_tokens SET revoked_at = now()
 WHERE id::text = $1 AND organization_id = $2 AND revoked_at IS NULL
 RETURNING name`, tokenID, organizationID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.ErrServiceTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("revoke MCP token: %w", err)
	}
	s.auditMCPServiceToken(ctx, actorID, "mcp.service_token_revoked", organizationID, map[string]any{"token_id": tokenID, "token_name": name})
	return nil
}

// auditMCPServiceToken records a token change on its organization.
func (s *Store) auditMCPServiceToken(ctx context.Context, actorID int64, action string, organizationID int64, after map[string]any) {
	entry := auditEntry{Action: action, TargetKind: "org", TargetID: organizationID, After: jsonObject(after)}
	if actorID > 0 {
		entry.ActorID = &actorID
	}
	s.recordAudit(ctx, entry)
}

// ResolveMCPServiceToken answers a live token by hash, or ErrInvalidGrant.
func (s *Store) ResolveMCPServiceToken(ctx context.Context, hash string, now time.Time) (mcpgrant.ServiceIdentity, error) {
	token, err := scanMCPServiceToken(s.db.QueryRowContext(ctx, `SELECT `+mcpServiceTokenColumns+`
 FROM mcp_service_tokens t `+mcpServiceLiveJoins+` LEFT JOIN users cu ON cu.id = t.created_by
 WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > $2
 AND (t.application_id IS NULL OR EXISTS (SELECT 1 FROM organization_applications oa
      WHERE oa.organization_id = t.organization_id AND oa.application_id = t.application_id))
 AND `+mcpServiceLiveWhere, hash, now))
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.ServiceIdentity{}, mcpgrant.ErrInvalidGrant
	}
	if err != nil {
		return mcpgrant.ServiceIdentity{}, fmt.Errorf("resolve MCP token: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE mcp_service_tokens SET last_used_at = $2
 WHERE id::text = $1 AND (last_used_at IS NULL OR last_used_at < $2::timestamptz - interval '1 minute')`, token.ID, now); err != nil {
		return mcpgrant.ServiceIdentity{}, fmt.Errorf("record MCP token use: %w", err)
	}
	return mcpgrant.ServiceIdentity{Token: token}, nil
}

// ResolveMCPServiceMember answers the one live member of an organization an
// email names — a human with a verified email and an active membership, as a
// person's own grant requires — or ErrServiceMember. The exact address wins.
// Without one, and when the address's domain is one of the organization's
// identity domains, the same local part on its other identity domains may
// name the member, but only if exactly one live member answers: two would
// make the choice a guess.
func (s *Store) ResolveMCPServiceMember(ctx context.Context, organizationID int64, email string) (mcpgrant.ServiceMember, error) {
	var encoded []byte
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT identity_domains FROM mcp_organization_settings WHERE organization_id = $1), '[]'::jsonb)`, organizationID).Scan(&encoded); err != nil {
		return mcpgrant.ServiceMember{}, fmt.Errorf("read identity domains: %w", err)
	}
	var domains []string
	if err := json.Unmarshal(encoded, &domains); err != nil {
		return mcpgrant.ServiceMember{}, fmt.Errorf("decode identity domains: %w", err)
	}
	candidates := mcpgrant.IdentityCandidates(email, domains)
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.email, u.subject FROM users u
 JOIN memberships m ON m.user_id = u.id JOIN organizations o ON o.id = m.organization_id
 WHERE o.id = $1 AND lower(u.email) = ANY($2) AND `+mcpLiveWhere+` LIMIT 12`, organizationID, candidates)
	if err != nil {
		return mcpgrant.ServiceMember{}, fmt.Errorf("resolve MCP member: %w", err)
	}
	defer rows.Close()
	var exact, others []mcpgrant.ServiceMember
	for rows.Next() {
		var member mcpgrant.ServiceMember
		if err := rows.Scan(&member.UserID, &member.Email, &member.Subject); err != nil {
			return mcpgrant.ServiceMember{}, fmt.Errorf("scan MCP member: %w", err)
		}
		if strings.EqualFold(member.Email, email) {
			exact = append(exact, member)
		} else {
			others = append(others, member)
		}
	}
	if err := rows.Err(); err != nil {
		return mcpgrant.ServiceMember{}, fmt.Errorf("resolve MCP member: %w", err)
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) == 0 && len(others) == 1:
		return others[0], nil
	}
	return mcpgrant.ServiceMember{}, mcpgrant.ErrServiceMember
}

// MCPLegacyEmailActor reports whether the organization still lets a service
// token act for a member named by email.
func (s *Store) MCPLegacyEmailActor(ctx context.Context, organizationID int64) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT legacy_email_actor FROM mcp_organization_settings WHERE organization_id = $1), false)`, organizationID).Scan(&on)
	if err != nil {
		return false, fmt.Errorf("read legacy email actor: %w", err)
	}
	return on, nil
}
