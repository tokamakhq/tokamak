package postgres

import (
	"context"
	"sync"
	"time"
)

// api_keys.last_used_at is debounced.
//
// Every successful API-key validation used to run
// `UPDATE api_keys SET last_used_at = now()`, so a client looping on one key
// wrote one dead tuple (and its WAL) per request: 15.3M updates on one table in
// the October 2026 prod measurement, almost all from one client asking for a
// model that does not exist. The column is a "recently used" indicator for key
// listings and agent directories, never billing or authorization evidence, so
// it only has to be accurate to within an interval:
//
//   - the UPDATE is conditional, so a row stamped within the interval is not
//     rewritten (no tuple, no WAL) even when another replica already stamped it;
//   - a small bounded per-process map remembers which keys this replica stamped
//     recently, so most validations skip the round trip entirely.
//
// last_used_at therefore reads "used within the last APIKeyLastUsedInterval"
// (API_KEY_LAST_USED_INTERVAL, default 5m). An interval of zero restores the
// unconditional write on every validation.
//
// Only an ACCEPTED credential is stamped: the call sits after every refusal in
// ValidateAPIKey (revoked, disabled, expired, pending/failed provisioning,
// unavailable default team), exactly where the unconditional write was.

// lastUsedMaxKeys bounds the per-process map. Keys are API-key row ids that
// just passed validation, so the map cannot be grown by an unauthenticated
// caller; the bound covers a fleet of legitimately active keys.
const lastUsedMaxKeys = 65536

// lastUsedDebouncer remembers when this process last stamped each key.
type lastUsedDebouncer struct {
	mu      sync.Mutex
	stamped map[string]time.Time
	max     int
}

func newLastUsedDebouncer(max int) *lastUsedDebouncer {
	if max <= 0 {
		max = lastUsedMaxKeys
	}
	return &lastUsedDebouncer{stamped: make(map[string]time.Time), max: max}
}

// claim reports whether key is due a stamp at now and, when it is, records now
// so that concurrent validations of the same key do not all write.
func (d *lastUsedDebouncer) claim(key string, now time.Time, interval time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if at, ok := d.stamped[key]; ok && now.Sub(at) < interval && !now.Before(at) {
		return false
	}
	if _, ok := d.stamped[key]; !ok && len(d.stamped) >= d.max {
		d.evictLocked(now, interval)
	}
	d.stamped[key] = now
	return true
}

// forget drops key, so a failed write is retried on the next validation.
func (d *lastUsedDebouncer) forget(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.stamped, key)
}

// evictLocked drops entries whose interval has passed; when none has, it drops
// everything. Forgetting an entry only costs one conditional UPDATE that the
// database then answers without writing, so the crude clear is safe.
func (d *lastUsedDebouncer) evictLocked(now time.Time, interval time.Duration) {
	for k, at := range d.stamped {
		if now.Sub(at) >= interval || now.Before(at) {
			delete(d.stamped, k)
		}
	}
	if len(d.stamped) >= d.max {
		d.stamped = make(map[string]time.Time, d.max)
	}
}

func (d *lastUsedDebouncer) len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.stamped)
}

// touchAPIKeyLastUsed stamps an accepted key's last_used_at, at most once per
// interval. Best effort, like the write it replaces: a failure never refuses
// the credential.
func (s *Store) touchAPIKeyLastUsed(ctx context.Context, keyID string) {
	if keyID == "" {
		return
	}
	interval := s.lastUsedInterval
	if interval <= 0 || s.lastUsed == nil {
		_, _ = s.db.ExecContext(ctx, "UPDATE api_keys SET last_used_at = now() WHERE id = $1", keyID)
		return
	}
	if !s.lastUsed.claim(keyID, time.Now(), interval) {
		return
	}
	// The predicate is what keeps a multi-replica fleet at one write per key
	// per interval: a row another replica stamped recently matches nothing,
	// and Postgres writes no new tuple for it.
	if _, err := s.db.ExecContext(ctx, `
UPDATE api_keys SET last_used_at = now()
WHERE id = $1
  AND (last_used_at IS NULL OR last_used_at < now() - ($2::double precision * interval '1 second'))`,
		keyID, interval.Seconds()); err != nil {
		s.lastUsed.forget(keyID)
	}
}
