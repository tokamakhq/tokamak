package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/apikey"
)

// APIKeyReaperJob periodically hard-deletes expired system API keys so the
// dispatcher's per-run keys (inference / webhook / task auth) don't pile up
// indefinitely. Only system keys are touched — user-created keys keep their
// audit history and are revoked, never reaped.
type APIKeyReaperJob struct {
	service  *apikey.Service
	interval time.Duration
	grace    time.Duration
	log      zerolog.Logger
	stop     chan struct{}
}

// NewAPIKeyReaperJob constructs the reaper with sensible defaults: hourly
// scan, 24h grace before a key is actually removed (so a webhook arriving
// just after expiry can still resolve its audit row).
func NewAPIKeyReaperJob(service *apikey.Service, log zerolog.Logger) *APIKeyReaperJob {
	return &APIKeyReaperJob{
		service:  service,
		interval: time.Hour,
		grace:    24 * time.Hour,
		log:      log.With().Str("component", "apikey-reaper-job").Logger(),
		stop:     make(chan struct{}),
	}
}

// Start kicks off the reaper loop in a background goroutine.
func (j *APIKeyReaperJob) Start() {
	go j.run()
	j.log.Info().
		Dur("interval", j.interval).
		Dur("grace", j.grace).
		Msg("API key reaper job started")
}

// Stop signals the reaper loop to exit.
func (j *APIKeyReaperJob) Stop() {
	close(j.stop)
	j.log.Info().Msg("API key reaper job stopped")
}

func (j *APIKeyReaperJob) run() {
	// Run once at startup so a long-stopped server doesn't have to wait a
	// full interval before clearing accumulated rows.
	j.reap()

	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			j.reap()
		case <-j.stop:
			return
		}
	}
}

func (j *APIKeyReaperJob) reap() {
	if j.service == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	removed, err := j.service.PurgeExpiredSystemKeys(ctx, j.grace)
	if err != nil {
		j.log.Warn().Err(err).Msg("api key reaper sweep failed")
		return
	}
	if removed > 0 {
		j.log.Info().Int64("rows", removed).Msg("reaped expired system api keys")
	}
}
