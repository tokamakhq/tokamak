package infrastructure

import (
	"fmt"
	"sync"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/infra/database/repository/trafficlimitrepo"
)

// livePolicy resolves INFERENCE_TRAFFIC_POLICY from the runtime snapshot on
// every admission decision, so an admin edit applies to the next request.
//
// PARSING IS CACHED ON THE RAW STRING, not done per call. The policy is read
// once per bucket and a request takes several, so re-decoding the JSON each
// time would put a parse on the hot admission path for a value that changes
// perhaps monthly. The cache key is the raw setting itself: when the snapshot
// publishes a new value the string differs and the next read re-parses, so
// there is nothing to invalidate.
//
// A value that fails to parse keeps the LAST GOOD policy rather than falling
// back to defaults. Defaults are far tighter than any deployment that has
// tuned these numbers, so silently adopting them on a bad write would look
// like a sudden outage; adminconfig validates before storing, so reaching this
// branch at all means something bypassed that path.
type livePolicy struct {
	mu     sync.RWMutex
	raw    string
	parsed trafficlimit.Policy
}

func (l *livePolicy) get() trafficlimit.Policy {
	raw := ""
	if cfg := config.Runtime(); cfg != nil {
		raw = cfg.InferenceTrafficPolicy
	}

	l.mu.RLock()
	if raw == l.raw {
		p := l.parsed
		l.mu.RUnlock()
		return p
	}
	l.mu.RUnlock()

	parsed, err := trafficlimit.ParsePolicy(raw)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		// Record the raw string anyway so a persistently bad value is parsed
		// once rather than on every request, and keep serving what worked.
		l.raw = raw
		return l.parsed
	}
	l.raw, l.parsed = raw, parsed
	return parsed
}

func ProvideTrafficLimit(db *gorm.DB, cfg *config.Config) (*trafficlimit.Service, error) {
	// Parsed once here so a malformed BOOT value still fails the boot, exactly
	// as it did before the setting became editable. Only admin edits are
	// applied online, and those are validated at the write boundary.
	seed, err := trafficlimit.ParsePolicy(cfg.InferenceTrafficPolicy)
	if err != nil {
		return nil, fmt.Errorf("INFERENCE_TRAFFIC_POLICY: %w", err)
	}
	live := &livePolicy{raw: cfg.InferenceTrafficPolicy, parsed: seed}
	return trafficlimit.NewLive(trafficlimitrepo.New(db), live.get, uuid.NewString), nil
}
