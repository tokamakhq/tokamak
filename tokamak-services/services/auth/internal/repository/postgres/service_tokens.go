package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/servicetoken"
)

// CreateServiceToken inserts a row into tokamak_auth.service_tokens.
// The caller must supply the precomputed hash; the plaintext is never
// persisted. Returns the freshly-stored token row (without the secret).
func (s *Store) CreateServiceToken(ctx context.Context, token servicetoken.Token, hash string) (servicetoken.Token, error) {
	if s == nil {
		return servicetoken.Token{}, ErrNoCredential
	}
	if strings.TrimSpace(hash) == "" {
		return servicetoken.Token{}, errors.New("service token: hash required")
	}
	if token.ExpiresAt.IsZero() {
		return servicetoken.Token{}, servicetoken.ErrInvalidTTL
	}
	scopesJSON, err := json.Marshal(token.Scopes)
	if err != nil {
		return servicetoken.Token{}, fmt.Errorf("marshal service token scopes: %w", err)
	}
	var stored servicetoken.Token
	row := s.db.QueryRowContext(ctx, `
INSERT INTO service_tokens (
  service_name, token_hash, audience, scopes, expires_at
) VALUES ($1, $2, $3, $4::jsonb, $5)
RETURNING id::text, service_name, audience, scopes, expires_at, revoked_at,
          created_at, updated_at`,
		token.ServiceName, hash, token.Audience, string(scopesJSON), token.ExpiresAt.UTC(),
	)
	if err := scanServiceTokenRow(row, &stored); err != nil {
		return servicetoken.Token{}, fmt.Errorf("insert service token: %w", err)
	}
	// Prefix and Suffix are derived from the plaintext; the caller can
	// re-inject Suffix after this returns so listings can show last-6.
	stored.Prefix = token.Prefix
	stored.Suffix = token.Suffix
	return stored, nil
}

// ListServiceTokens returns service tokens optionally filtered by name and
// audience. Empty filters return all tokens (active and revoked) ordered by
// created_at DESC.
func (s *Store) ListServiceTokens(ctx context.Context, serviceName, audience string) ([]servicetoken.Token, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	q := strings.Builder{}
	q.WriteString(`
SELECT id::text, service_name, audience, scopes, expires_at, revoked_at,
       created_at, updated_at
FROM service_tokens
WHERE 1=1`)
	args := []any{}
	idx := 1
	if strings.TrimSpace(serviceName) != "" {
		fmt.Fprintf(&q, " AND service_name = $%d", idx)
		args = append(args, serviceName)
		idx++
	}
	if strings.TrimSpace(audience) != "" {
		fmt.Fprintf(&q, " AND audience = $%d", idx)
		args = append(args, audience)
	}
	q.WriteString(" ORDER BY created_at DESC")
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list service tokens: %w", err)
	}
	defer rows.Close()
	var out []servicetoken.Token
	for rows.Next() {
		var token servicetoken.Token
		if err := scanServiceTokenRow(rows, &token); err != nil {
			return nil, err
		}
		out = append(out, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate service tokens: %w", err)
	}
	return out, nil
}

// RevokeServiceToken sets revoked_at on the matching row.
func (s *Store) RevokeServiceToken(ctx context.Context, tokenID string, revokedAt time.Time) error {
	if s == nil {
		return ErrNoCredential
	}
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return servicetoken.ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE service_tokens
SET revoked_at = $2, updated_at = now()
WHERE id::text = $1 AND revoked_at IS NULL`, tokenID, revokedAt.UTC())
	if err != nil {
		return fmt.Errorf("revoke service token: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected on revoke: %w", err)
	}
	if affected == 0 {
		return servicetoken.ErrNotFound
	}
	return nil
}

// ValidateServiceToken looks up a token by its plaintext, returning the row
// when it is active. Returns servicetoken.ErrNotFound / ErrRevoked /
// ErrExpired as appropriate. The token is not stored; only its hash is.
func (s *Store) ValidateServiceToken(ctx context.Context, rawToken string) (servicetoken.Token, error) {
	if s == nil {
		return servicetoken.Token{}, ErrNoCredential
	}
	hash := servicetoken.HashToken(rawToken)
	if hash == "" {
		return servicetoken.Token{}, servicetoken.ErrNotFound
	}
	var token servicetoken.Token
	row := s.db.QueryRowContext(ctx, `
SELECT id::text, service_name, audience, scopes, expires_at, revoked_at,
       created_at, updated_at
FROM service_tokens
WHERE token_hash = $1`, hash)
	if err := scanServiceTokenRow(row, &token); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return servicetoken.Token{}, servicetoken.ErrNotFound
		}
		return servicetoken.Token{}, fmt.Errorf("load service token: %w", err)
	}
	if token.RevokedAt != nil {
		return token, servicetoken.ErrRevoked
	}
	if !token.ExpiresAt.IsZero() && time.Now().After(token.ExpiresAt) {
		return token, servicetoken.ErrExpired
	}
	token.Suffix = servicetoken.SuffixOf(rawToken)
	token.Prefix = servicetoken.Prefix
	return token, nil
}

func scanServiceTokenRow(scanner rowScanner, token *servicetoken.Token) error {
	var (
		scopesBytes []byte
		revokedAt   sql.NullTime
	)
	if err := scanner.Scan(
		&token.ID,
		&token.ServiceName,
		&token.Audience,
		&scopesBytes,
		&token.ExpiresAt,
		&revokedAt,
		&token.CreatedAt,
		&token.UpdatedAt,
	); err != nil {
		return err
	}
	if len(scopesBytes) > 0 {
		if err := json.Unmarshal(scopesBytes, &token.Scopes); err != nil {
			return fmt.Errorf("decode service token scopes: %w", err)
		}
	}
	if revokedAt.Valid {
		t := revokedAt.Time
		token.RevokedAt = &t
	}
	return nil
}
