package jobs

import "github.com/rs/zerolog"

// The standing UNCERTAIN backlog is observed by two jobs on the same tick, and
// AT-11 says that condition MUST carry an open alert until it resolves —
// repeated every pass rather than only on transition, because each row is a
// customer's credit held on the billing side.
//
// ONE of them raises that alert. Both the admission reaper and the settlement
// finalizer read the same standing count (billingattempt.Repository
// .CountUncertain) and both sweep every 30 seconds, so an error from each meant
// two pages per tick for one condition. In a staging environment that was the only thing in
// core's error log: dozens of lines an hour for a few attempts that the
// finalizer was already deferring, correctly, until their evidence window
// closed.
//
// The finalizer owns the alert because it is the job that can act on it and the
// only one that can tell the two causes apart — a window that has not closed
// yet versus settlements that are failing — from the counters it reports
// alongside. The reaper reports the same fact at warn so the backlog is still
// visible from its pass (and does not go silent if the finalizer is not
// running), without a second page.

// reportUncertainBacklogSeen is the admission reaper's non-alerting note that
// the backlog stands. It deliberately does not restate the finalizer's alert.
//
// Its predecessor said "no finalizer exists until PR C2, so these require
// operator attention". The finalizer shipped; the message kept demanding manual
// resolution of rows that were being resolved automatically. An alert that
// repeats a falsehood about the system's own state is how an error log stops
// being read, so the claim is gone rather than reworded.
func reportUncertainBacklogSeen(log zerolog.Logger, uncertain int64) {
	log.Warn().Int64("uncertain", uncertain).
		Msg("billing attempts are UNCERTAIN and holding customer credit; the settlement " +
			"finalizer resolves each one when evidence arrives or the AT-34 window closes " +
			"(ADR-0002 AT-11/AT-34) and raises the standing alert")
}

// reportUncertainBacklogAlert is the AT-11 open alert, raised by the settlement
// finalizer. deferred rides along because the count alone cannot separate a
// protocol that is working from one that is stuck: a backlog equal to the
// number deferred this pass is waiting on evidence windows, while a backlog
// that nothing deferred is settlements that are not completing.
func reportUncertainBacklogAlert(log zerolog.Logger, uncertain int64, deferred int) {
	log.Error().Int64("uncertain", uncertain).Int("deferred", deferred).
		Msg("billing attempts are UNCERTAIN and holding customer credit; the finalizer " +
			"resolves them once evidence arrives or the AT-34 window closes (AT-11)")
}
