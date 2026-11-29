package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/insightlink"
	"tokamak/core/internal/domain/jobmetrics"
)

// InsightsLinkJob runs the Insights reconciler on a short cadence: new metered rows
// are joined to client sessions (backfill-bounded per tick), weak links inside
// the lookback are re-evaluated, and links older than the telemetry retention
// are swept. Always constructed; a deployment without Insights organizations
// finds nothing to link and the tick is a few cheap queries. Every core
// replica runs this job; the service makes each tick single-owner (a
// non-blocking advisory lock), so a replica that finds another mid-tick
// skips its own.
type InsightsLinkJob struct {
	service  *insightlink.Service
	interval time.Duration
	log      zerolog.Logger
	stop     chan struct{}
	cancel   context.CancelFunc
	done     chan struct{}
}

func NewInsightsLinkJob(service *insightlink.Service, log zerolog.Logger) *InsightsLinkJob {
	if service == nil {
		return nil
	}
	return &InsightsLinkJob{service: service, interval: service.Config().Interval, log: log.With().Str("component", "insights-link-job").Logger(), stop: make(chan struct{})}
}

func (j *InsightsLinkJob) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.done = make(chan struct{})
	go j.run(ctx)
	j.log.Info().Dur("interval", j.interval).Msg("insights link job started")
}

func (j *InsightsLinkJob) Stop() {
	close(j.stop)
	if j.cancel != nil {
		j.cancel()
	}
	if j.done != nil {
		<-j.done
	}
	j.log.Info().Msg("insights link job stopped")
}

func (j *InsightsLinkJob) run(ctx context.Context) {
	defer close(j.done)
	j.tick(ctx)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-j.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			j.tick(ctx)
		}
	}
}

func (j *InsightsLinkJob) tick(ctx context.Context) {
	// A tick may run the whole backfill budget; give it up to five intervals
	// so a large first pass does not get cut off half-applied.
	ctx, cancel := context.WithTimeout(ctx, 5*j.interval)
	defer cancel()
	start := time.Now()
	// The service turns a panic inside the tick into its error; this guard
	// covers the rest of RunOnce, so the loop (and the process) survives.
	defer func() {
		if p := recover(); p != nil {
			j.log.Error().Interface("panic", p).Msg("insights link tick panicked")
			jobmetrics.ObserveRun(jobmetrics.InsightsLink, start, fmt.Errorf("insights link tick panicked"))
		}
	}()
	stats, err := j.service.RunOnce(ctx)
	jobmetrics.ObserveRun(jobmetrics.InsightsLink, start, err)
	if err != nil && ctx.Err() == nil {
		j.log.Warn().Err(err).Msg("insights link tick failed")
	}
	if stats.Skipped {
		j.log.Debug().Msg("another replica holds the insights link tick; skipping")
		return
	}
	if stats.Linked > 0 || stats.Reevaluated > 0 || stats.Swept > 0 {
		j.log.Info().Bool("full_scan", stats.FullScan).Int("linked", stats.Linked).Int("reevaluated", stats.Reevaluated).Int("unchanged", stats.Unchanged).Int64("swept", stats.Swept).
			Int("request", stats.ByTier[insightlink.TierRequest]).Int("session", stats.ByTier[insightlink.TierSession]).
			Int("launch", stats.ByTier[insightlink.TierLaunch]).Int("window", stats.ByTier[insightlink.TierWindow]).Int("none", stats.ByTier[insightlink.TierNone]).
			Msg("insights link tick")
	}
}
