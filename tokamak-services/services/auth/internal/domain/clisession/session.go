// Package clisession models the browser-approval login sessions behind
// `tokamak auth`. The CLI creates a pending session carrying a PKCE S256
// challenge, the user approves it from an authenticated browser page, and
// the CLI claims the result by revealing the verifier. The session is the
// only artifact that ever transits a URL — no token or key does.
package clisession

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusDenied   = "denied"
	StatusClaimed  = "claimed"
)

var (
	ErrNotFound         = errors.New("cli login session not found")
	ErrNotPending       = errors.New("cli login session is not pending")
	ErrUserCodeTaken    = errors.New("cli login user code already in use")
	ErrVerifierMismatch = errors.New("code verifier does not match challenge")
)

// Session is one pending-or-settled CLI login attempt.
type Approval struct {
	OrganizationID int64
	// DefaultTeamID is the team the approver chose for the key this session
	// will mint, or 0 for no team attribution. It is recorded here because
	// the mint happens in Claim, after the approval page is gone, and a
	// key's default team is immutable once minted (api_keys the schema).
	DefaultTeamID int64
	ReplaceKeyID  string
}

type Session struct {
	InstallationID string
	OrganizationID int64
	DefaultTeamID  int64
	ReplaceKeyID   string
	ID             string
	UserCode       string
	CodeChallenge  string
	ClientName     string
	Status         string
	UserID         int64
	ApprovedAt     *time.Time
	ClaimedAt      *time.Time
	ExpiresAt      time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (s Session) Expired(now time.Time) bool {
	return now.After(s.ExpiresAt)
}

// VerifierMatches reports whether the PKCE S256 challenge commits to
// verifier: base64url-nopad(SHA-256(verifier)) == challenge, compared in
// constant time.
func VerifierMatches(challenge, verifier string) bool {
	if challenge == "" || verifier == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// NormalizeUserCode canonicalizes human input: uppercase with separators
// (dash, space) removed, so "abcd-2345" and "ABCD 2345" both match the
// stored "ABCD2345".
func NormalizeUserCode(raw string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(raw))
	cleaned = strings.ReplaceAll(cleaned, "-", "")
	cleaned = strings.ReplaceAll(cleaned, " ", "")
	return cleaned
}

// FormatUserCode renders the stored code for humans as XXXX-XXXX.
func FormatUserCode(code string) string {
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}
