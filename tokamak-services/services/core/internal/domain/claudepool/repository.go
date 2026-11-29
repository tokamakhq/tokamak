package claudepool

import (
	"context"
	"errors"
	"time"
)

// Repository is the pool's persistence port. Implemented by
// infra/database/repository/claudepoolrepo.
type Repository interface {
	// GetOrgSettings returns (nil, nil) when the org has no row — the pool is
	// off for it.
	GetOrgSettings(ctx context.Context, orgID uint) (*OrgSettings, error)
	UpsertOrgSettings(ctx context.Context, s *OrgSettings) error

	// ListCredentials returns every non-revoked credential of the org, newest
	// first, with Ciphertext populated (the service never returns it upward).
	ListCredentials(ctx context.Context, orgID uint) ([]Credential, error)
	// ListSelectable returns the org's ACTIVE credentials the given user may use
	// (shared rows, plus rows whose owner hint is that user), ordered: the
	// user's own rows first, then least recently used. Rate-limit and utilization filtering happens in Go via
	// Credential.Selectable so the rule lives in one place.
	ListSelectable(ctx context.Context, orgID uint, userID uint) ([]Credential, error)
	GetCredential(ctx context.Context, orgID uint, id int64) (*Credential, error)
	CreateCredential(ctx context.Context, c *Credential) error
	// SetStatus applies a transition in ONE statement guarded by the terminal
	// rule (a revoked row never changes again) and returns ErrCredentialGone
	// when no row matched — so a resume racing a revoke cannot resurrect it.
	SetStatus(ctx context.Context, orgID uint, id int64, status string) error

	// MarkRateLimited sets rate_limited_until on the credential AND on every
	// active credential sharing its account fingerprint in the org — they share
	// the account's limits.
	MarkRateLimited(ctx context.Context, id int64, until time.Time) error
	// MarkInvalid flips the credential to StatusInvalid.
	MarkInvalid(ctx context.Context, id int64) error
	// RecordUse stores the utilization headers and last_used_at.
	RecordUse(ctx context.Context, id int64, obs Observation, at time.Time) error

	// ListForRekey returns credentials whose key_id is one of decryptable but is
	// not currentKeyID, excluding revoked and invalid rows. Rows under an unknown
	// key id (written by a newer deployment) are never selected, and a row the
	// sweep marked invalid (undecryptable) is not re-selected, so a batch of bad
	// rows cannot starve later ones.
	ListForRekey(ctx context.Context, currentKeyID string, decryptable []string, limit int) ([]Credential, error)
	UpdateCiphertext(ctx context.Context, id int64, ciphertext, keyID string) error

	// PooledUsageSince aggregates token_usage rows with credential_source =
	// 'pool' for the org since the given instant, total and per credential.
	PooledUsageSince(ctx context.Context, orgID uint, since time.Time) (UsageSummary, map[int64]UsageSummary, error)
}

// Cipher encrypts pool secrets at rest. Implemented by infra/claudepool.
//
// keyID names the key that produced a ciphertext so rotation is a data
// migration (the rekey job) rather than a flag day. The reserved id
// LegacyKeyID names the earlier pool scheme (AES-GCM under
// MODEL_PROVIDER_SECRET with the pad/truncate derivation), decryptable only,
// so those copied rows keep working until the rekey job has
// visited them.
type Cipher interface {
	CurrentKeyID() string
	// DecryptableKeyIDs lists every key id Decrypt can open right now. Rekey
	// selects only rows under a non-current member of this list.
	DecryptableKeyIDs() []string
	Encrypt(plaintext, aad string) (ciphertext string, keyID string, err error)
	Decrypt(keyID, ciphertext, aad string) (string, error)
}

// LegacyKeyID marks rows copied from pool_contributions from the earlier pool_contributions table.
const LegacyKeyID = "legacy-mps"

// AAD binds a ciphertext to the organization it was registered for, so a row
// moved between orgs by hand fails to decrypt rather than serving the wrong
// tenant. Rows under LegacyKeyID carry no AAD (the old scheme had none).
func AAD(orgID uint) string {
	return "claude_pool:org:" + itoa(uint64(orgID))
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// TokenValidator proves a token is live before it is stored. Implemented by
// infra/claudepool with one cheap count_tokens call against Anthropic.
type TokenValidator interface {
	Validate(ctx context.Context, token string) (ValidationResult, error)
}

// ValidationResult is what the validator learned.
type ValidationResult struct {
	// AccountFingerprint is derived from anthropic-organization-id so two
	// tokens of one account share a backoff. Empty when the header was absent.
	AccountFingerprint string
}

// ErrCredentialGone is returned by SetStatus when the row does not exist for
// the org or has already reached the terminal revoked state.
var ErrCredentialGone = errors.New("claude pool credential not found or already revoked")
