package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tokamak/auth/internal/domain/mcpgrant"
)

const mcpLiveJoins = `
 JOIN users u ON u.id = g.user_id
 JOIN organizations o ON o.id = g.organization_id
 JOIN memberships m ON m.user_id = g.user_id AND m.organization_id = g.organization_id`

const mcpLiveWhere = `u.deleted_at IS NULL AND u.disabled_at IS NULL AND u.principal_kind = 'human'
 AND u.auth_provider <> 'service_account' AND COALESCE(u.email, '') <> '' AND u.email_verified = true
 AND o.deleted_at IS NULL AND o.archived_at IS NULL AND m.status = 'active' AND m.deleted_at IS NULL`

const mcpGrantColumns = `g.id::text, g.user_id, g.organization_id, u.email, g.client_id, g.scopes,
 g.resource, g.redirect_uri, g.code_hash, g.code_challenge, g.code_expires_at,
 g.created_at, g.expires_at, g.last_used_at, g.revoked_at`

func scanMCPGrant(row interface{ Scan(...any) error }, extra ...any) (mcpgrant.Grant, error) {
	var grant mcpgrant.Grant
	var scopes []byte
	destinations := []any{&grant.ID, &grant.UserID, &grant.OrganizationID, &grant.Email, &grant.ClientID, &scopes, &grant.Resource, &grant.RedirectURI, &grant.CodeHash, &grant.CodeChallenge, &grant.CodeExpiresAt, &grant.CreatedAt, &grant.ExpiresAt, &grant.LastUsedAt, &grant.RevokedAt}
	if err := row.Scan(append(destinations, extra...)...); err != nil {
		return grant, err
	}
	if err := json.Unmarshal(scopes, &grant.Scopes); err != nil {
		return grant, fmt.Errorf("decode MCP grant scopes: %w", err)
	}
	return grant, nil
}

func (s *Store) CreateMCPGrant(ctx context.Context, grant mcpgrant.Grant) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The count below must see grants committed by an approval that held
	// the owner lock first (mcpReadCommitted).
	transaction, err := s.db.BeginTx(ctx, mcpReadCommitted)
	if err != nil {
		return fmt.Errorf("begin MCP grant creation: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()
	// Lock order is organization, then user, like token issuance and the
	// MCP switch, which lock the organization and then take a key-share
	// lock on a user through updated_by/created_by. The user lock is FOR NO
	// KEY UPDATE: it still serializes with a user being disabled or deleted
	// but never blocks those key-share locks, so no cycle can form.
	var organizationID int64
	err = transaction.QueryRowContext(ctx, `SELECT o.id FROM organizations o
 WHERE o.id = $1 AND o.deleted_at IS NULL AND o.archived_at IS NULL FOR UPDATE OF o`, grant.OrganizationID).Scan(&organizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("lock MCP grant organization: %w", err)
	}
	var userID int64
	err = transaction.QueryRowContext(ctx, `SELECT u.id FROM users u
 JOIN memberships m ON m.user_id = u.id JOIN organizations o ON o.id = m.organization_id
 WHERE u.id = $1 AND o.id = $2 AND `+mcpLiveWhere+` FOR NO KEY UPDATE OF u`, grant.UserID, grant.OrganizationID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("lock MCP grant owner: %w", err)
	}
	var active int
	err = transaction.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_read_grants
 WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL AND expires_at > $3
 AND (code_used_at IS NOT NULL OR code_expires_at > $3)`, grant.UserID, grant.OrganizationID, grant.CreatedAt).Scan(&active)
	if err != nil {
		return fmt.Errorf("count MCP connections: %w", err)
	}
	if active >= mcpgrant.MaxActiveConnections {
		return mcpgrant.ErrConnectionLimit
	}
	scopes, err := json.Marshal(grant.Scopes)
	if err != nil {
		return err
	}
	result, err := transaction.ExecContext(ctx, `INSERT INTO mcp_read_grants
 (id, user_id, organization_id, client_id, scopes, resource, redirect_uri, code_hash, code_challenge, code_expires_at, created_at, expires_at)
 SELECT $1, u.id, o.id, $4, $5, $6, $7, $8, $9, $10, $11, $12
 FROM users u JOIN memberships m ON m.user_id = u.id JOIN organizations o ON o.id = m.organization_id
 WHERE u.id = $2 AND o.id = $3 AND `+mcpLiveWhere+` AND `+mcpEnabledWhere,
		grant.ID, grant.UserID, grant.OrganizationID, grant.ClientID, scopes, grant.Resource, grant.RedirectURI, grant.CodeHash, grant.CodeChallenge, grant.CodeExpiresAt, grant.CreatedAt, grant.ExpiresAt)
	if err != nil {
		return fmt.Errorf("create MCP grant: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return mcpgrant.ErrForbidden
	}
	if grant.RegisteredClient {
		// Recorded with the grant, so a refused approval never extends the
		// registration's retention. Cleanup deletes with FOR UPDATE SKIP
		// LOCKED: a client it removed first is gone here (no grant), and one
		// touched first is kept.
		touched, err := transaction.ExecContext(ctx, `UPDATE mcp_clients SET last_used_at = GREATEST(COALESCE(last_used_at, $2), $2) WHERE id = $1`, grant.ClientID, grant.CreatedAt)
		if err != nil {
			return fmt.Errorf("record MCP client use: %w", err)
		}
		if live, err := touched.RowsAffected(); err != nil {
			return fmt.Errorf("count MCP client use: %w", err)
		} else if live != 1 {
			return mcpgrant.ErrInvalidClient
		}
	}
	return transaction.Commit()
}

func (s *Store) ExchangeMCPGrant(ctx context.Context, exchange mcpgrant.Exchange, tokens mcpgrant.Tokens) (mcpgrant.Grant, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("begin MCP token exchange: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	lookup := "g.code_hash = $1"
	if exchange.Refresh {
		lookup = "g.id = (SELECT grant_id FROM mcp_read_tokens WHERE token_hash = $1 AND kind = 'refresh' AND expires_at > $4)"
	}
	var used *time.Time
	grant, err := scanMCPGrant(tx.QueryRowContext(ctx, `SELECT `+mcpGrantColumns+`
 FROM mcp_read_grants g `+mcpLiveJoins+` WHERE `+lookup+`
 AND g.client_id = $2 AND g.resource = $3 AND g.expires_at > $4 AND g.revoked_at IS NULL
 AND `+mcpLiveWhere+` AND `+mcpEnabledWhere+` FOR UPDATE OF g`, exchange.Hash, exchange.ClientID, exchange.Resource, tokens.Now))
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.Grant{}, mcpgrant.ErrInvalidGrant
	}
	if err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("lock MCP grant: %w", err)
	}
	if !exchange.Refresh && (grant.CodeChallenge != exchange.Challenge || grant.RedirectURI != exchange.RedirectURI || !grant.CodeExpiresAt.After(tokens.Now)) {
		return mcpgrant.Grant{}, mcpgrant.ErrInvalidGrant
	}
	if exchange.Refresh {
		err = tx.QueryRowContext(ctx, `SELECT consumed_at FROM mcp_read_tokens WHERE token_hash = $1`, exchange.Hash).Scan(&used)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT code_used_at FROM mcp_read_grants WHERE id = $1`, grant.ID).Scan(&used)
	}
	if err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("read MCP credential consumption: %w", err)
	}
	if used != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_read_grants SET revoked_at = $2 WHERE id = $1`, grant.ID, tokens.Now); err != nil {
			return mcpgrant.Grant{}, fmt.Errorf("revoke replayed MCP grant: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return mcpgrant.Grant{}, err
		}
		return mcpgrant.Grant{}, mcpgrant.ErrInvalidGrant
	}
	if exchange.Refresh {
		_, err = tx.ExecContext(ctx, `UPDATE mcp_read_tokens SET consumed_at = $2 WHERE token_hash = $1`, exchange.Hash, tokens.Now)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE mcp_read_grants SET code_used_at = $2 WHERE id = $1`, grant.ID, tokens.Now)
	}
	if err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("consume MCP credential: %w", err)
	}
	accessExpiry := tokens.AccessExpiresAt
	if accessExpiry.After(grant.ExpiresAt) {
		accessExpiry = grant.ExpiresAt
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO mcp_read_tokens (token_hash, grant_id, kind, expires_at)
 VALUES ($1, $2, 'access', $3), ($4, $2, 'refresh', $5)`, tokens.AccessHash, grant.ID, accessExpiry, tokens.RefreshHash, grant.ExpiresAt)
	if err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("issue MCP tokens: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return mcpgrant.Grant{}, fmt.Errorf("commit MCP token exchange: %w", err)
	}
	return grant, nil
}

func (s *Store) ResolveMCPAccess(ctx context.Context, hash, resource string, now time.Time) (mcpgrant.Identity, error) {
	var subject string
	grant, err := scanMCPGrant(s.db.QueryRowContext(ctx, `SELECT `+mcpGrantColumns+`, u.subject
 FROM mcp_read_grants g JOIN mcp_read_tokens t ON t.grant_id = g.id `+mcpLiveJoins+`
 WHERE t.token_hash = $1 AND t.kind = 'access' AND t.expires_at > $3
 AND g.resource = $2 AND g.expires_at > $3 AND g.revoked_at IS NULL AND `+mcpLiveWhere+` AND `+mcpEnabledWhere, hash, resource, now), &subject)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpgrant.Identity{}, mcpgrant.ErrInvalidGrant
	}
	if err != nil {
		return mcpgrant.Identity{}, fmt.Errorf("resolve MCP access: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE mcp_read_grants SET last_used_at = $2 WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < $2::timestamptz - interval '1 minute')`, grant.ID, now); err != nil {
		return mcpgrant.Identity{}, fmt.Errorf("record MCP use: %w", err)
	}
	return mcpgrant.Identity{UserID: grant.UserID, Email: grant.Email, Subject: subject, Grant: grant}, nil
}

func (s *Store) ListMCPGrants(ctx context.Context, userID, organizationID int64) ([]mcpgrant.Grant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mcpGrantColumns+` FROM mcp_read_grants g `+mcpLiveJoins+`
 WHERE g.user_id = $1 AND g.organization_id = $2 AND `+mcpLiveWhere+`
 ORDER BY (g.revoked_at IS NULL AND g.expires_at > NOW()) DESC, g.created_at DESC LIMIT 100`, userID, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list MCP grants: %w", err)
	}
	defer rows.Close()
	grants := make([]mcpgrant.Grant, 0)
	for rows.Next() {
		grant, err := scanMCPGrant(rows)
		if err != nil {
			return nil, fmt.Errorf("scan MCP grant: %w", err)
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func (s *Store) RevokeMCPGrant(ctx context.Context, userID int64, grantID string, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE mcp_read_grants SET revoked_at = COALESCE(revoked_at, $3) WHERE id = $1 AND user_id = $2`, grantID, userID, now)
	if err != nil {
		return fmt.Errorf("revoke MCP grant: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count revoked MCP grants: %w", err)
	}
	if count == 0 {
		return mcpgrant.ErrNotFound
	}
	return nil
}

func (s *Store) CleanupMCPGrants(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_read_tokens WHERE token_hash IN (
 SELECT token_hash FROM mcp_read_tokens WHERE kind = 'access' AND expires_at < $1
 ORDER BY expires_at LIMIT 1000 FOR UPDATE SKIP LOCKED)`, now)
	if err != nil {
		return fmt.Errorf("expire MCP access hashes: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM mcp_read_grants WHERE id IN (
 SELECT id FROM mcp_read_grants WHERE expires_at < $1 OR revoked_at < $1
 OR (code_used_at IS NULL AND code_expires_at < $2)
 ORDER BY created_at LIMIT 100 FOR UPDATE SKIP LOCKED)`, now.Add(-7*24*time.Hour), now.Add(-24*time.Hour))
	if err != nil {
		return fmt.Errorf("expire MCP grants: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM mcp_service_tokens WHERE id IN (
 SELECT id FROM mcp_service_tokens WHERE expires_at < $1 OR revoked_at < $1
 ORDER BY created_at LIMIT 100 FOR UPDATE SKIP LOCKED)`, now.Add(-30*24*time.Hour))
	if err != nil {
		return fmt.Errorf("expire MCP tokens: %w", err)
	}
	return cleanupMCPClients(ctx, s.db, now)
}
