package usagetracking

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

func newWriterTestService(repo tokenusage.Repository, finalizer *recordingFinalizer) *Service {
	svc := NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())
	svc.ConfigureWriter(WriterConfig{BufferSize: 16, BatchSize: 2, FlushInterval: 20 * time.Millisecond})
	return svc
}

// syncRecordingRepo is a mutex-guarded recording repo for tests that read
// while a goroutine may still be writing (the no-writer fallback path). The
// embedded recordingTokenRepo only satisfies the rest of the interface —
// its storage is unused.
type syncRecordingRepo struct {
	recordingTokenRepo
	mu   sync.Mutex
	rows int
}

func (r *syncRecordingRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rows
}

func (r *syncRecordingRepo) Create(ctx context.Context, usage *tokenusage.TokenUsage) error {
	_, err := r.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{usage})
	return err
}

func (r *syncRecordingRepo) CreateBatchWithRollups(_ context.Context, usages []*tokenusage.TokenUsage) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows += len(usages)
	return int64(len(usages)), nil
}

func TestBatchWriterFlushesAndFinalizesReservations(t *testing.T) {
	repo := &recordingTokenRepo{}
	finalizer := &recordingFinalizer{}
	svc := newWriterTestService(repo, finalizer)

	svc.Start()

	group := "0d2f6a44-2f4e-4d0c-9e0a-000000000001"
	ok := svc.Submit(UsageEvent{
		UserID:                       7,
		Model:                        "anthropic/claude-sonnet-4-5",
		Provider:                     "anthropic",
		InputTokens:                  100,
		OutputTokens:                 50,
		CostUSD:                      decimal.NewFromFloat(0.5),
		HasExplicitCost:              true,
		RecordTokenUsage:             true,
		UsageLimitReservationGroupID: &group,
	})
	if !ok {
		t.Fatal("submit rejected with room in the queue")
	}
	// Not recorded: RecordTokenUsage=false events never persist.
	svc.Submit(UsageEvent{UserID: 7, Model: "m", Provider: "p"})

	svc.Stop()

	if len(repo.created) != 1 {
		t.Fatalf("expected 1 persisted row, got %d", len(repo.created))
	}
	row := repo.created[0]
	if row.TotalTokens != 150 {
		t.Fatalf("expected normalized total 150, got %d", row.TotalTokens)
	}
	if finalizer.calls != 1 || finalizer.gotGroupID != group {
		t.Fatalf("reservation not finalized once for %s: calls=%d group=%s", group, finalizer.calls, finalizer.gotGroupID)
	}
	if finalizer.gotAmount.TotalTokens != 150 || !finalizer.gotAmount.CostUSD.Equal(decimal.NewFromFloat(0.5)) {
		t.Fatalf("finalized with wrong actuals: %+v", finalizer.gotAmount)
	}
}

func TestBatchWriterFinalizesEvenWhenWriteFailsPermanently(t *testing.T) {
	repo := &flakyTokenRepo{failures: 99}
	finalizer := &recordingFinalizer{}
	svc := NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())
	svc.ConfigureWriter(WriterConfig{BufferSize: 4, BatchSize: 1, FlushInterval: 10 * time.Millisecond})
	svc.Start()

	group := "0d2f6a44-2f4e-4d0c-9e0a-000000000002"
	svc.Submit(UsageEvent{
		UserID:                       7,
		Model:                        "m",
		Provider:                     "p",
		InputTokens:                  10,
		RecordTokenUsage:             true,
		UsageLimitReservationGroupID: &group,
	})
	svc.Stop()

	if len(repo.created) != 0 {
		t.Fatalf("write should have failed permanently, got %d rows", len(repo.created))
	}
	if finalizer.calls == 0 || finalizer.gotGroupID != group {
		t.Fatal("reservation must settle with actual amounts even when the analytics write is lost")
	}
}

func TestSubmitAfterStopIsRejected(t *testing.T) {
	repo := &recordingTokenRepo{}
	svc := newWriterTestService(repo, &recordingFinalizer{})
	svc.Start()
	svc.Stop()

	if svc.Submit(UsageEvent{UserID: 1, Model: "m", Provider: "p", RecordTokenUsage: true}) {
		t.Fatal("submit after stop must return false so the caller keeps reservation ownership")
	}
}

func TestSubmitWithoutWriterFallsBackSynchronously(t *testing.T) {
	repo := &syncRecordingRepo{}
	svc := NewService(tokenusage.NewService(repo), &recordingFinalizer{}, nil, zerolog.Nop())

	if !svc.Submit(UsageEvent{UserID: 1, Model: "m", Provider: "p", InputTokens: 5, RecordTokenUsage: true}) {
		t.Fatal("fallback submit must accept")
	}
	// The fallback is a fire-and-forget goroutine; poll briefly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if repo.count() == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fallback path never persisted the event (rows=%d)", repo.count())
}

func TestBatchWriterSettlesReservationsOfUnrecordedEvents(t *testing.T) {
	repo := &recordingTokenRepo{}
	finalizer := &recordingFinalizer{}
	svc := newWriterTestService(repo, finalizer)
	svc.Start()

	group := "0d2f6a44-2f4e-4d0c-9e0a-000000000003"
	// RecordTokenUsage deliberately false: no row is written, but Submit
	// returns true, so the pipeline owns the reservation and must settle it.
	ok := svc.Submit(UsageEvent{
		UserID:                       7,
		Model:                        "m",
		Provider:                     "p",
		InputTokens:                  10,
		OutputTokens:                 5,
		CostUSD:                      decimal.NewFromFloat(0.25),
		HasExplicitCost:              true,
		UsageLimitReservationGroupID: &group,
	})
	if !ok {
		t.Fatal("submit rejected with room in the queue")
	}
	svc.Stop()

	if len(repo.created) != 0 {
		t.Fatalf("expected no persisted rows, got %d", len(repo.created))
	}
	if finalizer.calls != 1 || finalizer.gotGroupID != group {
		t.Fatalf("skipped event's reservation must settle: calls=%d group=%q", finalizer.calls, finalizer.gotGroupID)
	}
	if finalizer.gotAmount.TotalTokens != 15 || !finalizer.gotAmount.CostUSD.Equal(decimal.NewFromFloat(0.25)) {
		t.Fatalf("settled with wrong actuals: %+v", finalizer.gotAmount)
	}
}

// TestLegacyFallbackSettlesReservationsOfUnrecordedEvents is the same
// guarantee as the batch writer's, on the path Submit takes before Start()
// is called — the one gateway-mode binaries run. Record returns nil for an
// event it deliberately does not persist, so a nil error there must not be
// read as "the reservation settled".
func TestLegacyFallbackSettlesReservationsOfUnrecordedEvents(t *testing.T) {
	repo := &syncRecordingRepo{}
	finalizer := &recordingFinalizer{}
	// No ConfigureWriter/Start: Submit falls through to the legacy goroutine.
	svc := NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())

	group := "0d2f6a44-2f4e-4d0c-9e0a-000000000004"
	if !svc.Submit(UsageEvent{
		UserID:                       7,
		Model:                        "m",
		Provider:                     "p",
		InputTokens:                  10,
		OutputTokens:                 5,
		CostUSD:                      decimal.NewFromFloat(0.25),
		HasExplicitCost:              true,
		UsageLimitReservationGroupID: &group,
	}) {
		t.Fatal("submit rejected on the legacy path")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && finalizer.calls == 0 {
		time.Sleep(5 * time.Millisecond)
	}

	if repo.count() != 0 {
		t.Fatalf("expected no persisted rows, got %d", repo.count())
	}
	if finalizer.calls != 1 || finalizer.gotGroupID != group {
		t.Fatalf("skipped event's reservation must settle on the legacy path too: calls=%d group=%q",
			finalizer.calls, finalizer.gotGroupID)
	}
	if finalizer.gotAmount.TotalTokens != 15 || !finalizer.gotAmount.CostUSD.Equal(decimal.NewFromFloat(0.25)) {
		t.Fatalf("settled with wrong actuals: %+v", finalizer.gotAmount)
	}
}

func TestBatchWriterRejectsTelemetryBeforeWritingOrFinalizing(t *testing.T) {
	repo := &recordingTokenRepo{}
	finalizer := &recordingFinalizer{}
	svc := newWriterTestService(repo, finalizer)
	writer := newBatchWriter(svc, WriterConfig{})
	group := "server-pool-request"
	event := UsageEvent{Source: "proxy", CredentialSource: "pool", Model: "claude-sonnet",
		RecordTokenUsage: true, InputTokens: 10, OutputTokens: 2, UsageLimitReservationGroupID: &group}
	telemetry := event
	telemetry.Source = " OTLP "
	skipped := telemetry
	skipped.RecordTokenUsage = false
	if writer.submit(telemetry) || writer.submit(skipped) {
		t.Fatal("writer accepted client telemetry")
	}
	writer.flush([]UsageEvent{telemetry, event, skipped})
	if len(repo.created) != 1 || finalizer.calls != 1 {
		t.Fatalf("expected one server usage row/finalization: rows=%d finalizations=%d", len(repo.created), finalizer.calls)
	}
	if err := svc.settleSkipped(context.Background(), skipped); !errors.Is(err, ErrClientTelemetryNotUsage) || finalizer.calls != 1 {
		t.Fatal("skipped client telemetry changed quota")
	}
}
