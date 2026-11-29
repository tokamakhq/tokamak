package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/budgetalerts"
)

// BudgetAlertJob drains the notification outbox that budget threshold
// crossings fill at settlement. Every core pod runs it; the outbox lease makes
// concurrent dispatchers take disjoint rows.
type BudgetAlertJob struct {
	service      *budgetalerts.Service
	interval     time.Duration
	log          zerolog.Logger
	stop         chan struct{}
	done         chan struct{}
	webhooksDone chan struct{}
}

func NewBudgetAlertJob(service *budgetalerts.Service, interval time.Duration, log zerolog.Logger) *BudgetAlertJob {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &BudgetAlertJob{
		service:      service,
		interval:     interval,
		log:          log.With().Str("component", "budget-alert-job").Logger(),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
		webhooksDone: make(chan struct{}),
	}
}

func (j *BudgetAlertJob) Start() {
	go j.run()
	go j.runWebhooks()
	j.log.Info().Dur("interval", j.interval).Bool("email", j.service.EmailConfigured()).Msg("budget alert job started")
}

func (j *BudgetAlertJob) Stop() {
	close(j.stop)
	<-j.done
	<-j.webhooksDone
}

func (j *BudgetAlertJob) runWebhooks() {
	defer close(j.webhooksDone)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		j.webhookTick()
		select {
		case <-ticker.C:
		case <-j.stop:
			return
		}
	}
}

func (j *BudgetAlertJob) webhookTick() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := j.service.Webhooks.Rekey(ctx); err != nil {
		j.log.Warn().Err(err).Msg("webhook rekey sweep failed; retain previous encryption key")
	}
	for {
		count, err := j.service.Webhooks.DispatchOnce(ctx)
		if err != nil {
			j.log.Warn().Err(err).Msg("webhook sweep failed")
			return
		}
		if count == 0 {
			return
		}
	}
}

func (j *BudgetAlertJob) run() {
	defer close(j.done)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		j.tick()
		select {
		case <-ticker.C:
		case <-j.stop:
			return
		}
	}
}

func (j *BudgetAlertJob) tick() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// Keep claiming until a pass finds nothing due. Every claimed row leaves
	// the due set — delivered, closed, or rescheduled into the future — so the
	// loop ends, and a batch with unloadable rows does not end the tick early.
	for {
		n, err := j.service.DispatchOnce(ctx)
		if err != nil {
			j.log.Warn().Err(err).Msg("budget alert sweep failed")
			return
		}
		if n == 0 {
			return
		}
	}
}
