package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"tokamak/auth/internal/domain/sso"
)

var _ sso.Store = (*Store)(nil)

const ssoConnectionColumns = `c.id, c.public_id, c.organization_id, c.alias, c.protocol, c.display_name,
	c.metadata_url, c.client_id, c.enabled, c.enforced, c.created_by_user_id, c.created_at, c.updated_at,
	COALESCE((SELECT string_agg(d.domain, ',' ORDER BY d.domain) FROM sso_connection_domains d WHERE d.connection_id = c.id), '')`

func (s *Store) getSSOConnection(ctx context.Context, where string, arg any) (*sso.Connection, error) {
	var c sso.Connection
	var createdBy sql.NullInt64
	var domains string
	err := s.db.QueryRowContext(ctx, `SELECT `+ssoConnectionColumns+` FROM sso_connections c WHERE `+where, arg).Scan(
		&c.ID, &c.PublicID, &c.OrganizationID, &c.Alias, &c.Protocol, &c.DisplayName,
		&c.MetadataURL, &c.ClientID, &c.Enabled, &c.Enforced, &createdBy, &c.CreatedAt, &c.UpdatedAt,
		&domains)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get sso connection: %w", err)
	}
	if domains != "" {
		c.Domains = strings.Split(domains, ",")
	}
	if createdBy.Valid {
		c.CreatedByUserID = &createdBy.Int64
	}
	return &c, nil
}

func (s *Store) GetSSOConnectionByOrganization(ctx context.Context, organizationID int64) (*sso.Connection, error) {
	return s.getSSOConnection(ctx, "c.organization_id = $1", organizationID)
}

func (s *Store) GetSSOConnectionByAlias(ctx context.Context, alias string) (*sso.Connection, error) {
	return s.getSSOConnection(ctx, "c.alias = $1", alias)
}

func (s *Store) GetSSOConnectionByDomain(ctx context.Context, domain string) (*sso.Connection, error) {
	return s.getSSOConnection(ctx, "c.id = (SELECT connection_id FROM sso_connection_domains WHERE domain = $1)", domain)
}

func (s *Store) SaveSSOConnection(ctx context.Context, c *sso.Connection) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sso save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `
INSERT INTO sso_connections (public_id, organization_id, alias, protocol, display_name, metadata_url, client_id, enabled, enforced, created_by_user_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (organization_id) DO UPDATE SET
    protocol = EXCLUDED.protocol, display_name = EXCLUDED.display_name, metadata_url = EXCLUDED.metadata_url,
    client_id = EXCLUDED.client_id, enabled = EXCLUDED.enabled, enforced = EXCLUDED.enforced, updated_at = now()
RETURNING id, public_id, created_at, updated_at`,
		c.PublicID, c.OrganizationID, c.Alias, c.Protocol, c.DisplayName, c.MetadataURL, c.ClientID, c.Enabled, c.Enforced, c.CreatedByUserID,
	).Scan(&c.ID, &c.PublicID, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("save sso connection: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sso_connection_domains WHERE connection_id = $1`, c.ID); err != nil {
		return fmt.Errorf("clear sso domains: %w", err)
	}
	sort.Strings(c.Domains)
	for _, d := range c.Domains {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sso_connection_domains (domain, connection_id) VALUES ($1, $2)`, d, c.ID); err != nil {
			if isUniqueViolation(err) {
				return fmt.Errorf("%w: %s", sso.ErrDomainTaken, d)
			}
			return fmt.Errorf("save sso domain: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sso_alias_domains (alias, domain) VALUES ($1, $2) ON CONFLICT DO NOTHING`, c.Alias, d); err != nil {
			return fmt.Errorf("record sso alias domain: %w", err)
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteSSOConnection(ctx context.Context, organizationID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sso_connections WHERE organization_id = $1`, organizationID); err != nil {
		return fmt.Errorf("delete sso connection: %w", err)
	}
	return nil
}

// RemoveSSODomain drops one domain from the organization's connection. A
// connection left without domains is disabled: it can no longer vouch for
// anyone, and enforcement would otherwise apply to nothing.
func (s *Store) RemoveSSODomain(ctx context.Context, organizationID int64, domain string) error {
	_, err := s.db.ExecContext(ctx, `
WITH removed AS (
    DELETE FROM sso_connection_domains d USING sso_connections c
     WHERE d.connection_id = c.id AND c.organization_id = $1 AND d.domain = $2
    RETURNING c.id
)
UPDATE sso_connections c SET enabled = false, updated_at = now()
 WHERE c.id IN (SELECT id FROM removed)
   AND NOT EXISTS (SELECT 1 FROM sso_connection_domains d WHERE d.connection_id = c.id AND d.domain <> $2)`,
		organizationID, domain)
	if err != nil {
		return fmt.Errorf("remove sso domain: %w", err)
	}
	return nil
}

// RecordSSOAliasDomains appends domains to the alias's history; it never
// removes any.
func (s *Store) RecordSSOAliasDomains(ctx context.Context, alias string, domains []string) error {
	for _, d := range domains {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO sso_alias_domains (alias, domain) VALUES ($1, $2) ON CONFLICT DO NOTHING`, alias, d); err != nil {
			return fmt.Errorf("record sso alias domain: %w", err)
		}
	}
	return nil
}

// AnySSOProvenance reports whether any connection has ever existed. Accounts
// a since-deleted connection created still need checking, so this reads the
// append-only history, not the live connections.
func (s *Store) AnySSOProvenance(ctx context.Context) (bool, error) {
	var any bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sso_alias_domains)`).Scan(&any); err != nil {
		return false, fmt.Errorf("check sso provenance: %w", err)
	}
	return any, nil
}

// SSOAliasDomains returns every domain the alias's connection has covered.
func (s *Store) SSOAliasDomains(ctx context.Context, alias string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT domain FROM sso_alias_domains WHERE alias = $1 ORDER BY domain`, alias)
	if err != nil {
		return nil, fmt.Errorf("list sso alias domains: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// storedEmail returns the email on the row for (issuer, subject), and whether
// the row exists.
func (s *Store) storedEmail(ctx context.Context, issuer, subject string) (string, bool, error) {
	var email sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT email FROM users WHERE issuer = $1 AND subject = $2 AND deleted_at IS NULL LIMIT 1`, issuer, subject).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read stored email: %w", err)
	}
	return email.String, true, nil
}
