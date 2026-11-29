// Package credentialsource names WHICH secret core puts on an upstream
// inference request, and how.
//
// It exists so the inference layer (infra/inference) can accept a credential
// from somewhere other than the provider row without importing the domain that
// chose it. The Claude Pool (domain/claudepool) is the first alternative
// source; the provider's own API key is the default and the fallback.
//
// A credential is a request-scoped value: decrypted for one call, held in
// memory, never logged, never persisted, never returned to a client.
package credentialsource

// Scheme is the HTTP authentication shape the upstream expects for a secret.
type Scheme string

const (
	// SchemeAPIKey is the provider's native key header — X-API-Key for
	// Anthropic, api-key for Azure, Authorization: Bearer for OpenAI-shaped
	// providers. The per-kind switch in infra/inference decides the header.
	SchemeAPIKey Scheme = "api_key"
	// SchemeBearer is Authorization: Bearer <secret>, regardless of provider
	// kind. A Claude subscription setup-token is accepted by api.anthropic.com
	// only in this form (the x-api-key form answers 401 "API key is invalid").
	SchemeBearer Scheme = "bearer"
)

// Source records where the secret came from. It is written to
// token_usage.credential_source so a charge can be attributed to the credential
// that served it, and so finance can split pooled from provider-key spend.
type Source string

const (
	SourceProviderKey Source = "provider_key"
	SourcePool        Source = "pool"
	// SourceOrgKey is the organization's own provider key (bring your own
	// key, domain/orgcredential): metered at the org's internal price, never
	// charged to its wallet.
	SourceOrgKey Source = "org_key"
	// SourceOrgKeyFallback marks a platform-served row whose request was first
	// sent through the org's key and fell back after that key failed.
	SourceOrgKeyFallback Source = "org_key_fallback"
)

// Credential is a resolved upstream secret plus the facts the request path
// needs about it.
type Credential struct {
	// Secret is the plaintext. It is deliberately not a Stringer and carries
	// no JSON tags: nothing should ever render it.
	Secret string
	Scheme Scheme
	Source Source
	// PoolCredentialID is claude_pool_credentials.id when Source == SourcePool;
	// nil otherwise. Written to token_usage.pool_credential_id.
	PoolCredentialID *int64
	// OrgCredentialID is org_provider_credentials.id when Source ==
	// SourceOrgKey; nil otherwise. Written to token_usage.org_credential_id.
	OrgCredentialID *int64
	// AccountFingerprint groups credentials that share an upstream account (and
	// therefore its rate limits). Empty when unknown.
	AccountFingerprint string
}

// ProviderKey is the default credential: the provider row's own API key in its
// native scheme. An empty secret is legal (a provider with no key configured,
// or the literal "none") and is passed through unchanged to the per-kind switch.
func ProviderKey(secret string) *Credential {
	return &Credential{Secret: secret, Scheme: SchemeAPIKey, Source: SourceProviderKey}
}

// IsPool reports whether the credential was served from the pool.
func (c *Credential) IsPool() bool {
	return c != nil && c.Source == SourcePool
}

// IsOrgKey reports whether the credential is an organization's own key.
func (c *Credential) IsOrgKey() bool {
	return c != nil && c.Source == SourceOrgKey
}

// SourceOf returns the source label for a possibly-nil credential: nil means
// the provider key path was taken.
func SourceOf(c *Credential) Source {
	if c == nil || c.Source == "" {
		return SourceProviderKey
	}
	return c.Source
}
