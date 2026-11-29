// Package claudepool is the Claude Pool: Claude subscription setup-tokens that a
// platform admin registers for an organization, which core then uses as the
// upstream credential for that org's Anthropic traffic.
//
// The pool is a CREDENTIAL SOURCE, not a product path. It decides only which
// secret goes on the upstream request (see domain/credentialsource). Provider
// resolution, billing admission, the execution id, the usage row, pricing,
// settlement and the usage limits are the same code the provider-key path runs,
// so a pooled generation is metered and charged exactly like an API-key one.
//
// This package deliberately does not import HTTP or database packages (R1).
// It defines Repository, Cipher and TokenValidator; infra implements them.
//
// An earlier pool design shipped raw tokens to clients and could not meter
// what they did. Nothing here hands a token to a client: the secret is decrypted per request, used
// once, and never rendered.
package claudepool

import (
	"strings"
	"time"
)

// ClaudeCodeIdentity is the classic Claude Code first system block. Its use
// with subscription-token Sonnet/Opus traffic was verified live 2026-09-02;
// missing identity then produced an immediate shape-related 429. Current print
// mode also uses ClaudeAgentSDKIdentity below. Upstream access stays authoritative.
//
// The pool therefore serves requests that already carry the block (and Haiku
// requests) and hands everything else to the provider key. It never writes the
// block into a request: Tokamak forwards bodies as received.
const ClaudeCodeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."

// Claude Code 2.1.263 and 2.1.282 use this exact first block in print/Agent
// SDK mode (tokamak-cli/tests/native_claude_smoke.py).
// Recognize the client without rewriting or injecting its system prompt.
const ClaudeAgentSDKIdentity = "You are a Claude agent, built on Anthropic's Claude Agent SDK."

// Token types the pool stores. Session credentials and Claude Code auth.json
// files (refresh chains) are deliberately not admitted: core will not hold a
// refresh token, and the legacy rows of those types are dropped rather than copied.
const (
	TokenTypeSetupToken = "setup_token"
	TokenTypeAPIKey     = "api_key"
)

// Credential statuses.
const (
	StatusActive  = "active"
	StatusPaused  = "paused"
	StatusRevoked = "revoked"
	// StatusInvalid is set by the request path when the upstream rejected the
	// credential outright (401/403). An admin resolves it by revoking and
	// registering a fresh setup-token.
	StatusInvalid = "invalid"
)

// CredentialOrder is the admin's answer to "pool or provider key first".
type CredentialOrder string

const (
	OrderPoolFirst     CredentialOrder = "pool_first"
	OrderProviderFirst CredentialOrder = "provider_first"
)

// OrgSettings is one organization's pool configuration. A missing row means
// the pool is OFF for that org — the default, with no polarity trap.
type OrgSettings struct {
	OrganizationID  uint
	Enabled         bool
	CredentialOrder CredentialOrder
	UpdatedBy       *uint
	UpdatedAt       time.Time
}

// DefaultSettings is what an org with no row resolves to.
func DefaultSettings(orgID uint) *OrgSettings {
	return &OrgSettings{
		OrganizationID:  orgID,
		Enabled:         false,
		CredentialOrder: OrderPoolFirst,
	}
}

// Credential is one registered secret. Secret is populated only on the request
// path, after decryption, and only for the credential actually selected.
type Credential struct {
	ID             int64
	OrganizationID uint
	// UserID is an optional owner hint: when the admin registered the token on
	// behalf of a member, that member's own requests prefer it. Nil for a shared
	// org credential.
	// Shared makes the credential selectable by every member of the org. A
	// non-shared credential serves only requests of its UserID (rows copied from the
	// earlier pool keep the flag).
	Shared    bool
	UserID    *uint
	CreatedBy uint

	ProviderKind string
	TokenType    string
	Ciphertext   string
	KeyID        string
	// TokenHint is the last four characters — the only part of the token an API
	// response ever carries.
	TokenHint          string
	AccountFingerprint string
	Alias              string
	Status             string

	RateLimitedUntil *time.Time
	// Util5h / Util7d are Anthropic's own utilization figures for the account,
	// read from anthropic-ratelimit-unified-* on the last successful response.
	// They stand in for any hard-coded requests-per-hour guess.
	Util5h      *float64
	Util7d      *float64
	UtilResetAt *time.Time
	LastUsedAt  *time.Time

	CreatedAt time.Time
	UpdatedAt time.Time
	RevokedAt *time.Time

	// Secret is the decrypted token. In-memory only.
	Secret string `json:"-"`
}

// Selectable reports whether the credential may serve a request right now.
func (c *Credential) Selectable(now time.Time, utilCeiling float64) bool {
	if c == nil || c.Status != StatusActive {
		return false
	}
	if c.RateLimitedUntil != nil && c.RateLimitedUntil.After(now) {
		return false
	}
	if utilCeiling > 0 && c.Util5h != nil && *c.Util5h >= utilCeiling &&
		c.UtilResetAt != nil && c.UtilResetAt.After(now) {
		return false
	}
	return true
}

// RequestShape is the read-only view of a request the selector needs.
type RequestShape struct {
	// Model is the public model id the caller asked for (affinity key).
	Model string
	// UpstreamModel is the provider's own model id the request will carry. The
	// Haiku check reads THIS one: a public alias containing "haiku" that maps to
	// a Sonnet upstream must still get the identity block.
	UpstreamModel string
	// FirstSystemBlock is the text of the first system block (or the whole
	// string system prompt). Empty when the request has no system prompt.
	FirstSystemBlock string
}

// HasIdentityBlock reports whether the shape already passes Anthropic's
// Claude Code check.
func (s RequestShape) HasIdentityBlock() bool {
	// Exact, not trimmed: Anthropic compares the block verbatim, so a padded
	// copy would pass here and still be shape-rejected upstream.
	return s.FirstSystemBlock == ClaudeCodeIdentity || s.FirstSystemBlock == ClaudeAgentSDKIdentity
}

// haikuModel is the model id the Haiku exemption is decided on.
func (s RequestShape) haikuModel() string {
	if s.UpstreamModel != "" {
		return s.UpstreamModel
	}
	return s.Model
}

// IsHaikuModel reports whether the model id is a Haiku-class id, which
// Anthropic serves on a subscription token without the identity block.
func IsHaikuModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "haiku")
}

// Observation is what the request path learned from one upstream response on
// a pooled credential.
type Observation struct {
	Status int
	// RetryAfter is the upstream's retry-after, when it sent one. A 429 WITHOUT
	// retry-after and with body message "Error" is a shape rejection (the
	// identity block was missing), not a rate limit — see IsShapeRejection.
	RetryAfter    time.Duration
	HasRetryAfter bool
	Util5h        *float64
	Util7d        *float64
	UtilResetAt   *time.Time
	Body          string
}

// IsShapeRejection identifies Anthropic's "not Claude Code" answer: a 429 with
// no retry-after whose body message is the bare word "Error". It must not mark
// the credential rate-limited — the account is fine, the request shape is not.
func (o Observation) IsShapeRejection() bool {
	if o.Status != 429 || o.HasRetryAfter {
		return false
	}
	return strings.Contains(o.Body, `"message":"Error"`) || strings.Contains(o.Body, `"message": "Error"`)
}

// IsCredentialRejection reports whether the upstream rejected the CREDENTIAL:
// 401/403 (invalid) or a real 429 (exhausted). These are the only outcomes the
// request path retries on another credential, because none of them produced a
// generation the customer could be charged for.
func (o Observation) IsCredentialRejection() bool {
	switch o.Status {
	case 401, 403:
		return true
	case 429:
		return !o.IsShapeRejection()
	}
	return false
}

// UsageSummary is the pool's share of an org's token_usage over a window.
type UsageSummary struct {
	Requests int64
	CostUSD  string // decimal string; money is never a float on the wire
	Tokens   int64
}

// Summary is what the admin console shows for one org.
type Summary struct {
	Settings          OrgSettings
	ActiveCredentials int
	TotalCredentials  int
	// Today is pooled usage since local midnight UTC; the console labels it as
	// such.
	Today UsageSummary
	// PerCredentialToday keys UsageSummary by credential id.
	PerCredentialToday map[int64]UsageSummary
}
