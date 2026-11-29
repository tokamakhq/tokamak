package jobs

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/user"
)

type ServicePrincipalNamesJob struct {
	service   *user.Service
	directory user.ServicePrincipalDirectory
	log       zerolog.Logger
	interval  time.Duration
	cancel    context.CancelFunc
	wait      sync.WaitGroup
}

func NewServicePrincipalNamesJob(service *user.Service, directory user.ServicePrincipalDirectory, log zerolog.Logger) *ServicePrincipalNamesJob {
	return &ServicePrincipalNamesJob{service: service, directory: directory, log: log, interval: 5 * time.Minute}
}

func (job *ServicePrincipalNamesJob) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	job.wait.Add(1)
	go func() {
		defer job.wait.Done()
		ticker := time.NewTicker(job.interval)
		defer ticker.Stop()
		for {
			refreshCtx, finish := context.WithTimeout(ctx, 2*time.Minute)
			err := job.service.RefreshServicePrincipalNames(refreshCtx, job.directory)
			finish()
			if err != nil && ctx.Err() == nil {
				job.log.Warn().Err(err).Msg("service principal name refresh failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (job *ServicePrincipalNamesJob) Stop() {
	if job.cancel != nil {
		job.cancel()
		job.wait.Wait()
	}
}
