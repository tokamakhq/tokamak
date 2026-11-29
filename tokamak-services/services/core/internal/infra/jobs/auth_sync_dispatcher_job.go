package jobs

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/authsync"
)

// AuthSyncDispatcherJob drains the auth-sync outbox on a short tick so
// membership facts reach the auth service (the single RBAC writer) within
// seconds of the business write, and survive auth downtime via the outbox's
// retry/backoff.
// stallLogInterval throttles the repeat warning for a queue that is still
// stuck on the same event. The loop ticks every few seconds, so logging every
// cycle would bury the signal it exists to raise; a new or changed stall is
// always reported immediately regardless.
const stallLogInterval = time.Minute

type AuthSyncDispatcherJob struct {
	dispatcher *authsync.Dispatcher
	interval   time.Duration
	log        zerolog.Logger
	stop       chan struct{}
	// wake drains the outbox between ticks when a writer asks for it
	// (authsync.Recorder.RequestDispatch); nil never fires.
	wake <-chan struct{}

	// stalledID / stalledLoggedAt track the current stall so it is reported
	// on arrival and then at most once per stallLogInterval while it lasts.
	stalledID       uint
	stalledLoggedAt time.Time
}

// NewAuthSyncDispatcherJob constructs the dispatcher job. interval <= 0
// falls back to 5s.
func NewAuthSyncDispatcherJob(dispatcher *authsync.Dispatcher, interval time.Duration, log zerolog.Logger) *AuthSyncDispatcherJob {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &AuthSyncDispatcherJob{
		dispatcher: dispatcher,
		interval:   interval,
		log:        log.With().Str("component", "auth-sync-dispatcher-job").Logger(),
		stop:       make(chan struct{}),
	}
}

// WithWake makes the loop also drain whenever wake fires, so a fact whose
// effect must land at once (a member disabled or removed) does not wait
// for the next tick.
func (j *AuthSyncDispatcherJob) WithWake(wake <-chan struct{}) *AuthSyncDispatcherJob {
	if j != nil {
		j.wake = wake
	}
	return j
}

// Start kicks off the dispatch loop in a background goroutine.
func (j *AuthSyncDispatcherJob) Start() {
	go j.run()
	j.log.Info().Dur("interval", j.interval).Msg("auth sync dispatcher job started")
}

// Stop signals the dispatch loop to exit.
func (j *AuthSyncDispatcherJob) Stop() {
	close(j.stop)
	j.log.Info().Msg("auth sync dispatcher job stopped")
}

func (j *AuthSyncDispatcherJob) run() {
	// Drain immediately at startup so events stranded across a restart are
	// delivered without waiting a full interval.
	j.dispatch()

	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			j.dispatch()
		case <-j.wake:
			j.dispatch()
		case <-j.stop:
			return
		}
	}
}

func (j *AuthSyncDispatcherJob) dispatch() {
	if j.dispatcher == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	result, err := j.dispatcher.DispatchPending(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("auth sync dispatch cycle failed")
		return
	}
	authsync.ObserveDispatch(result)
	if !result.Ran {
		// Another replica holds the dispatch lock, so this cycle attempted
		// nothing. Its zero result says nothing about the queue's health —
		// treating it as a clean cycle would log a false recovery while the
		// queue is still stalled on the replica that does hold the lock.
		return
	}
	if result.Sent > 0 {
		j.log.Debug().Int("sent", result.Sent).Msg("auth sync events delivered")
	}
	if result.Rejected > 0 {
		// Permanent rejections are operator-visible facts: the business
		// write succeeded in core but auth refused the resulting grant.
		j.log.Error().Int("rejected", result.Rejected).
			Msg("auth sync events permanently rejected — inspect auth_sync_outbox.last_error")
	}
	j.reportStall(result.Stalled)
}

// reportStall makes a blocked queue visible. See authsync.StalledEvent for
// why a stall is an outage rather than a delay.
//
// Only ever called for a cycle that actually ran: a lost dispatch-lock race
// also yields a nil Stalled, and acting on it would log a false recovery.
//
// WARN rather than ERROR: a brief stall during an auth deploy is normal and
// self-healing. Age and attempts are what distinguish that from a real outage,
// so both are on the line.
func (j *AuthSyncDispatcherJob) reportStall(stalled *authsync.StalledEvent) {
	if stalled == nil {
		if j.stalledID != 0 {
			j.log.Info().Uint("event_id", j.stalledID).
				Msg("auth sync queue recovered — events are draining again")
			j.stalledID, j.stalledLoggedAt = 0, time.Time{}
		}
		return
	}
	now := time.Now()
	// Report a new stall (or one that moved to a different event) at once;
	// otherwise only after the throttle window.
	if stalled.ID == j.stalledID && now.Sub(j.stalledLoggedAt) < stallLogInterval {
		return
	}
	j.stalledID, j.stalledLoggedAt = stalled.ID, now
	j.log.Warn().
		Uint("event_id", stalled.ID).
		Str("kind", string(stalled.Kind)).
		Int("attempts", stalled.Attempts).
		// Rendered as a duration string ("2m0s"), not zerolog's raw
		// millisecond number: this line is read by a human under time
		// pressure, and "age: 120000" invites a unit misread.
		Str("age", stalled.Age.Round(time.Second).String()).
		Str("last_error", stalled.Err).
		Msg("auth sync queue stalled — this event and every event behind it are undelivered")
}
