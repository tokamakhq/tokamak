package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/responseroute"
)

// ResponseRouteReaperJob prunes response_routes — the index that remembers
// which provider minted a Responses-API id — once the rows are older than the
// retention window. Every successful POST /v1/responses writes one row and
// nothing else ever removes it (a DELETE is forwarded to the provider, not
// mirrored locally), so without this sweep the table grows without bound. A
// provider keeps a stored response for a bounded time (OpenAI: 30 days); a
// route older than that could only ever resolve to the provider's own 404.
type ResponseRouteReaperJob struct {
	routes    responseroute.Repository
	interval  time.Duration
	retention time.Duration
	log       zerolog.Logger
	stop      chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
}

// maxRetentionDays bounds the configured window: ten years is already far past
// any provider's retention, and it keeps the day→Duration conversion from
// overflowing into a negative window that would prune everything.
const maxRetentionDays = 3650

// NewResponseRouteReaperJob constructs the reaper: one sweep at start, then
// daily; retention is RESPONSE_ROUTE_RETENTION_DAYS (default 30).
func NewResponseRouteReaperJob(routes responseroute.Repository, retentionDays int, log zerolog.Logger) *ResponseRouteReaperJob {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	if retentionDays > maxRetentionDays {
		retentionDays = maxRetentionDays
	}
	return &ResponseRouteReaperJob{
		routes:    routes,
		interval:  24 * time.Hour,
		retention: time.Duration(retentionDays) * 24 * time.Hour,
		log:       log.With().Str("component", "response-route-reaper-job").Logger(),
		stop:      make(chan struct{}),
	}
}

// Start kicks off the reaper loop in a background goroutine.
func (j *ResponseRouteReaperJob) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.done = make(chan struct{})
	go j.run(ctx)
	j.log.Info().Dur("interval", j.interval).Dur("retention", j.retention).Msg("response route reaper job started")
}

// Stop cancels an in-flight sweep and waits for the loop to exit, so shutdown
// never proceeds into database teardown with a DELETE still running.
func (j *ResponseRouteReaperJob) Stop() {
	close(j.stop)
	if j.cancel != nil {
		j.cancel()
	}
	if j.done != nil {
		<-j.done
	}
	j.log.Info().Msg("response route reaper job stopped")
}

func (j *ResponseRouteReaperJob) run(ctx context.Context) {
	defer close(j.done)
	j.reap(ctx)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.reap(ctx)
		case <-j.stop:
			return
		}
	}
}

func (j *ResponseRouteReaperJob) reap(parent context.Context) {
	if j.routes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	removed, err := j.routes.Prune(ctx, time.Now().Add(-j.retention))
	if err != nil {
		if parent.Err() == nil {
			j.log.Warn().Err(err).Msg("response route reaper sweep failed")
		}
		return
	}
	if removed > 0 {
		j.log.Info().Int64("rows", removed).Msg("pruned expired response routes")
	}
}
