package usagetracking

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

func TestServiceRecordWritesNormalizedTokenUsage(t *testing.T) {
	tokenRepo := &recordingTokenRepo{}
	svc := NewService(
		tokenusage.NewService(tokenRepo),
		nil,
		nil,
		zerolog.Nop(),
	)

	requestID := "req_123"
	projectID := "prj_123"
	createdAt := time.Date(2026, time.March, 31, 12, 0, 0, 0, time.UTC)
	err := svc.Record(context.Background(), UsageEvent{
		UserID:              42,
		ProjectID:           &projectID,
		RequestID:           &requestID,
		Model:               "gpt-5",
		Provider:            "tokamak",
		RoutingTarget:       "  minimaxai/minimax-m2.5  ",
		InputTokens:         100,
		OutputTokens:        25,
		CacheReadTokens:     5,
		CacheCreationTokens: 10,
		RecordTokenUsage:    true,
		Source:              "proxy",
		CreatedAt:           createdAt,
		CostUSD:             decimal.NewFromFloat(0.42),
		HasExplicitCost:     true,
	})
	if err != nil {
		t.Fatalf("expected record to succeed, got error: %v", err)
	}

	if len(tokenRepo.created) != 1 {
		t.Fatalf("expected 1 token usage record, got %d", len(tokenRepo.created))
	}

	tokenRecord := tokenRepo.created[0]
	if tokenRecord.UserID != "42" {
		t.Fatalf("expected token user id 42, got %q", tokenRecord.UserID)
	}
	if tokenRecord.TotalTokens != 140 {
		t.Fatalf("expected token total 140, got %d", tokenRecord.TotalTokens)
	}
	if !tokenRecord.EstimatedCostUSD.Equal(decimal.NewFromFloat(0.42)) {
		t.Fatalf("unexpected token cost: %s", tokenRecord.EstimatedCostUSD.String())
	}
	if tokenRecord.Source != "proxy" {
		t.Fatalf("expected token source proxy, got %q", tokenRecord.Source)
	}
	if tokenRecord.RoutingTarget != "minimaxai/minimax-m2.5" {
		t.Fatalf("expected trimmed routing target, got %q", tokenRecord.RoutingTarget)
	}
	if tokenRecord.RequestID == nil || *tokenRecord.RequestID != requestID {
		t.Fatalf("unexpected token request id: %+v", tokenRecord.RequestID)
	}
	if !tokenRecord.CreatedAt.Equal(createdAt) {
		t.Fatalf("expected created_at to pass through, got %s", tokenRecord.CreatedAt)
	}
}

// TestServiceRecordFinalizesUsageLimitReservation pins the revenue-critical
// hand-off: once the token_usage row lands, the reservation held by the
// pre-flight limit check is finalized with the ACTUAL usage so windows
// converge on real spend rather than the estimate.
func TestServiceRecordFinalizesUsageLimitReservation(t *testing.T) {
	tokenRepo := &recordingTokenRepo{}
	finalizer := &recordingFinalizer{}
	svc := NewService(tokenusage.NewService(tokenRepo), finalizer, nil, zerolog.Nop())

	group := "grp_123"
	err := svc.Record(context.Background(), UsageEvent{
		UserID:                       42,
		Model:                        "gpt-5",
		Provider:                     "tokamak",
		InputTokens:                  100,
		OutputTokens:                 40,
		RecordTokenUsage:             true,
		UsageLimitReservationGroupID: &group,
		CostUSD:                      decimal.NewFromFloat(0.42),
		HasExplicitCost:              true,
	})
	if err != nil {
		t.Fatalf("expected record to succeed, got error: %v", err)
	}
	if finalizer.calls != 1 {
		t.Fatalf("expected exactly one finalize call, got %d", finalizer.calls)
	}
	if finalizer.gotGroupID != group {
		t.Fatalf("expected reservation group %q, got %q", group, finalizer.gotGroupID)
	}
	if finalizer.gotAmount.Requests != 1 || finalizer.gotAmount.TotalTokens != 140 {
		t.Fatalf("unexpected finalized amount: %+v", finalizer.gotAmount)
	}
	if !finalizer.gotAmount.CostUSD.Equal(decimal.NewFromFloat(0.42)) {
		t.Fatalf("unexpected finalized cost: %s", finalizer.gotAmount.CostUSD.String())
	}
}

// TestServiceRecordSkipsFinalizeWhenTokenWriteFails keeps the guard that a
// lost analytics row does not silently consume the caller's reservation.
func TestServiceRecordSkipsFinalizeWhenTokenWriteFails(t *testing.T) {
	tokenRepo := &flakyTokenRepo{failures: 99}
	finalizer := &recordingFinalizer{}
	svc := NewService(tokenusage.NewService(tokenRepo), finalizer, nil, zerolog.Nop())

	group := "grp_123"
	err := svc.Record(context.Background(), UsageEvent{
		UserID:                       42,
		Model:                        "gpt-5",
		Provider:                     "tokamak",
		InputTokens:                  10,
		RecordTokenUsage:             true,
		UsageLimitReservationGroupID: &group,
	})
	if err == nil {
		t.Fatal("expected an error when the token usage write is lost")
	}
	if finalizer.calls != 0 {
		t.Fatalf("expected no finalize call after a dropped row, got %d", finalizer.calls)
	}
}

// TestServiceRecordRetriesTransientFinalizeFailure mirrors the token_usage
// retry policy for the reservation finalize step.
func TestServiceRecordRetriesTransientFinalizeFailure(t *testing.T) {
	tokenRepo := &recordingTokenRepo{}
	finalizer := &recordingFinalizer{failures: 1}
	svc := NewService(tokenusage.NewService(tokenRepo), finalizer, nil, zerolog.Nop())

	group := "grp_123"
	err := svc.Record(context.Background(), UsageEvent{
		UserID:                       42,
		Model:                        "gpt-5",
		Provider:                     "tokamak",
		InputTokens:                  10,
		RecordTokenUsage:             true,
		UsageLimitReservationGroupID: &group,
	})
	if err != nil {
		t.Fatalf("expected retry to recover from a transient finalize failure, got: %v", err)
	}
	if finalizer.calls != 2 {
		t.Fatalf("expected 2 finalize attempts (1 failure + 1 success), got %d", finalizer.calls)
	}
}

// recordingFinalizer captures the reservation finalization the usage
// tracker performs after a successful token_usage write.
type recordingFinalizer struct {
	failures   int
	calls      int
	gotGroupID string
	gotAmount  usagelimits.Amount
}

func (f *recordingFinalizer) FinalizeReservationGroup(_ context.Context, groupID string, actual usagelimits.Amount) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("transient finalize error")
	}
	f.gotGroupID = groupID
	f.gotAmount = actual
	return nil
}

func TestServiceRecordResolvesMissingOrganization(t *testing.T) {
	org := uint(31)
	resolver := &stubSubjectResolver{orgID: &org}

	t.Run("fills org from resolver when event has none", func(t *testing.T) {
		tokenRepo := &recordingTokenRepo{}
		svc := NewService(tokenusage.NewService(tokenRepo), nil, resolver, zerolog.Nop())

		err := svc.Record(context.Background(), UsageEvent{
			UserID:           42,
			Model:            "gpt-5",
			Provider:         "tokamak",
			InputTokens:      10,
			RecordTokenUsage: true,
		})
		if err != nil {
			t.Fatalf("expected record to succeed, got error: %v", err)
		}
		if resolver.calls != 1 {
			t.Fatalf("expected exactly one resolver call, got %d", resolver.calls)
		}
		if resolver.lastUserID != 42 {
			t.Fatalf("expected resolver to receive user 42, got %d", resolver.lastUserID)
		}
		record := tokenRepo.created[0]
		if record.OrganizationID == nil || *record.OrganizationID != 31 {
			t.Fatalf("expected organization 31 on token usage, got %+v", record.OrganizationID)
		}
	})

	t.Run("keeps explicit org without consulting resolver", func(t *testing.T) {
		tokenRepo := &recordingTokenRepo{}
		tracking := &stubSubjectResolver{orgID: &org}
		svc := NewService(tokenusage.NewService(tokenRepo), nil, tracking, zerolog.Nop())

		explicit := uint(7)
		err := svc.Record(context.Background(), UsageEvent{
			UserID:           42,
			OrganizationID:   &explicit,
			Model:            "gpt-5",
			Provider:         "tokamak",
			InputTokens:      10,
			RecordTokenUsage: true,
		})
		if err != nil {
			t.Fatalf("expected record to succeed, got error: %v", err)
		}
		if tracking.calls != 0 {
			t.Fatalf("expected resolver to be skipped, got %d calls", tracking.calls)
		}
		record := tokenRepo.created[0]
		if record.OrganizationID == nil || *record.OrganizationID != 7 {
			t.Fatalf("expected explicit organization 7, got %+v", record.OrganizationID)
		}
	})

	t.Run("leaves the row unattributed when the resolver finds no org", func(t *testing.T) {
		tokenRepo := &recordingTokenRepo{}
		tracking := &stubSubjectResolver{orgID: nil}
		svc := NewService(tokenusage.NewService(tokenRepo), nil, tracking, zerolog.Nop())

		err := svc.Record(context.Background(), UsageEvent{
			UserID:           42,
			Model:            "gpt-5",
			Provider:         "tokamak",
			InputTokens:      10,
			RecordTokenUsage: true,
		})
		if err != nil {
			t.Fatalf("expected record to succeed, got error: %v", err)
		}
		if tracking.calls != 1 {
			t.Fatalf("expected one resolver call, got %d", tracking.calls)
		}
		if tokenRepo.created[0].OrganizationID != nil {
			t.Fatalf("expected nil organization, got %+v", tokenRepo.created[0].OrganizationID)
		}
	})

	t.Run("skips resolution without a user id", func(t *testing.T) {
		tokenRepo := &recordingTokenRepo{}
		tracking := &stubSubjectResolver{orgID: &org}
		svc := NewService(tokenusage.NewService(tokenRepo), nil, tracking, zerolog.Nop())

		err := svc.Record(context.Background(), UsageEvent{
			Model:            "gpt-5",
			Provider:         "tokamak",
			InputTokens:      10,
			RecordTokenUsage: true,
		})
		if err != nil {
			t.Fatalf("expected record to succeed, got error: %v", err)
		}
		if tracking.calls != 0 {
			t.Fatalf("expected resolver to be skipped, got %d calls", tracking.calls)
		}
		if tokenRepo.created[0].OrganizationID != nil {
			t.Fatalf("expected nil organization, got %+v", tokenRepo.created[0].OrganizationID)
		}
	})
}

func TestResolveOrganization(t *testing.T) {
	org := uint(31)

	t.Run("resolves via subject for the user", func(t *testing.T) {
		resolver := &stubSubjectResolver{orgID: &org}
		svc := NewService(nil, nil, resolver, zerolog.Nop())

		got := svc.ResolveOrganization(context.Background(), 42)
		if got == nil || *got != 31 {
			t.Fatalf("expected organization 31, got %+v", got)
		}
		if resolver.calls != 1 {
			t.Fatalf("expected one subject call, got %d", resolver.calls)
		}
		if resolver.lastUserID != 42 {
			t.Fatalf("expected user 42 forwarded, got %d", resolver.lastUserID)
		}
	})

	t.Run("returns nil when the subject carries no org", func(t *testing.T) {
		resolver := &stubSubjectResolver{orgID: nil}
		svc := NewService(nil, nil, resolver, zerolog.Nop())

		if got := svc.ResolveOrganization(context.Background(), 42); got != nil {
			t.Fatalf("expected nil organization, got %+v", got)
		}
		if resolver.calls != 1 {
			t.Fatalf("expected one subject call, got %d", resolver.calls)
		}
	})

	t.Run("returns nil without a user id", func(t *testing.T) {
		resolver := &stubSubjectResolver{orgID: &org}
		svc := NewService(nil, nil, resolver, zerolog.Nop())

		if got := svc.ResolveOrganization(context.Background(), 0); got != nil {
			t.Fatalf("expected nil organization, got %+v", got)
		}
		if resolver.calls != 0 {
			t.Fatalf("expected resolver to be skipped, got %d calls", resolver.calls)
		}
	})

	t.Run("nil receiver and nil resolver are safe", func(t *testing.T) {
		var nilSvc *Service
		if got := nilSvc.ResolveOrganization(context.Background(), 42); got != nil {
			t.Fatalf("expected nil from nil service, got %+v", got)
		}
		svc := NewService(nil, nil, nil, zerolog.Nop())
		if got := svc.ResolveOrganization(context.Background(), 42); got != nil {
			t.Fatalf("expected nil without resolver, got %+v", got)
		}
	})
}

type stubSubjectResolver struct {
	orgID      *uint
	calls      int
	lastUserID uint
}

func (s *stubSubjectResolver) ResolveSubject(_ context.Context, userID uint, _, _ *uint) usagelimits.Subject {
	s.calls++
	s.lastUserID = userID
	return usagelimits.Subject{UserID: userID, OrganizationID: s.orgID}
}

type recordingTokenRepo struct {
	created []*tokenusage.TokenUsage
}

func (r *recordingTokenRepo) Create(_ context.Context, usage *tokenusage.TokenUsage) error {
	copy := *usage
	r.created = append(r.created, &copy)
	return nil
}

// CreateForSettlement is the AT-17 settle transaction's writer. These tests
// exercise the ANALYTICS path, which uses Create, so it records identically and the
// adoption behaviour is covered where it matters (the real repository).
func (r *recordingTokenRepo) CreateForSettlement(ctx context.Context, usage *tokenusage.TokenUsage) error {
	return r.Create(ctx, usage)
}

func (r *recordingTokenRepo) CreateBatchWithRollups(ctx context.Context, usages []*tokenusage.TokenUsage) (int64, error) {
	for _, u := range usages {
		_ = r.Create(ctx, u)
	}
	return int64(len(usages)), nil
}

func (r *recordingTokenRepo) GetGenerationByRequestID(context.Context, string, string) (*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetActivityPoints(context.Context, tokenusage.ActivityFilter) ([]tokenusage.ActivityPoint, error) {
	return nil, nil
}

func (r *recordingTokenRepo) ListUserRequests(context.Context, tokenusage.RequestFilter) ([]*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUserKeyUsage(context.Context, string, time.Time, time.Time) ([]tokenusage.KeyUsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUserKeyTotals(context.Context, string, string, time.Time, time.Time) (tokenusage.KeyUsageSummary, error) {
	return tokenusage.KeyUsageSummary{}, nil
}

func (r *recordingTokenRepo) GetByID(context.Context, int64) (*tokenusage.TokenUsage, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUserUsage(context.Context, string, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetDailyAggregates(context.Context, tokenusage.UsageFilter) ([]tokenusage.DailyAggregate, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetTopUsers(context.Context, time.Time, time.Time, int, string) ([]tokenusage.UserUsage, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetTotalUsage(context.Context, time.Time, time.Time, string) (*tokenusage.UsageSummary, error) {
	return &tokenusage.UsageSummary{}, nil
}

func (r *recordingTokenRepo) GetUsageByModel(context.Context, time.Time, time.Time, string) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUsageByProvider(context.Context, time.Time, time.Time, string) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetActivityBuckets(context.Context, string, time.Time, time.Time) ([]tokenusage.ActivityBucket, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetAllUsersUsage(context.Context, time.Time, time.Time, int, int) ([]tokenusage.UserUsageDetail, int64, error) {
	return nil, 0, nil
}

func (r *recordingTokenRepo) GetUserUsageDetail(context.Context, string, time.Time, time.Time) (*tokenusage.UserUsageDetail, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUsageStatistics(context.Context, time.Time, time.Time) (*tokenusage.UsageStatistics, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUsageStatisticsWithGranularity(context.Context, time.Time, time.Time, tokenusage.Granularity) (*tokenusage.UsageStatistics, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetPlatformDailyTrends(context.Context, time.Time, time.Time, string) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetPlatformTrendsWithGranularity(context.Context, time.Time, time.Time, tokenusage.Granularity, string) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetLeaderboard(context.Context, tokenusage.LeaderboardFilter) ([]tokenusage.LeaderboardEntry, int64, error) {
	return nil, 0, nil
}

func (r *recordingTokenRepo) GetUserDailyUsageForLeaderboard(context.Context, []string, time.Time, time.Time) (map[string][]tokenusage.UserDailyUsage, error) {
	return map[string][]tokenusage.UserDailyUsage{}, nil
}

func (r *recordingTokenRepo) GetPlatformStats(context.Context, time.Time, time.Time, bool) (*tokenusage.PlatformStats, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUserEnhancedDetails(context.Context, string, time.Time, time.Time, bool) (*tokenusage.UserUsageDetailEnhanced, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetUsageByOrganization(context.Context, time.Time, time.Time) ([]tokenusage.OrgUsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetScopedTotalUsage(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) (*tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetScopedUsageByModel(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetScopedUsageByProvider(context.Context, tokenusage.ScopeFilter, time.Time, time.Time) ([]tokenusage.UsageSummary, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetScopedTrends(context.Context, tokenusage.ScopeFilter, time.Time, time.Time, tokenusage.Granularity) ([]tokenusage.PlatformDailyTrend, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetScopedMemberUsage(context.Context, tokenusage.ScopeFilter, time.Time, time.Time, int, int) ([]tokenusage.UserUsageDetail, int64, error) {
	return nil, 0, nil
}

func (r *recordingTokenRepo) GetAnalyticsTotals(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsTotals, error) {
	return tokenusage.AnalyticsTotals{}, nil
}

func (r *recordingTokenRepo) GetAnalyticsGroupedSeries(context.Context, tokenusage.AnalyticsQuery, tokenusage.ActivityGranularity, tokenusage.BreakdownDimension, int) ([]tokenusage.GroupedSeriesPoint, error) {
	return nil, nil
}

func (r *recordingTokenRepo) GetAnalyticsBreakdown(context.Context, tokenusage.AnalyticsQuery, tokenusage.BreakdownDimension, tokenusage.BreakdownSort, int, int) ([]tokenusage.BreakdownRow, int64, error) {
	return nil, 0, nil
}

func (r *recordingTokenRepo) GetAnalyticsReliability(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsReliability, error) {
	return tokenusage.AnalyticsReliability{}, nil
}

func (r *recordingTokenRepo) GetAnalyticsCostToServe(context.Context, tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	return tokenusage.AnalyticsCostToServe{}, nil
}
func (r *recordingTokenRepo) GetDailyExportRows(context.Context, tokenusage.AnalyticsQuery, int) ([]tokenusage.DailyExportRow, error) {
	return nil, nil
}
func (r *recordingTokenRepo) GetAnalyticsReliabilitySeries(context.Context, tokenusage.AnalyticsQuery, tokenusage.ActivityGranularity) ([]tokenusage.ReliabilityPoint, error) {
	return nil, nil
}

// flakyTokenRepo fails the first `failures` Create calls with a transient
// error, then delegates to the embedded recording repo.
type flakyTokenRepo struct {
	recordingTokenRepo
	failures int
	attempts int
}

func (r *flakyTokenRepo) Create(ctx context.Context, usage *tokenusage.TokenUsage) error {
	r.attempts++
	if r.attempts <= r.failures {
		return errors.New("transient db error")
	}
	return r.recordingTokenRepo.Create(ctx, usage)
}

// CreateBatchWithRollups must repeat the flaky behavior explicitly: the
// promoted method from the embedded recording repo would bypass the Create
// override (embedding is not virtual dispatch).
func (r *flakyTokenRepo) CreateBatchWithRollups(ctx context.Context, usages []*tokenusage.TokenUsage) (int64, error) {
	r.attempts++
	if r.attempts <= r.failures {
		return 0, errors.New("transient db error")
	}
	return r.recordingTokenRepo.CreateBatchWithRollups(ctx, usages)
}

func TestServiceRecordRetriesTransientTokenUsageFailure(t *testing.T) {
	tokenRepo := &flakyTokenRepo{failures: 1}
	svc := NewService(tokenusage.NewService(tokenRepo), nil, nil, zerolog.Nop())

	err := svc.Record(context.Background(), UsageEvent{
		UserID:           42,
		Model:            "minimaxai/minimax-m2.5",
		Provider:         "MiniMax Provider",
		InputTokens:      10,
		OutputTokens:     5,
		RecordTokenUsage: true,
		Source:           "proxy",
	})
	if err != nil {
		t.Fatalf("expected retry to recover from a transient failure, got: %v", err)
	}
	if tokenRepo.attempts != 2 {
		t.Fatalf("expected 2 create attempts (1 failure + 1 success), got %d", tokenRepo.attempts)
	}
	if len(tokenRepo.created) != 1 {
		t.Fatalf("expected exactly 1 token usage record, got %d", len(tokenRepo.created))
	}
}

func TestServiceRecordGivesUpAfterExhaustingRetries(t *testing.T) {
	tokenRepo := &flakyTokenRepo{failures: 99}
	svc := NewService(tokenusage.NewService(tokenRepo), nil, nil, zerolog.Nop())

	err := svc.Record(context.Background(), UsageEvent{
		UserID:           42,
		Model:            "minimaxai/minimax-m2.5",
		Provider:         "MiniMax Provider",
		InputTokens:      10,
		OutputTokens:     5,
		RecordTokenUsage: true,
		Source:           "proxy",
	})
	if err == nil {
		t.Fatal("expected an error after exhausting retries")
	}
	wantAttempts := len(recordRetryBackoff) + 1
	if tokenRepo.attempts != wantAttempts {
		t.Fatalf("expected %d create attempts, got %d", wantAttempts, tokenRepo.attempts)
	}
	if len(tokenRepo.created) != 0 {
		t.Fatalf("expected no token usage records, got %d", len(tokenRepo.created))
	}
}

func TestServiceRecordDoesNotRetryWhenContextCancelled(t *testing.T) {
	tokenRepo := &flakyTokenRepo{failures: 99}
	svc := NewService(tokenusage.NewService(tokenRepo), nil, nil, zerolog.Nop())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := svc.Record(ctx, UsageEvent{
		UserID:           42,
		Model:            "minimaxai/minimax-m2.5",
		Provider:         "MiniMax Provider",
		InputTokens:      10,
		OutputTokens:     5,
		RecordTokenUsage: true,
		Source:           "proxy",
	})
	if err == nil {
		t.Fatal("expected an error when context is cancelled")
	}
	if tokenRepo.attempts != 1 {
		t.Fatalf("expected a single attempt with a cancelled context, got %d", tokenRepo.attempts)
	}
}
