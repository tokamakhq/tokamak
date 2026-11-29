package ledger

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
)

// The dispute discovery watermark (plan §5.7). One row per
// provider; the pass reads it at the start and writes it at the end, in its own
// transaction after the last item's settlement committed.

// ReadDisputeDiscoveryWatermark returns the provider's row, or found=false.
func (s *Store) ReadDisputeDiscoveryWatermark(ctx context.Context, provider billing.ProviderName) (billing.DisputeDiscoveryWatermark, bool, error) {
	if !provider.Valid() {
		return billing.DisputeDiscoveryWatermark{}, false, billing.ErrInvalidRequest("a provider is required to read a discovery watermark")
	}
	var (
		out      = billing.DisputeDiscoveryWatermark{Provider: provider}
		seconds  int
		advanced *time.Time
	)
	err := s.pool.QueryRow(ctx, `
SELECT updated_at, window_seconds, advanced_at
FROM dispute_discovery_watermarks WHERE provider = $1`, string(provider)).
		Scan(&out.UpdatedAt, &seconds, &advanced)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.DisputeDiscoveryWatermark{}, false, nil
	}
	if err != nil {
		return billing.DisputeDiscoveryWatermark{}, false, billing.ErrInternal("read dispute discovery watermark", err)
	}
	out.Window = time.Duration(seconds) * time.Second
	out.AdvancedAt = advanced
	return out, true, nil
}

// PutDisputeDiscoveryWatermark upserts the row. `window_seconds` has a CHECK > 0,
// so a zero window is refused here with a message rather than as a driver error.
func (s *Store) PutDisputeDiscoveryWatermark(ctx context.Context, wm billing.DisputeDiscoveryWatermark) error {
	if !wm.Provider.Valid() {
		return billing.ErrInvalidRequest("a provider is required to write a discovery watermark")
	}
	if wm.Window <= 0 || wm.UpdatedAt.IsZero() {
		return billing.ErrInvalidRequest("a discovery watermark needs a positive window and a timestamp")
	}
	if _, err := s.pool.Exec(ctx, `
INSERT INTO dispute_discovery_watermarks (provider, updated_at, window_seconds, advanced_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (provider) DO UPDATE SET
  updated_at = excluded.updated_at, window_seconds = excluded.window_seconds, advanced_at = excluded.advanced_at
-- The watermark only ADVANCES: a stale write from a retried or overlapping pass
-- (two sweep instances, a lease handed over mid-pass) must not move it back and
-- make the next pass re-list a window that was already settled.
WHERE dispute_discovery_watermarks.updated_at <= excluded.updated_at`,
		string(wm.Provider), wm.UpdatedAt.UTC(), int(wm.Window/time.Second), wm.AdvancedAt); err != nil {
		return translateCommitError(err)
	}
	return nil
}
