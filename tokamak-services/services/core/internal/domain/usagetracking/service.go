package usagetracking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lib/pq"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

// recordRetryBackoff is the wait schedule between retry attempts for
// analytics writes (attempts = len+1). Usage records are fire-and-forget
// from the request path, so a failed write is silent data loss — a brief
// transient DB error (pool exhaustion, failover, deadlock) should not
// drop the row.
var recordRetryBackoff = []time.Duration{200 * time.Millisecond, time.Second}

type UsageLimitFinalizer interface {
	FinalizeReservationGroup(ctx context.Context, groupID string, actual usagelimits.Amount) error
}

// SubjectResolver attributes a usage event to its owning organization when the
// caller could not do so explicitly. It mirrors the inference usage-limit
// subject resolution; client telemetry never uses this metering service.
type SubjectResolver interface {
	ResolveSubject(ctx context.Context, userID uint, explicitOrgID, explicitTeamID *uint) usagelimits.Subject
}

// Service records normalized usage events into the analytics tables.
type Service struct {
	tokenUsageSvc       *tokenusage.Service
	usageLimitFinalizer UsageLimitFinalizer
	subjectResolver     SubjectResolver
	logger              zerolog.Logger

	journal   JournalIntake
	writerCfg WriterConfig
	writer    atomic.Pointer[batchWriter]
}

// NewService creates a new usage tracking service.
func NewService(
	tokenUsageSvc *tokenusage.Service,
	usageLimitFinalizer UsageLimitFinalizer,
	subjectResolver SubjectResolver,
	logger zerolog.Logger,
) *Service {
	return &Service{
		tokenUsageSvc:       tokenUsageSvc,
		usageLimitFinalizer: usageLimitFinalizer,
		subjectResolver:     subjectResolver,
		logger:              logger.With().Str("component", "usage-tracking").Logger(),
	}
}

// ConfigureWriter sizes the batch writer Start will launch. Call before
// Start; calling it later has no effect on a running writer.
func (s *Service) ConfigureWriter(cfg WriterConfig) {
	if s == nil {
		return
	}
	s.writerCfg = cfg
}

// Start launches the batch writer (startable contract for runtime.runJob —
// core-owned). Until Start runs, Submit falls back to the legacy synchronous
// per-event path, which keeps gateway-mode binaries and unit tests working
// with no writer goroutine.
func (s *Service) Start() {
	if s == nil || s.writer.Load() != nil {
		return
	}
	w := newBatchWriter(s, s.writerCfg)
	w.start()
	s.writer.Store(w)
	s.logger.Info().
		Int("buffer", w.cfg.BufferSize).
		Int("batch", w.cfg.BatchSize).
		Dur("flush_interval", w.cfg.FlushInterval).
		Msg("usage batch writer started")
}

// Stop drains and stops the batch writer. Safe when never started.
func (s *Service) Stop() {
	if s == nil {
		return
	}
	if w := s.writer.Load(); w != nil {
		w.stop()
	}
}

// Submit takes ownership only after durable intake when a journal is configured.
// False leaves reservation compensation with the caller. The production runtime
// always installs a journal; locally constructed services may use the batch writer.
func (s *Service) Submit(event UsageEvent) bool {
	if isClientTelemetry(event) {
		return false
	}
	if s == nil {
		return false
	}
	if s.journal != nil {
		if w := s.writer.Load(); w != nil {
			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				return false
			}
			// Stop closes admission under this lock, then waits for accepted
			// submissions. Organization lookup and durable I/O run concurrently.
			w.intake.Add(1)
			w.mu.Unlock()
			defer w.intake.Done()
		}
		event = event.normalize()
		if event.RecordTokenUsage {
			event = s.ensureExecutionID(event)
			ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			event = s.withOrganization(ctx, event)
			cancel()
		}
		event.OrganizationResolved = true
		event.HasExplicitCost = true
		if err := s.journal.Put(event); err != nil {
			s.logger.Error().Err(err).Msg("usage_journal_intake_failed")
			return false
		}
		return true
	}
	if w := s.writer.Load(); w != nil {
		return w.submit(event)
	}
	// Without a worker, complete the write synchronously before returning ownership.
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	err := s.Record(ctx, event)
	if err == nil {
		_ = s.settleSkipped(ctx, event) // failures are logged inside settleSkipped
	}
	return err == nil
}

// recordWithReservationFallback is the pre-writer contract: Record finalizes
// the reservation after a successful insert; when the insert is permanently
// lost the reservation still must settle with actual amounts, otherwise the
// caller's quota stays charged at the estimate until the window expires.
func (s *Service) recordWithReservationFallback(ctx context.Context, event UsageEvent) {
	err := s.Record(ctx, event)
	if errors.Is(err, ErrClientTelemetryNotUsage) {
		return
	}
	if err == nil {
		// Record writes no row, and finalizes nothing, for an event that asked
		// not to be recorded — so a nil error here does NOT mean the
		// reservation settled. Submit already returned true, so this path owns
		// settling it; returning early would leak the caller's quota until the
		// window expired. Same reasoning as the writer's skipped set.
		_ = s.settleSkipped(ctx, event) // failures are logged inside settleSkipped
		return
	}
	s.logger.Warn().Err(err).Msg("failed to record token usage")
	if event.UsageLimitReservationGroupID == nil || s.usageLimitFinalizer == nil {
		return
	}
	normalized := event.normalize()
	actual := usagelimits.Amount{
		Requests:    1,
		TotalTokens: int64(normalized.TotalTokens),
		CostUSD:     normalized.CostUSD,
	}
	if ferr := s.usageLimitFinalizer.FinalizeReservationGroup(ctx, *event.UsageLimitReservationGroupID, actual); ferr != nil {
		s.logDropped(ferr, "usage_limit_finalize", normalized)
	}
}

// settleSkipped finalizes the reservation of an event that wrote no row
// because RecordTokenUsage was false. Events that do write a row settle
// inside Record, next to the insert that earned it.
func (s *Service) settleSkipped(ctx context.Context, event UsageEvent) error {
	if isClientTelemetry(event) {
		return ErrClientTelemetryNotUsage
	}
	if event.UsageLimitReservationGroupID == nil || s.usageLimitFinalizer == nil {
		return nil
	}
	normalized := event.normalize()
	if normalized.RecordTokenUsage && s.tokenUsageSvc == nil {
		return fmt.Errorf("usage persistence service unavailable")
	}
	if normalized.RecordTokenUsage {
		return nil
	}
	actual := usagelimits.Amount{
		Requests:    1,
		TotalTokens: int64(normalized.TotalTokens),
		CostUSD:     normalized.CostUSD,
	}
	if err := s.usageLimitFinalizer.FinalizeReservationGroup(ctx, *event.UsageLimitReservationGroupID, actual); err != nil {
		s.logDropped(err, "usage_limit_finalize", normalized)
		return err
	}
	return nil
}

// Record writes the normalized usage event to token_usage.
func (s *Service) Record(ctx context.Context, event UsageEvent) error {
	if isClientTelemetry(event) {
		return ErrClientTelemetryNotUsage
	}
	if s != nil && s.journal != nil {
		if !s.Submit(event) {
			return fmt.Errorf("durable usage intake unavailable")
		}
		return nil
	}
	return s.record(ctx, event)
}

func (s *Service) record(ctx context.Context, event UsageEvent) error {
	if isClientTelemetry(event) {
		return ErrClientTelemetryNotUsage
	}
	if s == nil {
		return nil
	}

	normalized := event.normalize()
	if normalized.RecordTokenUsage && s.tokenUsageSvc == nil {
		return fmt.Errorf("usage persistence service unavailable")
	}
	if normalized.RecordTokenUsage {
		normalized = s.withOrganization(ctx, normalized)
	}
	var errs []error

	if normalized.RecordTokenUsage && s.tokenUsageSvc != nil {
		normalized = s.ensureExecutionID(normalized)
		if err := s.withRetry(ctx, "token_usage", s.writeTokenUsage(ctx, normalized)); err != nil {
			// A key conflict and a lost write need different investigations, so
			// they get different alerts. Both are alertable: a conflict is not
			// known to be harmless.
			if errors.Is(err, errKeyConflict) {
				s.logKeyConflict(err, normalized)
			} else {
				s.logDropped(err, "token_usage", normalized)
			}
			errs = append(errs, fmt.Errorf("record token usage: %w", err))
		} else if normalized.UsageLimitReservationGroupID != nil && s.usageLimitFinalizer != nil {
			actual := usagelimits.Amount{
				Requests:    1,
				TotalTokens: int64(normalized.TotalTokens),
				CostUSD:     normalized.CostUSD,
			}
			if err := s.withRetry(ctx, "usage_limit_finalize", func() error {
				return s.usageLimitFinalizer.FinalizeReservationGroup(ctx, *normalized.UsageLimitReservationGroupID, actual)
			}); err != nil {
				s.logDropped(err, "usage_limit_finalize", normalized)
				errs = append(errs, fmt.Errorf("finalize usage limit reservation: %w", err))
			}
		}
	}

	return errors.Join(errs...)
}

// writeTokenUsage retries the same identity and evidence. The database registry
// verifies replays before returning zero inserted rows; conflicting evidence is
// an alertable, non-retryable error. Older schema unique-index errors remain
// failures because those versions cannot verify the stored payload.
func (s *Service) writeTokenUsage(ctx context.Context, event UsageEvent) func() error {
	return func() error {
		inserted, err := s.tokenUsageSvc.RecordUsageBatch(ctx, []*tokenusage.TokenUsage{buildTokenUsage(event)})
		if err == nil {
			if inserted > 0 {
				observeEvent(event)
				usageWriteResults.WithLabelValues("inserted").Inc()
			} else {
				usageWriteResults.WithLabelValues("replay").Inc()
			}
		} else if strings.Contains(err.Error(), "usage_identity_conflict") {
			usageWriteResults.WithLabelValues("conflict").Inc()
			return fmt.Errorf("%w: %w", errNoRetry, err)
		} else {
			usageWriteResults.WithLabelValues("failed").Inc()
		}
		if err == nil || !isDuplicateTokenUsageKey(err) {
			return err
		}
		// The driver error stays in the chain: callers can classify legacy
		// redeliveries by matching the index name in this text.
		return fmt.Errorf("%w: %w: execution_id=%s request_id=%s: %w",
			errNoRetry, errKeyConflict,
			executionIDForLog(event), requestIDForLog(event), err)
	}
}

// executionIDForLog renders the event's execution id without dereferencing a
// nil pointer.
func executionIDForLog(event UsageEvent) string {
	if !hasExecutionID(event) {
		return "(none)"
	}
	return event.ExecutionID.String()
}

func requestIDForLog(event UsageEvent) string {
	if event.RequestID == nil {
		return "(none)"
	}
	return *event.RequestID
}

// ensureExecutionID repairs a billable event whose funnel failed to mint an
// execution id, and does it BEFORE the retry loop so every attempt carries the
// same value.
//
// WHY A SYNTHETIC ID RATHER THAN NULL. Writing the row with execution_id = NULL
// looks like the conservative choice and is not: chat, messages and passthrough
// leave request_id NULL too, so such a row is covered by NO partial unique index
// at all. If attempt 1 commits and reports a transport failure, attempt 2
// inserts a SECOND row and the request's tokens and cost are double-counted in
// token_usage and in both rollups. An over-count is worse than a missing row —
// it is wrong data that looks right, and no later reconciliation can tell which
// of the two rows was the duplicate.
//
// WHY NOT REJECT THE EVENT. Dropping it would also lose the org, model, token
// counts and cost of real provider spend. A synthetic id gives up nothing that
// was not already lost: it is unjoinable to an attempt, which is exactly what
// the missing id meant, and the alert below names it so the join can be repaired
// by hand.
//
// Minting once here rather than per attempt is the whole point: a fresh id per
// retry would defeat the index just as thoroughly as NULL.
//
// Client telemetry is rejected at intake before this inference-only helper.
func (s *Service) ensureExecutionID(event UsageEvent) UsageEvent {
	if hasExecutionID(event) {
		return event
	}

	synthetic := NewExecutionID()
	event.ExecutionID = synthetic
	s.logger.Error().
		Str("model", event.Model).
		Str("provider", event.Provider).
		Str("source", event.Source).
		Uint("user_id", event.UserID).
		Str("synthetic_execution_id", synthetic.String()).
		Msg("usage_execution_id_synthesized: a billable usage row arrived with no execution_id " +
			"(A0 EX-1), so one was minted to keep the row deduplicated; it corresponds to NO " +
			"billing attempt and the funnel site that built this event is not minting one")
	return event
}

// withOrganization fills a missing OrganizationID so org-scoped usage
// analytics see every row. Events that already carry an org (proxy paths
// attribute via the usage-limit subject) pass through unchanged.
func (s *Service) withOrganization(ctx context.Context, event UsageEvent) UsageEvent {
	if event.OrganizationID != nil || event.OrganizationResolved {
		return event
	}
	event.OrganizationID = s.ResolveOrganization(ctx, event.UserID)
	return event
}

// ResolveOrganization resolves the owning organization for a user via the
// attribution chain Record applies to org-less events: the user's sole org
// membership. Returns nil when attribution is ambiguous. Batch callers can
// stamp each event so the per-event fallback short-circuits.
func (s *Service) ResolveOrganization(ctx context.Context, userID uint) *uint {
	if s == nil || s.subjectResolver == nil || userID == 0 {
		return nil
	}
	subject := s.subjectResolver.ResolveSubject(ctx, userID, nil, nil)
	return subject.OrganizationID
}

// withRetry runs fn up to len(recordRetryBackoff)+1 times, backing off
// between attempts. It gives up immediately once ctx is done so a
// cancelled caller doesn't keep hammering the database.
func (s *Service) withRetry(ctx context.Context, op string, fn func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if errors.Is(err, errNoRetry) {
			return err
		}
		if attempt >= len(recordRetryBackoff) || ctx.Err() != nil {
			return err
		}
		s.logger.Warn().Err(err).
			Str("op", op).
			Int("attempt", attempt+1).
			Msg("usage record attempt failed; retrying")
		select {
		case <-ctx.Done():
			return err
		case <-time.After(recordRetryBackoff[attempt]):
		}
	}
}

// logDropped emits the alertable signal for a usage record that was
// permanently lost after retries. Keep the message stable — Loki alerts
// match on "usage_record_dropped".
func (s *Service) logDropped(err error, op string, event UsageEvent) {
	if s.journal != nil {
		s.logger.Error().Err(err).Str("op", op).Msg("usage_record_pending: durable evidence retained for replay")
		return
	}
	s.logger.Error().Err(err).
		Str("op", op).
		Str("model", event.Model).
		Str("provider", event.Provider).
		Str("source", event.Source).
		Uint("user_id", event.UserID).
		Int("total_tokens", event.TotalTokens).
		Msg("usage_record_dropped: analytics write lost after retries")
}

// logKeyConflict reports an insert refused because the key was already taken.
//
// IT DOES NOT CLAIM THE DATA IS SAFE. Without reading the existing row back,
// this code cannot tell whether the row belongs to this call — an earlier
// attempt that committed and reported a transport failure — or to a different
// one, which is what an id reuse or a request_id collision looks like. In the
// second case THIS request's metering is genuinely missing.
//
// So it is a distinct alertable signal rather than a downgrade: separate from
// usage_record_dropped, because the remedy differs (find the conflicting row,
// not the lost one), but not reassuring, because "nothing was lost" is exactly
// the thing that has not been established. Client telemetry retries are
// handled independently in their activity store.
func (s *Service) logKeyConflict(err error, event UsageEvent) {
	s.logger.Error().Err(err).
		Str("model", event.Model).
		Str("provider", event.Provider).
		Str("source", event.Source).
		Str("execution_id", executionIDForLog(event)).
		Str("request_id", requestIDForLog(event)).
		Msg("usage_record_key_conflict: token_usage already holds a row for this key, so the " +
			"insert was refused; whether that row is this request's own retry or a different " +
			"request's is NOT established here — inspect the conflicting row")
}

func buildTokenUsage(event UsageEvent) *tokenusage.TokenUsage {
	var orgID *int64
	if event.OrganizationID != nil {
		v := int64(*event.OrganizationID) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
		orgID = &v
	}

	// The team is carried, never derived. Leaving it nil when the event has no
	// team is the honest answer: a personal key with no default team and a
	// session caller genuinely have no container, and guessing one by joining
	// team_members would be wrong for anyone in two teams.
	var teamID *int64
	if event.TeamID != nil {
		v := int64(*event.TeamID) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
		teamID = &v
	}

	var status, upstreamStatus *int16
	if event.Status != nil {
		v := int16(*event.Status) //nolint:gosec // G115: HTTP status codes fit in int16
		status = &v
	}
	if event.UpstreamStatus != nil {
		v := int16(*event.UpstreamStatus) //nolint:gosec // G115: HTTP status codes fit in int16
		upstreamStatus = &v
	}
	var errorClass, finishReason *string
	if event.ErrorClass != "" {
		v := event.ErrorClass
		errorClass = &v
	}
	if event.FinishReason != "" {
		v := event.FinishReason
		finishReason = &v
	}

	return &tokenusage.TokenUsage{
		RunID:     event.RunID,
		CostBasis: event.CostBasis, PricingVersion: event.PricingVersion, RoutingDecision: event.RoutingDecision,
		UserID:                       fmt.Sprintf("%d", event.UserID),
		ProjectID:                    event.ProjectID,
		OrganizationID:               orgID,
		TeamID:                       teamID,
		Model:                        event.Model,
		Provider:                     event.Provider,
		ExecutionID:                  executionIDColumn(event.ExecutionID),
		PromptTokens:                 event.InputTokens,
		CompletionTokens:             event.OutputTokens,
		TotalTokens:                  event.TotalTokens,
		EstimatedCostUSD:             event.CostUSD,
		ProviderCostUSD:              event.ProviderCostUSD,
		RequestID:                    event.RequestID,
		Stream:                       event.Stream,
		UserAgent:                    event.UserAgent,
		ClientName:                   event.ClientName,
		WorkloadClass:                event.WorkloadClass,
		LaunchID:                     event.LaunchID,
		ClientSessionID:              event.ClientSessionID,
		UpstreamRequestID:            event.UpstreamRequestID,
		Source:                       event.Source,
		CacheReadTokens:              event.CacheReadTokens,
		CacheCreationTokens:          event.CacheCreationTokens,
		CacheCreation1hTokens:        event.CacheCreation1hTokens,
		Tags:                         tagsColumn(event.Tags),
		UsageLimitReservationGroupID: event.UsageLimitReservationGroupID,
		RoutingTarget:                event.RoutingTarget,
		APIKeyID:                     event.APIKeyID,
		AgentType:                    event.AgentType,
		AgentID:                      event.AgentID,
		AgentRevision:                event.AgentRevision,
		DurationMS:                   event.DurationMS,
		TimeToFirstTokenMS:           event.TimeToFirstTokenMS,
		CredentialSource:             credentialSourceColumn(event.CredentialSource),
		PoolCredentialID:             event.PoolCredentialID,
		OrgCredentialID:              event.OrgCredentialID,
		ListCostUSD:                  event.ListCostUSD,
		Status:                       status,
		UpstreamStatus:               upstreamStatus,
		ErrorClass:                   errorClass,
		FinishReason:                 finishReason,
		UsageReported:                event.UsageReported,
		CreatedAt:                    event.CreatedAt,
	}
}

// credentialSourceColumn maps the event's credential source onto the nullable
// token_usage column: empty means "not captured", never a fake default.
func credentialSourceColumn(src string) *string {
	if src == "" {
		return nil
	}
	v := src
	return &v
}

// tagsColumn keeps an untagged row's tags NULL rather than an empty array.
func tagsColumn(tags []string) pq.StringArray {
	if len(tags) == 0 {
		return nil
	}
	return pq.StringArray(tags)
}
