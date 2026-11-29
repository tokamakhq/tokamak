package usagereport

import (
	"context"
	"fmt"
	"time"

	"tokamak/core/internal/domain/jobmetrics"
)

// Job drives the service in the background: it generates queued reports
// every interval, and every periodic interval queues the scheduled monthly
// reports and sends their announcements.
type Job struct {
	svc      *Service
	interval time.Duration
	periodic time.Duration
	stop     chan struct{}
	done     chan struct{}
}

// NewJob builds the job; zero intervals take 5 s and 5 min.
func NewJob(svc *Service, interval, periodic time.Duration) *Job {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if periodic <= 0 {
		periodic = 5 * time.Minute
	}
	return &Job{svc: svc, interval: interval, periodic: periodic, stop: make(chan struct{}), done: make(chan struct{})}
}

// Start begins the loop.
func (j *Job) Start() {
	go func() {
		defer close(j.done)
		t := time.NewTicker(j.interval)
		defer t.Stop()
		var last time.Time
		for {
			j.tick(&last)
			select {
			case <-t.C:
			case <-j.stop:
				return
			}
		}
	}()
}

// tick is one pass. Each phase recovers its own panic, so a panic while
// scheduling or announcing still lets the queued reports be generated (and
// the reverse); RunOnce already fails the report whose build panicked.
func (j *Job) tick(last *time.Time) {
	start := time.Now()
	var failed error
	defer func() { jobmetrics.ObserveRun(jobmetrics.UsageReport, start, failed) }()
	ctx := context.Background()
	if time.Since(*last) >= j.periodic {
		*last = time.Now()
		j.guard("schedule", &failed, func() error {
			n, err := j.svc.ScheduleOnce(ctx)
			if err != nil {
				j.svc.log.Warn().Err(err).Msg("scheduling monthly usage reports failed")
			} else if n > 0 {
				j.svc.log.Info().Int("queued", n).Msg("monthly usage reports queued")
			}
			return err
		})
		j.guard("notify", &failed, func() error {
			_, err := j.svc.NotifyOnce(ctx)
			if err != nil {
				j.svc.log.Warn().Err(err).Msg("usage report emails failed")
			}
			return err
		})
	}
	j.guard("generate", &failed, func() error {
		for j.svc.RunOnce(ctx) {
		}
		return nil
	})
}

// guard runs one phase of a tick; an error or a recovered panic is recorded
// in failed for the run metric.
func (j *Job) guard(phase string, failed *error, fn func() error) {
	defer func() {
		if p := recover(); p != nil {
			j.svc.log.Error().Str("phase", phase).Interface("panic", p).Msg("usage report job pass panicked")
			*failed = fmt.Errorf("usage report job %s phase panicked", phase)
		}
	}()
	if err := fn(); err != nil {
		*failed = err
	}
}

// Stop ends the loop and waits for it.
func (j *Job) Stop() {
	select {
	case <-j.done:
		return
	default:
	}
	close(j.stop)
	<-j.done
}
