package jobs

import (
	"context"
	"runtime/debug"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/orgdomain"
)

// OrgDomainRecheckJob re-verifies DNS-proven organization domains. A record
// that stays missing past ORG_DOMAIN_RECHECK_GRACE returns its domain to
// pending, which stops email auto-join for it (domain/orgdomain).
//
// The tick is a fraction of the interval so a domain falls due close to its
// interval; each pass looks up at most batch domains, oldest check first.
// Every replica may run it: a domain two replicas check at once is only looked
// up twice.
type OrgDomainRecheckJob struct {
	svc      *orgdomain.Service
	interval time.Duration
	batch    int
	log      zerolog.Logger
	stop     chan struct{}
	stopOnce sync.Once
}

// NewOrgDomainRecheckJob constructs the job; interval <= 0 disables it.
func NewOrgDomainRecheckJob(svc *orgdomain.Service, interval time.Duration, batch int, log zerolog.Logger) *OrgDomainRecheckJob {
	if batch <= 0 {
		batch = 50
	}
	return &OrgDomainRecheckJob{svc: svc, interval: interval, batch: batch,
		log: log.With().Str("component", "org-domain-recheck-job").Logger(), stop: make(chan struct{})}
}

func (j *OrgDomainRecheckJob) tick() time.Duration {
	t := j.interval / 24
	if t < time.Minute {
		t = time.Minute
	}
	if t > time.Hour {
		t = time.Hour
	}
	return t
}

// Start begins the loop unless the job is disabled.
func (j *OrgDomainRecheckJob) Start() {
	if j == nil {
		return
	}
	if j.interval <= 0 || j.svc == nil {
		j.log.Info().Msg("organization domain re-check disabled (ORG_DOMAIN_RECHECK_INTERVAL=0)")
		return
	}
	go j.run()
	j.log.Info().Dur("interval", j.interval).Dur("tick", j.tick()).Msg("organization domain re-check job started")
}

// Stop ends the loop; safe to call twice or after a no-op Start.
func (j *OrgDomainRecheckJob) Stop() {
	if j == nil {
		return
	}
	j.stopOnce.Do(func() { close(j.stop) })
}

func (j *OrgDomainRecheckJob) run() {
	ticker := time.NewTicker(j.tick())
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.pass()
		case <-j.stop:
			return
		}
	}
}

func (j *OrgDomainRecheckJob) pass() {
	defer func() {
		if r := recover(); r != nil {
			j.log.Error().Interface("panic", r).Str("stack", string(debug.Stack())).
				Msg("organization domain re-check panicked; the pass was abandoned and the loop continues")
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	stats, err := j.svc.RecheckDue(ctx, j.interval, j.batch)
	if err != nil {
		j.log.Warn().Err(err).Int("checked", stats.Checked).Msg("organization domain re-check ended early")
		return
	}
	if stats.Checked == 0 {
		return
	}
	event := j.log.Info()
	if stats.Unverified > 0 {
		// Auto-join just stopped for these domains; their org admins need to
		// restore the record.
		event = j.log.Warn()
	}
	event.Int("checked", stats.Checked).Int("passed", stats.Passed).Int("failing", stats.Failing).
		Int("unverified", stats.Unverified).Msg("organization domain re-check pass complete")
}
