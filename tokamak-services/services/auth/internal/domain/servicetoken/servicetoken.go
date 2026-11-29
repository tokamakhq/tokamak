// Package servicetoken owns service-to-service tokens issued by Auth.
//
// Service tokens authenticate one Tokamak service to another (e.g. an
// ingest endpoint authenticating to a peer) without binding a
// human user. They are opaque, prefixed strings (`svc_*`) stored as a
// SHA-256 hash in `tokamak_auth.service_tokens`. Validation is a hash
// lookup; issuance returns the secret once and never again.
package servicetoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Prefix is the canonical prefix for issued tokens.
const Prefix = "svc"

// DefaultTTL is the lifetime applied when a caller does not request a
// shorter value. 30 days is short enough for routine rotation; production
// callers may pass a tighter TTL.
const DefaultTTL = 30 * 24 * time.Hour

// MaxTTL caps how long an issued token can live.
const MaxTTL = 365 * 24 * time.Hour

// Errors returned by the package; the HTTP layer maps these to status codes.
var (
	ErrInvalidServiceName = errors.New("service token: service_name is required")
	ErrInvalidAudience    = errors.New("service token: audience is required")
	ErrInvalidTTL         = errors.New("service token: ttl is invalid")
	ErrNotFound           = errors.New("service token: not found")
	ErrRevoked            = errors.New("service token: revoked")
	ErrExpired            = errors.New("service token: expired")
)

// Token is one row of tokamak_auth.service_tokens.
type Token struct {
	ID          string     `json:"id"`
	ServiceName string     `json:"service_name"`
	Audience    string     `json:"audience"`
	Scopes      []string   `json:"scopes,omitempty"`
	Prefix      string     `json:"prefix"`
	Suffix      string     `json:"suffix"`
	ExpiresAt   time.Time  `json:"expires_at"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// IssueInput is the validated payload to issue a new token.
type IssueInput struct {
	ServiceName string
	Audience    string
	Scopes      []string
	TTL         time.Duration
}

// Status returns a human-readable status for the token at the given time.
func Status(t Token, now time.Time) string {
	if t.RevokedAt != nil {
		return "revoked"
	}
	if !t.ExpiresAt.IsZero() && now.After(t.ExpiresAt) {
		return "expired"
	}
	return "active"
}

// Validate normalises and validates an IssueInput. Caps TTL at MaxTTL and
// applies DefaultTTL when ttl <= 0.
func (in *IssueInput) Validate() error {
	in.ServiceName = strings.TrimSpace(in.ServiceName)
	in.Audience = strings.TrimSpace(in.Audience)
	if in.ServiceName == "" {
		return ErrInvalidServiceName
	}
	if in.Audience == "" {
		return ErrInvalidAudience
	}
	if in.TTL <= 0 {
		in.TTL = DefaultTTL
	}
	if in.TTL > MaxTTL {
		return ErrInvalidTTL
	}
	cleaned := make([]string, 0, len(in.Scopes))
	for _, scope := range in.Scopes {
		scope = strings.TrimSpace(scope)
		if scope != "" {
			cleaned = append(cleaned, scope)
		}
	}
	in.Scopes = cleaned
	return nil
}

// GenerateSecret returns a freshly generated opaque token and its sha256
// hex digest. The plaintext is returned once at issuance and never stored.
func GenerateSecret() (token string, hash string, err error) {
	body := make([]byte, 24) // 192 bits of entropy
	if _, err := rand.Read(body); err != nil {
		return "", "", err
	}
	suffix := hex.EncodeToString(body)
	token = Prefix + "_" + suffix
	sum := sha256.Sum256([]byte(token))
	hash = hex.EncodeToString(sum[:])
	return token, hash, nil
}

// HashToken returns the canonical digest for an already-issued token. Used
// by Validate to look up the row.
func HashToken(rawToken string) string {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// SuffixOf returns the last `n` characters of the token plaintext for
// display purposes. Defaults to the last 6 characters.
func SuffixOf(rawToken string) string {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return ""
	}
	const n = 6
	if len(rawToken) <= n {
		return rawToken
	}
	return rawToken[len(rawToken)-n:]
}
