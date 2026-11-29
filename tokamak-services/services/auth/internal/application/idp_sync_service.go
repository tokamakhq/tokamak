package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/idpsync"
)

// IdPDirectory reads one account's lifecycle state from the identity
// provider. subject is the OIDC subject Tokamak stored for the user, which
// for Keycloak is the account id.
//
// An error wrapping idpsync.ErrDirectoryUnavailable means the directory, not
// the account, failed; the run stops and changes nothing. Any other error is
// about this one account and skips it.
type IdPDirectory interface {
	AccountState(ctx context.Context, subject string) (idpsync.AccountState, error)
}

// IdPSyncStore is the persistence the sync needs.
type IdPSyncStore interface {
	// AcquireIdPSyncLock takes the cluster-wide sweep lock without waiting.
	// acquired=false means another replica is sweeping.
	AcquireIdPSyncLock(ctx context.Context) (release func(), acquired bool, err error)
	StartIdPSyncRun(ctx context.Context, trigger string, startedAt time.Time) (int64, error)
	FinishIdPSyncRun(ctx context.Context, report idpsync.Report) error
	// ListIdPSyncCandidates pages, by ascending user id after afterUserID,
	// through live humans issued by issuer that are either active or
	// suspended by an earlier sync.
	ListIdPSyncCandidates(ctx context.Context, issuer string, afterUserID int64, limit int) ([]idpsync.Candidate, error)
	// ApplyIdPSyncChange applies one change conditionally (a suspension only
	// lands on a still-active user, a restoration only lifts a still-sync
	// suspension) and audits it in the same transaction. applied=false means
	// the row moved under the run and nothing was written.
	ApplyIdPSyncChange(ctx context.Context, issuer string, runID int64, change idpsync.Change) (applied bool, err error)
}

// IdPSyncConfig tunes one deployment's sync.
type IdPSyncConfig struct {
	// Issuer selects the users this directory issued; everyone else is
	// outside the sync's reach.
	Issuer string
	// BatchSize is the candidate page size (default 100).
	BatchSize int
	// RequestsPerSecond caps directory reads; 0 means unthrottled.
	RequestsPerSecond int
	// MaxSuspensionsPerRun refuses a run planning more suspensions than this
	// (0 turns the absolute cap off).
	MaxSuspensionsPerRun int
	// MaxSuspensionPercent refuses a run planning more than this percentage
	// of the checked users, once it plans more than one (0 turns it off).
	MaxSuspensionPercent int
}

const defaultIdPSyncBatchSize = 100

// IdPSyncService reconciles Tokamak suspensions with the directory.
//
// The safety rules, in order of importance:
//
//  1. An outage is not evidence. Any directory-wide failure stops the run
//     before a single write.
//  2. The sync only lifts what it set. A suspension is restored only when its
//     recorded source is the sync; an operator's suspension is never a
//     candidate.
//  3. A mass suspension needs a human. Past the configured guard the run
//     applies no suspension at all and says so loudly; an operator can
//     re-run it with the override once they have looked.
type IdPSyncService struct {
	store    IdPSyncStore
	dir      IdPDirectory
	cfg      IdPSyncConfig
	now      func() time.Time
	pace     func(ctx context.Context) error
	observer func(idpsync.Report)
}

// NewIdPSyncService wires the service. It returns nil when any collaborator
// is missing, so the caller can wire unconditionally.
func NewIdPSyncService(store IdPSyncStore, dir IdPDirectory, cfg IdPSyncConfig) (*IdPSyncService, error) {
	if store == nil || dir == nil {
		return nil, errors.New("idp sync: store and directory are required")
	}
	cfg.Issuer = strings.TrimSpace(cfg.Issuer)
	if cfg.Issuer == "" {
		return nil, errors.New("idp sync: the directory issuer (KEYCLOAK_ISSUER) is required")
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultIdPSyncBatchSize
	}
	if cfg.RequestsPerSecond < 0 || cfg.MaxSuspensionsPerRun < 0 || cfg.MaxSuspensionPercent < 0 || cfg.MaxSuspensionPercent > 100 {
		return nil, errors.New("idp sync: rate and guard settings must be non-negative and the percentage at most 100")
	}
	s := &IdPSyncService{store: store, dir: dir, cfg: cfg, now: time.Now}
	s.pace = pacer(cfg.RequestsPerSecond)
	return s, nil
}

// Config returns the effective settings (for the status surface).
func (s *IdPSyncService) Config() IdPSyncConfig { return s.cfg }

// SetObserver registers a callback for every finished run (metrics).
func (s *IdPSyncService) SetObserver(fn func(idpsync.Report)) { s.observer = fn }

// pacer spaces directory reads evenly. A ticker would burst after a slow
// call; a fixed gap per call is simpler to reason about.
func pacer(rps int) func(ctx context.Context) error {
	if rps <= 0 {
		return func(ctx context.Context) error { return ctx.Err() }
	}
	gap := time.Second / time.Duration(rps)
	return func(ctx context.Context) error {
		t := time.NewTimer(gap)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
}

// Run performs one reconciliation pass. allowMassSuspension bypasses the
// guard for this run only. The returned error is non-nil only when the run
// could not take place or record itself; outcomes such as an outage or a
// tripped guard are reported, not returned.
func (s *IdPSyncService) Run(ctx context.Context, trigger string, allowMassSuspension bool) (idpsync.Report, error) {
	report := idpsync.Report{Trigger: trigger, StartedAt: s.now().UTC(), Outcome: idpsync.OutcomeSkipped}
	release, acquired, err := s.store.AcquireIdPSyncLock(ctx)
	if err != nil {
		return report, fmt.Errorf("idp sync lock: %w", err)
	}
	if !acquired {
		return report, nil
	}
	defer release()

	runID, err := s.store.StartIdPSyncRun(ctx, trigger, report.StartedAt)
	if err != nil {
		return report, fmt.Errorf("idp sync start: %w", err)
	}
	report.RunID = runID
	report.Outcome = idpsync.OutcomeRunning

	changes, outcome, detail := s.plan(ctx, &report)
	if outcome == "" {
		outcome, detail = s.apply(ctx, &report, changes, allowMassSuspension)
	}
	report.Outcome = outcome
	report.Detail = detail
	report.FinishedAt = s.now().UTC()

	// Record with a fresh context: a run cut short by shutdown must still
	// say so rather than stay "running" forever.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.store.FinishIdPSyncRun(recordCtx, report); err != nil {
		log.Error().Err(err).Int64("run_id", runID).Msg("idp sync: could not record the run")
	}
	s.logReport(report)
	if s.observer != nil {
		s.observer(report)
	}
	return report, nil
}

// plan reads the directory for every candidate and decides. A non-empty
// outcome means the run is over and nothing is to be applied.
func (s *IdPSyncService) plan(ctx context.Context, report *idpsync.Report) ([]idpsync.Change, idpsync.Outcome, string) {
	var changes []idpsync.Change
	var after int64
	for {
		page, err := s.store.ListIdPSyncCandidates(ctx, s.cfg.Issuer, after, s.cfg.BatchSize)
		if err != nil {
			return nil, idpsync.OutcomeFailed, "listing candidates failed: " + err.Error()
		}
		for _, c := range page {
			after = c.UserID
			if err := s.pace(ctx); err != nil {
				return nil, idpsync.OutcomeFailed, "run cancelled before every account was read; nothing was changed (raise IDP_SYNC_RUN_TIMEOUT or IDP_SYNC_REQUESTS_PER_SECOND if this repeats)"
			}
			state, err := s.dir.AccountState(ctx, c.Subject)
			switch {
			case errors.Is(err, idpsync.ErrDirectoryUnavailable):
				return nil, idpsync.OutcomeDirectoryUnavailable, err.Error()
			case ctx.Err() != nil:
				return nil, idpsync.OutcomeFailed, "run cancelled before every account was read; nothing was changed (raise IDP_SYNC_RUN_TIMEOUT or IDP_SYNC_REQUESTS_PER_SECOND if this repeats)"
			case err != nil || state == idpsync.AccountUnknown:
				report.Errors++
				log.Warn().Err(err).Int64("user_id", c.UserID).Msg("idp sync: unexpected directory answer for one account; skipped")
				continue
			}
			report.Checked++
			if change, ok := decide(c, state); ok {
				changes = append(changes, change)
				if change.Action == idpsync.ActionSuspend {
					report.PlannedSuspensions++
				}
			}
		}
		if len(page) < s.cfg.BatchSize {
			return changes, "", ""
		}
	}
}

// decide maps one candidate and the directory's answer to a change.
func decide(c idpsync.Candidate, state idpsync.AccountState) (idpsync.Change, bool) {
	switch {
	case !c.IdPSuspended && (state == idpsync.AccountDisabled || state == idpsync.AccountMissing):
		return idpsync.Change{Candidate: c, Action: idpsync.ActionSuspend, State: state}, true
	case c.IdPSuspended && state == idpsync.AccountEnabled:
		return idpsync.Change{Candidate: c, Action: idpsync.ActionRestore, State: state}, true
	}
	return idpsync.Change{}, false
}

// guardTripped reports whether planned suspensions exceed either cap.
func (s *IdPSyncService) guardTripped(planned, checked int) (bool, string) {
	if limit := s.cfg.MaxSuspensionsPerRun; limit > 0 && planned > limit {
		return true, fmt.Sprintf("%d suspensions planned, more than the per-run limit of %d", planned, limit)
	}
	if pct := s.cfg.MaxSuspensionPercent; pct > 0 && planned > 1 && checked > 0 && planned*100 > pct*checked {
		return true, fmt.Sprintf("%d of %d checked users would be suspended, more than %d%%", planned, checked, pct)
	}
	return false, ""
}

func (s *IdPSyncService) apply(ctx context.Context, report *idpsync.Report, changes []idpsync.Change, allowMassSuspension bool) (idpsync.Outcome, string) {
	outcome, detail := idpsync.OutcomeCompleted, ""
	suspendAllowed := true
	if tripped, why := s.guardTripped(report.PlannedSuspensions, report.Checked); tripped {
		if allowMassSuspension {
			detail = "guard overridden: " + why
			log.Warn().Int64("run_id", report.RunID).Str("guard", why).Msg("idp sync: mass-suspension guard OVERRIDDEN by operator")
		} else {
			suspendAllowed = false
			outcome, detail = idpsync.OutcomeGuardTripped, why
		}
	}
	for _, change := range changes {
		if change.Action == idpsync.ActionSuspend && !suspendAllowed {
			continue
		}
		if ctx.Err() != nil {
			return idpsync.OutcomeFailed, "run cancelled while applying changes"
		}
		applied, err := s.store.ApplyIdPSyncChange(ctx, s.cfg.Issuer, report.RunID, change)
		if err != nil {
			report.Errors++
			log.Error().Err(err).Int64("user_id", change.Candidate.UserID).Str("action", string(change.Action)).Msg("idp sync: applying a change failed")
			continue
		}
		if !applied {
			continue
		}
		if change.Action == idpsync.ActionSuspend {
			report.Suspended++
		} else {
			report.Restored++
		}
	}
	return outcome, detail
}

func (s *IdPSyncService) logReport(r idpsync.Report) {
	ev := log.Info()
	switch r.Outcome {
	case idpsync.OutcomeGuardTripped:
		// Error, not warn: suspensions the directory asked for are being
		// withheld until a human decides, and someone has to be paged.
		ev = log.Error()
	case idpsync.OutcomeDirectoryUnavailable, idpsync.OutcomeFailed:
		ev = log.Warn()
	default:
		if r.Errors > 0 {
			ev = log.Warn()
		}
	}
	ev.Int64("run_id", r.RunID).Str("trigger", r.Trigger).Str("outcome", string(r.Outcome)).
		Int("checked", r.Checked).Int("planned_suspensions", r.PlannedSuspensions).
		Int("suspended", r.Suspended).Int("restored", r.Restored).Int("errors", r.Errors).
		Str("detail", r.Detail).Dur("duration", r.FinishedAt.Sub(r.StartedAt)).
		Msg("idp lifecycle sync run")
}
