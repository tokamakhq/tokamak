# Claude Pool operator runbook

Source-reviewed at `4fe1d0a4` on 2026-10-05. This is a procedure,
not evidence that a deployed pool or rotation has been tested.

## Before changing anything

Assign an incident owner, identify the band, deployed SHA, organization and
credential ID, and record the intended change and rollback. Read the
[admin guide](../../../tokamak-docs/content/docs/admin/claude-pool.mdx) and
[native-model reference](claude-native-models.md). Use the platform console's
Organizations → Claude Pool surface; pooled secrets are server-only, write-only
credentials. Never copy tokens, ciphertexts or real account data into tickets,
screenshots, shell history or test fixtures. Testing live inference or rotating
a credential is a mutation and needs a separately authorized test/change window.

## Failed account or exhausted capacity

| Observation | Operator response |
|---|---|
| 401/403, credential becomes `invalid` | Confirm the provider account and token with its owner. Register a fresh token through the supported panel, validate it, then pause/revoke the obsolete row. Do not repeatedly resume an invalid credential without fixing its cause. |
| Real 429 / retry-after | Honor the cooldown. It is account capacity, not proof of a revoked key. Multiple tokens for the same upstream account do not create independent capacity. |
| Shape-related 429 | Check eligibility and raw request identity; do not rewrite the customer's body to make it look like Claude Code. The selector distinguishes shape rejection from a true rate limit. |
| Decrypt failure after rollout | Check key IDs and key-ring convergence on every replica before invalidating credentials. A replica lacking the current key skips that row; replacing the token does not fix a missing encryption key. |
| No eligible credentials | Check platform/org switches, paused/revoked rows, utilization and HTTPS allowlisted endpoint. Confirm configured provider-key fallback and its pricing/credit prerequisites. |

Use the panel's observed five-hour/seven-day utilization, last use and cooldown,
plus request error/latency and credential-source analytics. These are not a
guaranteed future capacity estimate. Defaults in core config are utilization
ceiling `0.9`, affinity TTL `60s`, and max retries `2`; verify applied deployment
configuration instead of assuming defaults. More retries are not more capacity.
Do not release upstream cooldowns simply to force a saturated account into use.

For containment, pause the affected row or disable the organization's pool,
after checking that its normal provider path can serve traffic. Both are
explicit operator mutations. Do not disable billing or usage limits to restore
pool service: admission, settlement and `token_usage` remain the normal path.

## Replace a subscription token

1. Obtain a fresh setup-token from the account owner via the approved secret
   channel. The registration validator makes an upstream request; schedule it.
2. Register under the intended organization with a useful nonsecret alias.
   Never extract the old secret from the database or send a pooled token to a client.
3. In the authorized window, check controlled eligible traffic and the recorded
   credential source; provider fallback alone is not proof the new token works.
4. Pause the old row while verifying recovery, then revoke it when accepted.
   Revocation is terminal. Record IDs and outcomes, not secret values.

## Rotate the at-rest encryption key

This is different from replacing a provider token. The key family is also used
by BYOK and capture; inventory every consumer before retiring any old key.

- Current: `TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY` and
  `TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID`.
- Previous decrypt key: `TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_PREVIOUS` and
  `TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID_PREVIOUS`.
- Never reuse a key ID for different material. Keep secret values in the secret
  manager, not Git. Check backup/restore requirements before deleting material.

Use a reviewed two-key rollout: first distribute the new decrypt key to all
replicas while keeping the old write key, then switch all replicas to the new
write key while retaining the old decrypt key. The two configured slots must
contain distinct, matching IDs/material throughout. During mixed write-key
rollout, rekey jobs can rewrite in either direction; do not retire either key
until all writers agree and recovery evidence is collected.

The Pool rekey job runs at boot and hourly in batches of 200 when enabled.
BYOK has its own hourly rekey work. Verify completion using nonsecret key-ID
counts and job results across every dependent store; capture retention/recovery
must be accounted for separately, not assumed to share the Pool sweep. Missing
decrypt keys leave rows unchanged for a later sweep. Preserve legacy decrypt
material while legacy rows or retained backups still require it.

Rollback must retain every key needed to decrypt already-rewritten rows. Rolling
back just the binary/old secret after writes have used the new key is unsafe.
Only remove the previous key after reviewed evidence covers every consumer and
the agreed backup recovery horizon.

## Implementation evidence

- [selection and rejection handling](../../services/core/internal/domain/claudepool/session.go)
- [administration and rekey](../../services/core/internal/domain/claudepool/service.go)
- [cipher validation](../../services/core/internal/infra/claudepool/cipher.go)
- [rekey schedule](../../services/core/internal/infra/jobs/claude_pool_rekey_job.go)
- [configuration](../../services/core/internal/config/config.go)
- [BYOK maintenance](byok.md)
