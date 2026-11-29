package usagetracking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

// ClaimJournal is a journal shared by every replica (the database journal,
// infra/usagejournal.DB). Replicas lease disjoint pages, and every state change
// of an entry commits in the same transaction as the effect that earned it:
//
//   - Persist writes the token_usage rows and, in that transaction, deletes
//     the held entries that need nothing else and marks the rest persisted;
//   - Settle finalizes one persisted entry's reservation and deletes it in
//     that transaction.
//
// So there is no acknowledgement gap: a crash before a commit leaves the entry
// as it was, a crash after it leaves the next step. A lease another replica
// took over is not held, and its entry is skipped rather than processed twice.
type ClaimJournal interface {
	JournalIntake
	// Claim leases up to limit due entries, oldest due first, to a fresh
	// lease token.
	Claim(ctx context.Context, limit int) (lease string, entries []ClaimedEntry, err error)
	// Persist opens one transaction, locks the entries still held by lease
	// and calls write with that transaction in its context. In the same
	// transaction it deletes every held entry write did not return, and marks
	// the returned ones persisted with their returned events.
	Persist(ctx context.Context, lease string, entries []ClaimedEntry,
		write func(ctx context.Context, held []ClaimedEntry) (settle []ClaimedEntry, err error)) error
	// Settle opens one transaction, locks entry id when lease still holds it,
	// runs settle with that transaction in its context and deletes the entry.
	// held is false when the entry is gone or another lease owns it.
	Settle(ctx context.Context, lease, id string, settle func(ctx context.Context) error) (held bool, err error)
	// Fail returns held entries after a failed attempt: one more attempt,
	// exponential backoff and a bounded last error. final, or reaching the
	// attempt cap, dead-letters the entry; it is retained, never deleted.
	Fail(ctx context.Context, lease string, ids []string, cause error, final bool) error
	// Release returns held entries without counting an attempt.
	Release(ctx context.Context, lease string, ids []string) error
	// Drain moves entries a degraded intake parked elsewhere (the file
	// fallback) into the journal. Idempotent on the entry key.
	Drain(ctx context.Context, limit int) (int, error)
	// Backlog reports the shared backlog, measured on the database clock.
	Backlog(ctx context.Context) (JournalBacklog, error)
}

// JournalIntake is the request-path half of a journal.
type JournalIntake interface {
	Put(UsageEvent) error
}

// ClaimedEntry is one leased journal entry.
type ClaimedEntry struct {
	ID       string
	Event    UsageEvent
	Attempts int
	// Persisted entries already have their token_usage row; only the
	// reservation settlement remains.
	Persisted bool
}

// JournalBacklog is the shared journal's state, for the gauges.
type JournalBacklog struct {
	Pending      int
	DeadLettered int
	OldestAge    time.Duration
}

// IsClientTelemetry reports whether an event came from the OTLP funnel, which
// is never usage evidence.
func IsClientTelemetry(event UsageEvent) bool { return isClientTelemetry(event) }

const (
	// claimBacklogEvery throttles the backlog query: the gauges are shared
	// across replicas and a count over a large backlog is not free.
	claimBacklogEvery = 10 * time.Second
	// claimDrainBudget bounds how long one tick keeps claiming full pages
	// before returning to the loop (so Stop is observed promptly).
	claimDrainBudget = 2 * time.Second
	// releaseTimeout bounds the end-of-tick lease release, which runs after
	// the shared deadline may have expired.
	releaseTimeout = 2 * time.Second
)

// replayClaimed is one tick against a shared journal: migrate parked fallback
// entries, refresh the backlog gauges, then claim and process pages under one
// shared deadline until a page comes back short or the budget is spent.
func (w *batchWriter) replayClaimed(j ClaimJournal) {
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	if n, err := j.Drain(ctx, w.cfg.BatchSize); err != nil {
		w.svc.logger.Error().Err(err).Msg("usage_journal_fallback_drain_failed")
	} else if n > 0 {
		usageJournalDrained.Add(float64(n))
		w.svc.logger.Info().Int("entries", n).Msg("usage_journal_fallback_drained")
	}
	if now := time.Now(); now.Sub(w.backlogAt) >= claimBacklogEvery {
		if b, err := j.Backlog(ctx); err == nil {
			w.backlogAt = now
			usageJournalPending.Set(float64(b.Pending))
			usageJournalDeadLettered.Set(float64(b.DeadLettered))
			usageJournalOldestAge.Set(max(b.OldestAge.Seconds(), 0))
		} else {
			w.svc.logger.Warn().Err(err).Msg("usage_journal_backlog_failed")
		}
	}
	started := time.Now()
	for ctx.Err() == nil {
		n := w.replayClaimedPage(ctx, j)
		if n < w.cfg.BatchSize || time.Since(started) >= claimDrainBudget {
			return
		}
	}
}

// replayClaimedPage claims and processes one page; it returns the page size.
func (w *batchWriter) replayClaimedPage(ctx context.Context, j ClaimJournal) int {
	lease, entries, err := j.Claim(ctx, w.cfg.BatchSize)
	if err != nil {
		w.svc.logger.Error().Err(err).Msg("usage_journal_claim_failed")
		return 0
	}
	if len(entries) == 0 {
		return 0
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	// Whatever this tick did not finish goes back without an attempt counted:
	// a deadline is not evidence against an entry. Entries already deleted or
	// failed no longer carry this lease and are untouched.
	defer func() {
		rctx, rcancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer rcancel()
		if err := j.Release(rctx, lease, ids); err != nil {
			w.svc.logger.Warn().Err(err).Msg("usage_journal_release_failed")
		}
	}()

	var fresh, retried, settle []ClaimedEntry
	for _, e := range entries {
		switch {
		case isClientTelemetry(e.Event):
			// Intake refuses OTLP events and the fallback drain dead-letters
			// them, so this is an operator insert. Retain it, never meter it.
			w.svc.logger.Error().Err(ErrClientTelemetryNotUsage).Str("journal_id", e.ID).
				Msg("usage_journal_nonbilling_telemetry_retained")
			w.fail(ctx, j, lease, []ClaimedEntry{e}, ErrClientTelemetryNotUsage, true)
		case e.Persisted:
			settle = append(settle, e)
		case e.Attempts == 0:
			fresh = append(fresh, e)
		default:
			retried = append(retried, e)
		}
	}
	// Fresh entries share one transaction (retry ladder, bisection on
	// failure). An entry that failed before is tried alone, once, so a poison
	// entry cannot fail its neighbours' batch again on every page.
	settle = append(settle, w.persistClaimed(ctx, j, lease, fresh, true)...)
	for _, e := range retried {
		settle = append(settle, w.persistClaimed(ctx, j, lease, []ClaimedEntry{e}, false)...)
	}
	for _, e := range settle {
		if ctx.Err() != nil {
			break
		}
		w.settleClaimed(ctx, j, lease, e)
	}
	return len(entries)
}

// persistClaimed writes one chunk's token_usage rows in the journal's
// transaction and returns the entries that still need settlement. A failed
// chunk is bisected (single attempts below the top level); a failed single
// entry counts an attempt unless the shared deadline caused it.
func (w *batchWriter) persistClaimed(ctx context.Context, j ClaimJournal, lease string, entries []ClaimedEntry, ladder bool) []ClaimedEntry {
	if len(entries) == 0 || ctx.Err() != nil {
		return nil
	}
	var (
		settle   []ClaimedEntry
		observed []UsageEvent
		inserted int64
		rowCount int
	)
	attempt := func() error {
		settle, observed, inserted, rowCount = nil, nil, 0, 0
		return j.Persist(ctx, lease, entries, func(txctx context.Context, held []ClaimedEntry) ([]ClaimedEntry, error) {
			rows := make([]*tokenusage.TokenUsage, 0, len(held))
			for _, e := range held {
				if e.Event.RecordTokenUsage {
					rows = append(rows, buildTokenUsage(e.Event))
				}
			}
			if len(rows) > 0 {
				if w.svc.tokenUsageSvc == nil {
					return nil, fmt.Errorf("%w: usage persistence unavailable", errNoRetry)
				}
				usageWriterFlushRows.Observe(float64(len(rows)))
				n, err := w.svc.tokenUsageSvc.RecordUsageBatch(txctx, rows)
				if err != nil {
					if isIdentityConflict(err) {
						return nil, fmt.Errorf("%w: %w", errNoRetry, err)
					}
					return nil, err
				}
				inserted, rowCount = n, len(rows)
			}
			var out []ClaimedEntry
			var seen []UsageEvent
			i := 0
			for _, e := range held {
				event := e.Event
				if event.RecordTokenUsage {
					row := rows[i]
					i++
					// The settled amount is the persisted row's cost, which
					// RecordUsageBatch may have priced; keep it on the entry so a
					// later settlement uses the same value.
					event.CostUSD = row.EstimatedCostUSD
					if row.Inserted || inserted == int64(len(rows)) {
						seen = append(seen, event)
					}
				}
				if event.UsageLimitReservationGroupID != nil && w.svc.usageLimitFinalizer != nil {
					e.Event = event
					out = append(out, e)
				}
			}
			observed, settle = seen, out
			return out, nil
		})
	}
	var err error
	if ladder {
		err = w.svc.withRetry(ctx, "token_usage_batch", attempt)
	} else {
		err = attempt()
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil // the deferred release returns them; not evidence
		}
		if len(entries) > 1 {
			mid := len(entries) / 2
			left := w.persistClaimed(ctx, j, lease, entries[:mid], false)
			return append(left, w.persistClaimed(ctx, j, lease, entries[mid:], false)...)
		}
		conflict := isIdentityConflict(err)
		result := "failed"
		if conflict {
			result = "conflict"
		}
		usageWriteResults.WithLabelValues(result).Inc()
		w.svc.logger.Error().Err(err).Str("journal_id", entries[0].ID).Msg("usage_journal_pending")
		// An identity conflict cannot succeed on retry: retain it for an
		// operator now instead of after the whole backoff ladder.
		w.fail(ctx, j, lease, entries, err, conflict)
		return nil
	}
	if rowCount > 0 {
		usageWriteResults.WithLabelValues("inserted").Add(float64(inserted))
		usageWriteResults.WithLabelValues("replay").Add(float64(int64(rowCount) - inserted))
	}
	for _, e := range observed {
		observeEvent(e)
	}
	return settle
}

// settleClaimed finalizes one persisted entry's reservation and deletes the
// entry in the same transaction. Finalization only settles reservations still
// in status "reserved", so a redelivery after a lost commit receipt is a no-op.
func (w *batchWriter) settleClaimed(ctx context.Context, j ClaimJournal, lease string, e ClaimedEntry) {
	event := e.Event
	err := w.svc.withRetry(ctx, "usage_limit_finalize", func() error {
		_, err := j.Settle(ctx, lease, e.ID, func(txctx context.Context) error {
			if event.UsageLimitReservationGroupID == nil || w.svc.usageLimitFinalizer == nil {
				return nil
			}
			return w.svc.usageLimitFinalizer.FinalizeReservationGroup(txctx, *event.UsageLimitReservationGroupID,
				usagelimits.Amount{Requests: 1, TotalTokens: int64(event.TotalTokens), CostUSD: event.CostUSD})
		})
		return err
	})
	if err != nil && ctx.Err() == nil {
		w.svc.logger.Error().Err(err).Str("journal_id", e.ID).Msg("usage_journal_pending")
		w.fail(ctx, j, lease, []ClaimedEntry{e}, err, false)
	}
}

func (w *batchWriter) fail(ctx context.Context, j ClaimJournal, lease string, entries []ClaimedEntry, cause error, final bool) {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	if err := j.Fail(ctx, lease, ids, cause, final); err != nil {
		w.svc.logger.Warn().Err(err).Msg("usage_journal_fail_record_failed")
	}
}

func isIdentityConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "usage_identity_conflict")
}

// errJournalIntakeUnsupported reports a journal that implements neither replay
// contract; ConfigureJournal refuses it rather than silently never replaying.
var errJournalIntakeUnsupported = errors.New("usage journal implements neither EventJournal nor ClaimJournal")
