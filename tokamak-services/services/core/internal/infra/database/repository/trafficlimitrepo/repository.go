package trafficlimitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"tokamak/core/internal/domain/trafficlimit"
)

type Repository struct{ db *gorm.DB }

func New(db *gorm.DB) *Repository { return &Repository{db} }

// Acquire admits one request against every bucket, or refuses it with the
// first bucket's refusal in key order. It is FOUR round trips whatever the
// bucket count: BEGIN, one statement taking the sorted
// advisory locks, one set-based statement that reads every bucket's state,
// decides, and writes only when nothing refused, then COMMIT. It used to be
// six statements per bucket (20 for 3 buckets, 26 for 4) under the same locks.
//
// Why two statements and not one: in READ COMMITTED a statement's snapshot is
// taken when it starts. The counts must be read AFTER the locks are held, or
// a replica that committed while this one waited on a lock would be invisible
// (a stale CTE). So the locks are their own statement, and the decision
// statement starts once they are granted, exactly as the per-statement reads
// did before. The semantics are unchanged: the same lock order, the same
// per-bucket check order (cooldown, then concurrency, then rate), the same
// first refusal in sorted key order, the switches suppressing the refusal
// only, and no write at all when anything refused.
func (r *Repository) Acquire(ctx context.Context, id string, buckets []trafficlimit.Bucket, tokens int64, ttl time.Duration) error {
	buckets = append([]trafficlimit.Bucket(nil), buckets...)
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Key < buckets[j].Key })
	n := len(buckets)
	keys := make([]string, n)
	concurrent, rpm, tpm := make([]int64, n), make([]int64, n), make([]int64, n)
	noCooldown, noConcurrency, noRate := make([]bool, n), make([]bool, n), make([]bool, n)
	for i, b := range buckets {
		if i > 0 && b.Key == buckets[i-1].Key {
			return fmt.Errorf("duplicate traffic bucket")
		}
		keys[i] = b.Key
		concurrent[i], rpm[i], tpm[i] = b.Limit.Concurrent, b.Limit.RPM, b.Limit.TPM
		noCooldown[i], noConcurrency[i], noRate[i] = b.Enforcement.DisableCooldown, b.Enforcement.DisableConcurrency, b.Enforcement.DisableRate
	}
	keyArray := textArray(keys)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// unnest emits the (sorted) array in order, so the locks are taken in
		// key order, as the one-statement-per-key loop took them.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(k,731)) FROM unnest(?::text[]) AS k`, keyArray).Error; err != nil {
			return err
		}
		var refused []struct {
			Code       string
			RetryAfter int
		}
		if err := tx.Raw(acquireStatement,
			keyArray, int64Array(concurrent), int64Array(rpm), int64Array(tpm),
			boolArray(noCooldown), boolArray(noConcurrency), boolArray(noRate),
			tokens, tokens,
			id, int64(ttl.Seconds()), tokens,
		).Scan(&refused).Error; err != nil {
			return err
		}
		if len(refused) > 0 {
			return &trafficlimit.Refusal{Code: refused[0].Code, RetryAfter: refused[0].RetryAfter}
		}
		return nil
	})
}

// acquireStatement reads, decides and writes for every bucket in one
// statement. Each data-modifying CTE is guarded by NOT EXISTS (refusal), so a
// refused admission writes nothing; they all see the one snapshot taken after
// the locks, and they touch disjoint rows (expired leases and past windows
// are deleted, a new lease and the current window are written).
//
// Parameters, in order: keys, concurrent, rpm, tpm, disable_cooldown,
// disable_concurrency, disable_rate (arrays in sorted key order), tokens
// twice for the rate check, then lease id, TTL seconds and tokens for
// the writes.
const acquireStatement = `WITH b AS (
    SELECT key, ord, concurrent, rpm, tpm, no_cooldown, no_concurrency, no_rate
    FROM unnest(?::text[], ?::bigint[], ?::bigint[], ?::bigint[], ?::boolean[], ?::boolean[], ?::boolean[])
        WITH ORDINALITY AS t(key, concurrent, rpm, tpm, no_cooldown, no_concurrency, no_rate, ord)
), state AS (
    SELECT b.*,
        (SELECT count(*) FROM inference_capacity_leases l WHERE l.scope_key=b.key AND l.expires_at>clock_timestamp()) AS active,
        COALESCE((SELECT w.requests FROM inference_capacity_windows w WHERE w.scope_key=b.key AND w.window_start=date_trunc('minute',now())),0) AS requests,
        COALESCE((SELECT w.tokens FROM inference_capacity_windows w WHERE w.scope_key=b.key AND w.window_start=date_trunc('minute',now())),0) AS window_tokens,
        COALESCE((SELECT CEIL(EXTRACT(EPOCH FROM (c.cooldown_until-clock_timestamp()))) FROM inference_capacity_cooldowns c WHERE c.scope_key=b.key),0) AS cooldown
    FROM b
), verdict AS (
    SELECT ord, cooldown, CASE
        WHEN NOT no_cooldown AND cooldown > 0 THEN 'upstream_cooldown'
        WHEN NOT no_concurrency AND concurrent > 0 AND active >= concurrent THEN 'concurrency_limit'
        WHEN NOT no_rate AND ((rpm > 0 AND requests >= rpm) OR (tpm > 0 AND (?::bigint > tpm OR window_tokens > tpm - ?::bigint))) THEN 'rate_limit'
    END AS code
    FROM state
), refusal AS (
    SELECT code, CASE code
        WHEN 'upstream_cooldown' THEN cooldown::int
        WHEN 'concurrency_limit' THEN 2
        ELSE GREATEST(1, CEIL(EXTRACT(EPOCH FROM (date_trunc('minute',now())+interval '1 minute'-clock_timestamp())))::int)
    END AS retry_after
    FROM verdict WHERE code IS NOT NULL ORDER BY ord LIMIT 1
), pruned_leases AS (
    DELETE FROM inference_capacity_leases
    WHERE scope_key IN (SELECT key FROM b) AND expires_at<=clock_timestamp() AND NOT EXISTS (SELECT 1 FROM refusal)
    RETURNING 1
), pruned_windows AS (
    DELETE FROM inference_capacity_windows
    WHERE scope_key IN (SELECT key FROM b) AND window_start<date_trunc('minute',now()) AND NOT EXISTS (SELECT 1 FROM refusal)
    RETURNING 1
), leased AS (
    INSERT INTO inference_capacity_leases(lease_id,scope_key,expires_at)
    SELECT ?::uuid, key, clock_timestamp()+(?::bigint * interval '1 second') FROM b WHERE NOT EXISTS (SELECT 1 FROM refusal)
    RETURNING 1
), counted AS (
    INSERT INTO inference_capacity_windows(scope_key,window_start,requests,tokens)
    SELECT key, date_trunc('minute',now()), 1, ?::bigint FROM b WHERE NOT EXISTS (SELECT 1 FROM refusal)
    ON CONFLICT(scope_key,window_start) DO UPDATE SET requests=inference_capacity_windows.requests+1,tokens=inference_capacity_windows.tokens+EXCLUDED.tokens
    RETURNING 1
)
SELECT code, retry_after FROM refusal`

// textArray renders a Postgres text[] literal. Every element is quoted and
// its backslashes and double quotes escaped, so a scope key can hold any
// character without changing the array. Passed as one string parameter and
// cast in SQL, which keeps it independent of how the driver binds slices.
func textArray(values []string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, v := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		for _, r := range v {
			if r == '"' || r == '\\' {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func int64Array(values []int64) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.FormatInt(v, 10)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func boolArray(values []bool) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.FormatBool(v)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (r *Repository) Renew(ctx context.Context, id string, ttl time.Duration) error {
	result := r.db.WithContext(ctx).Exec(`UPDATE inference_capacity_leases SET expires_at=clock_timestamp()+(? * interval '1 second') WHERE lease_id=?::uuid AND expires_at>clock_timestamp()`, int64(ttl.Seconds()), id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errors.New("capacity lease lost")
	}
	return nil
}
func (r *Repository) Release(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Exec(`DELETE FROM inference_capacity_leases WHERE lease_id=?::uuid`, id).Error
}
func (r *Repository) Cooldown(ctx context.Context, keys []string, d time.Duration) error {
	sort.Strings(keys)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, key := range keys {
			if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?,731))`, key).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO inference_capacity_cooldowns(scope_key,cooldown_until) VALUES (?,clock_timestamp()+(? * interval '1 second')) ON CONFLICT(scope_key) DO UPDATE SET cooldown_until=GREATEST(inference_capacity_cooldowns.cooldown_until,EXCLUDED.cooldown_until)`, key, int64(d.Seconds())).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
