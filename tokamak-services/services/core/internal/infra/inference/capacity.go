package inference

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

// capacityGroup identifies the upstream ENDPOINT — the thing whose capacity is
// actually shared — rather than the provider row, so two rows pointing at one
// base URL share a bucket.
func capacityGroup(p *domainmodel.Provider) string {
	if group := p.Metadata["capacity_group"]; group != "" {
		return group
	}
	return fmt.Sprintf("endpoint-%x", sha256.Sum256([]byte(strings.TrimRight(p.BaseURL, "/"))))
}

func accountFingerprint(cred *credentialsource.Credential) string {
	if cred.AccountFingerprint != "" {
		return cred.AccountFingerprint
	}
	return fmt.Sprintf("key-%x", sha256.Sum256([]byte(cred.Secret)))
}

// modelScopeKey identifies ONE MODEL ON ONE ENDPOINT, which is the granularity
// an upstream 429 usually describes.
//
// The group comes first and the model is appended after a "|": a model name is
// caller-supplied and may contain almost anything, including a colon
// (openai/gpt-5:latest), so putting it last keeps a crafted name from forging a
// different scope — trafficlimit splits an override key on its FIRST colon, and
// everything after it is opaque.
func modelScopeKey(group, model string) string { return group + "|" + model }

// capacityBuckets is the admission list.
//
// The model bucket carries NO LIMITS of its own unless an operator writes a
// "model:<group>|<name>" override — it is here so that a model-scoped cooldown
// is actually READ on admission. Concurrency and rate still aggregate at the
// provider and account buckets exactly as before; adding a third bucket with a
// zero limit changes nothing about what is enforced.
func (ip *InferenceProvider) capacityBuckets(p *domainmodel.Provider, cred *credentialsource.Credential, model string) []trafficlimit.Bucket {
	group := capacityGroup(p)
	buckets := []trafficlimit.Bucket{
		ip.capacity.Bucket("provider", group),
		ip.capacity.Bucket("account", accountFingerprint(cred)),
	}
	if model != "" {
		buckets = append(buckets, ip.capacity.Bucket("model", modelScopeKey(group, model)))
	}
	return buckets
}

// cooldownBuckets picks what a 429 parks: THE NARROWEST SCOPE THAT IDENTIFIES
// WHAT THE UPSTREAM REFUSED.
//
// It used to park the whole provider, which is how one model's quota took every
// other model on that endpoint down with it — on this deployment, repeatedly.
// A 429 names a model far more often than it names an endpoint, so the model is
// what gets parked and the sibling models keep flowing.
//
// The exception is a POOL credential, and it is not a compromise: a pool's whole
// mechanism is rotating away from an exhausted token, which requires cooling the
// ACCOUNT so the next attempt picks a different one. Parking the model instead
// would block it across every token in the pool and defeat the rotation. A pool
// knows which account was refused; a provider key does not, so for a provider
// key the model is the finest thing available.
//
// The cost of narrowing: a genuinely endpoint-wide exhaustion now takes one 429
// per model to park fully, instead of one 429 for all of them. That is the
// deliberate trade — a few extra upstream refusals against never again taking
// out models the upstream never complained about.
func (ip *InferenceProvider) cooldownBuckets(p *domainmodel.Provider, cred *credentialsource.Credential, model string) []trafficlimit.Bucket {
	// An organization's own key is the same shape: the 429 is about that org's
	// upstream account, and parking the model would refuse the model for every
	// other organization on the endpoint.
	if cred.IsPool() || cred.IsOrgKey() {
		return []trafficlimit.Bucket{ip.capacity.Bucket("account", accountFingerprint(cred))}
	}
	group := capacityGroup(p)
	if model == "" {
		// Nothing identified the model — an unparsed body, or a route that does
		// not carry one. Falling back to the endpoint keeps a real refusal from
		// being dropped on the floor, which is worse than being too broad.
		return []trafficlimit.Bucket{ip.capacity.Bucket("provider", group)}
	}
	return []trafficlimit.Bucket{ip.capacity.Bucket("model", modelScopeKey(group, model))}
}

// Called before billing admission for the first attempt, and again before each
// credential rotation. Raw credentials never enter the capacity database.
func (ip *InferenceProvider) ReservePassthrough(ctx context.Context, p *domainmodel.Provider, cred *credentialsource.Credential, tokens int64, model string) (*credentialsource.Credential, *trafficlimit.Lease, error) {
	if ip.capacity == nil {
		return cred, nil, nil
	}
	if cred == nil {
		key, err := ip.providerAPIKeyClient.ResolveAPIKey(ctx, p.EncryptedAPIKey, p.PublicID)
		if err != nil {
			return nil, nil, trafficlimit.ErrUnavailable
		}
		cred = credentialsource.ProviderKey(key)
	}
	lease, err := ip.capacity.Acquire(ctx, ip.capacityBuckets(p, cred, model), tokens)
	return cred, lease, err
}

// defaultCooldownMax is the ceiling applied when no configured one is
// available -- a nil config in tests, or a non-positive setting. It matches
// the shipped INFERENCE_COOLDOWN_MAX (60 s), so a provider built without
// a configuration parks no longer than a configured one.
const defaultCooldownMax = 60 * time.Second

// runtimeCooldownMax resolves INFERENCE_COOLDOWN_MAX from the live
// configuration snapshot, so an admin edit applies to the NEXT upstream 429
// rather than the next deployment.
//
// That timing is the whole point. A cooldown is written when an upstream
// refuses us and it parks that provider for every caller until it expires; the
// moment an operator wants this number smaller is while they are watching a
// stale Retry-After hold their own traffic down. Requiring a restart to change
// it means the setting is least reachable exactly when it matters most.
func runtimeCooldownMax() time.Duration {
	if cfg := config.Runtime(); cfg != nil && cfg.InferenceCooldownMax > 0 {
		return cfg.InferenceCooldownMax
	}
	return defaultCooldownMax
}

// cooldownMaxNow is the nil-safe read. A provider built by a test that never
// set the resolver still gets the shipped ceiling rather than a zero one,
// which retryDelay would otherwise read as "no ceiling configured".
func (ip *InferenceProvider) cooldownMaxNow() time.Duration {
	if ip == nil || ip.cooldownMax == nil {
		return defaultCooldownMax
	}
	if d := ip.cooldownMax(); d > 0 {
		return d
	}
	return defaultCooldownMax
}

// retryDelay converts an upstream Retry-After into a cooldown, never
// exceeding maxDelay. Every branch is clamped: an upstream that asks for an
// hour, a date far in the future, and the no-header fallback alike.
func retryDelay(header http.Header, maxDelay time.Duration) time.Duration {
	if maxDelay <= 0 {
		maxDelay = defaultCooldownMax
	}
	raw := header.Get("Retry-After")
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		// Compare in seconds before scaling: a large Retry-After multiplied
		// into a Duration first would overflow int64 and go negative.
		if int64(seconds) >= int64(maxDelay/time.Second) {
			return maxDelay
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		d := time.Until(at)
		if d < time.Second {
			d = time.Second
		}
		return min(d, maxDelay)
	}
	return min(30*time.Second, maxDelay)
}
