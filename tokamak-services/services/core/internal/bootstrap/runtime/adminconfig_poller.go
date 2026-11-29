package runtime

import (
	"context"
	"errors"
	"time"

	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/infra/logger"
)

// adminConfigPollInterval bounds how stale another replica's view of a
// platform-settings write can be. The writing replica applies instantly; the
// rest converge within one tick.
const adminConfigPollInterval = 30 * time.Second

// snapshotRebuilder is the slice of *adminconfig.Service the poller needs;
// narrowed for testability.
type snapshotRebuilder interface {
	Fingerprint(ctx context.Context) (string, error)
	RebuildSnapshot(ctx context.Context) error
}

// startAdminConfigPoller watches the admin_config store fingerprint and
// republishes the runtime configuration snapshot when it changes, so
// hot-reloadable settings written on any replica reach every replica online.
// It refreshes per-process state, so it runs in every core-binary process
// regardless of job-owner mode — deliberately not a runJob singleton.
func startAdminConfigPoller(ctx context.Context, svc snapshotRebuilder) {
	if svc == nil {
		return
	}
	go func() {
		log := logger.GetLogger()
		last, err := svc.Fingerprint(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("platform settings poller: initial fingerprint failed; will retry")
		}
		ticker := time.NewTicker(adminConfigPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				last = adminConfigPollTick(ctx, svc, last)
			}
		}
	}()
}

// adminConfigPollTick performs one poll cycle and returns the fingerprint to
// carry into the next one. The fingerprint only advances past a change once a
// snapshot was actually published for it: a rebuild that could not publish
// (ErrSnapshotNotPublished, e.g. a transient store failure) keeps the old
// fingerprint so the SAME change is retried on the next tick — otherwise a
// single failed rebuild would leave every replica permanently stale until an
// unrelated later write. A rejection report, by contrast, means the snapshot
// WAS published (minus invalid overrides); retrying would rebuild the
// identical snapshot, so the fingerprint advances.
func adminConfigPollTick(ctx context.Context, svc snapshotRebuilder, last string) string {
	log := logger.GetLogger()
	fp, err := svc.Fingerprint(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("platform settings poller: fingerprint failed")
		return last
	}
	if fp == last {
		return last
	}
	if err := svc.RebuildSnapshot(ctx); err != nil {
		if errors.Is(err, adminconfig.ErrSnapshotNotPublished) {
			log.Warn().Err(err).Msg("platform settings poller: snapshot not published; will retry")
			return last
		}
		log.Warn().Err(err).Msg("platform settings poller: snapshot rebuilt with rejected overrides")
		return fp
	}
	log.Info().Msg("platform settings poller: runtime snapshot refreshed")
	return fp
}
