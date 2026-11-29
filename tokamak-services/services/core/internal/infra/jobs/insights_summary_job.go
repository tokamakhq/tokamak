package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/jobmetrics"
)

type insightsSummaryWorker interface {
	SummarizePending(context.Context) (int, error)
	SweepCaptures(context.Context, time.Duration) (int64, error)
}

// InsightsSummaryJob turns captured prompts into session summaries on a short
// cadence and sweeps captures that outlived their retention. Which model a
// session is summarised with is the organization's choice (its internal model
// in the platform console) or the deployment default; sessions of
// organizations with neither are left out of the sweep and their captures
// expire unsummarised.
type InsightsSummaryJob struct {
	service   insightsSummaryWorker
	interval  time.Duration
	retention time.Duration
	log       zerolog.Logger
	stop      chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
}

func NewInsightsSummaryJob(service *insightsummary.Service, interval, retention time.Duration, log zerolog.Logger) *InsightsSummaryJob {
	if interval < 30*time.Second {
		interval = 2 * time.Minute
	}
	if retention <= 0 {
		retention = insightsummary.DefaultCaptureRetention
	}
	return &InsightsSummaryJob{service: service, interval: interval, retention: retention, log: log.With().Str("component", "insights-summary-job").Logger(), stop: make(chan struct{})}
}

func (j *InsightsSummaryJob) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.done = make(chan struct{})
	go j.run(ctx)
	j.log.Info().Dur("interval", j.interval).Dur("capture_retention", j.retention).Msg("insights summary job started")
}

func (j *InsightsSummaryJob) Stop() {
	close(j.stop)
	if j.cancel != nil {
		j.cancel()
	}
	if j.done != nil {
		<-j.done
	}
	j.log.Info().Msg("insights summary job stopped")
}

func (j *InsightsSummaryJob) run(ctx context.Context) {
	defer close(j.done)
	j.sweep(ctx)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-j.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			j.sweep(ctx)
		}
	}
}

func (j *InsightsSummaryJob) sweep(ctx context.Context) {
	// Freshness (jobmetrics): one run is the generation pass and the capture
	// sweep together; it succeeded when neither failed.
	start := time.Now()
	var runErr error
	defer func() { jobmetrics.ObserveRun(jobmetrics.InsightsSummary, start, runErr) }()
	generationCtx, cancelGeneration := context.WithTimeout(ctx, j.interval)
	n, err := j.service.SummarizePending(generationCtx)
	cancelGeneration()
	runErr = err
	if err != nil && ctx.Err() == nil {
		j.log.Warn().Err(err).Msg("insights summary sweep failed")
	}
	// Retention has a separate budget: a slow/outage generation pass must not
	// keep raw prompts past their retention just because its budget ran out.
	cleanupCtx, cancelCleanup := context.WithTimeout(ctx, 15*time.Second)
	defer cancelCleanup()
	dropped, err := j.service.SweepCaptures(cleanupCtx, j.retention)
	if runErr == nil {
		runErr = err
	}
	if err != nil && ctx.Err() == nil {
		j.log.Warn().Err(err).Msg("insights capture sweep failed")
	}
	if n > 0 || dropped > 0 {
		j.log.Info().Int("summarised", n).Int64("captures_dropped", dropped).Msg("insights summary sweep")
	}
}
