package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/orgcredential"
)

// BYOKMaintenanceJob keeps organizations' own provider keys healthy in the
// background (bring your own key):
//
//   - hourly, it re-seals keys that are not under the current encryption key,
//     so a previous key can be retired after a rotation;
//   - once a day, it re-checks every active key against its provider, free of
//     charge: a rejected key is disabled and a model the account lost stops
//     serving from it, before a member's request finds out.
//
// Runs on the core that owns background work; inert without a service.
type BYOKMaintenanceJob struct {
	service     *orgcredential.Service
	interval    time.Duration
	verifyEvery time.Duration
	batch       int
	lastVerify  time.Time
	log         zerolog.Logger
	stop        chan struct{}
}

// NewBYOKMaintenanceJob constructs the job.
func NewBYOKMaintenanceJob(service *orgcredential.Service, log zerolog.Logger) *BYOKMaintenanceJob {
	return &BYOKMaintenanceJob{
		service:     service,
		interval:    time.Hour,
		verifyEvery: 24 * time.Hour,
		batch:       200,
		lastVerify:  time.Now(), // the first daily check runs a day after boot, not in a restart storm
		log:         log.With().Str("component", "byok-maintenance-job").Logger(),
		stop:        make(chan struct{}),
	}
}

// Start launches the loop.
func (j *BYOKMaintenanceJob) Start() {
	if j.service == nil {
		return
	}
	go j.run()
	j.log.Info().Dur("interval", j.interval).Dur("verify_every", j.verifyEvery).Msg("byok maintenance job started")
}

// Stop halts the loop.
func (j *BYOKMaintenanceJob) Stop() {
	select {
	case <-j.stop:
	default:
		close(j.stop)
	}
}

func (j *BYOKMaintenanceJob) run() {
	j.rekey()
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.rekey()
			if time.Since(j.lastVerify) >= j.verifyEvery {
				j.reverify()
				j.lastVerify = time.Now()
			}
		case <-j.stop:
			return
		}
	}
}

func (j *BYOKMaintenanceJob) rekey() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		n, err := j.service.Rekey(ctx, j.batch)
		cancel()
		if err != nil {
			j.log.Warn().Err(err).Msg("byok rekey sweep failed")
			return
		}
		if n > 0 {
			j.log.Info().Int("rewritten", n).Msg("organization keys re-encrypted under the current key")
		}
		if n < j.batch {
			return
		}
	}
}

func (j *BYOKMaintenanceJob) reverify() {
	var after int64
	for {
		// Each key is a model listing plus one probe per mapped model.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		next, err := j.service.Reverify(ctx, after, 50)
		cancel()
		if err != nil {
			j.log.Warn().Err(err).Msg("byok daily key check failed")
			return
		}
		if next == 0 {
			return
		}
		after = next
	}
}
