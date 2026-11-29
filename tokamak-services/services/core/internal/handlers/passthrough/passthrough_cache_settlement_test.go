package passthrough

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/inference"
)

// capturingTokenRepo keeps the rows RecordUsage writes. The embedded nil
// interface satisfies the rest of the (large) repository method set at compile
// time and panics loudly if this test ever reaches one.
type capturingTokenRepo struct {
	tokenusage.Repository

	mu   sync.Mutex
	rows []tokenusage.TokenUsage
}

// CreateBatchWithRollups is the path RecordUsage actually reaches: the service
// funnels a single record through RecordUsageBatch.
func (r *capturingTokenRepo) CreateBatchWithRollups(
	_ context.Context, rows []*tokenusage.TokenUsage,
) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range rows {
		if row != nil {
			r.rows = append(r.rows, *row)
		}
	}
	return int64(len(rows)), nil
}

func (r *capturingTokenRepo) snapshot() []tokenusage.TokenUsage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tokenusage.TokenUsage(nil), r.rows...)
}

// TestRecordUsage_CacheClassesReachTheRowAndTheLimit is the handler half of A2.
//
// The scanner can now decode both Anthropic cache classes, but the producer has
// to carry them the rest of the way or the fix stops at the struct. Before this
// change `token_usage.cache_read_tokens` was 0 on EVERY passthrough row — so no
// dashboard could show the gap — and both the row total and the usage-limit
// finalize were `prompt + completion`, which let a heavily cached caller consume
// 128k tokens against a limit that recorded 12.
func TestRecordUsage_CacheClassesReachTheRowAndTheLimit(t *testing.T) {
	repo := &capturingTokenRepo{}
	limitRepo := &recordingLimitRepo{}
	limits := usagelimits.NewService(limitRepo)
	// The finalize rides on the token_usage write when it succeeds, so the
	// finalizer is wired into the tracking service rather than left to
	// RecordUsage's failure fallback.
	tracking := usagetracking.NewService(
		tokenusage.NewService(repo), limits, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"claude-sonnet-4-5"}`, false)
	group := "grp_cached_forward"

	// The live shape the defect was found in: 120k served from cache, 8k written to
	// it, four uncached prompt tokens.
	settled := RecordUsage(c, tracking, limits, 42, "claude-sonnet-4-5", "anthropic",
		http.StatusOK,
		&inference.PassthroughUsage{
			Found: true, PromptTokens: 4, CompletionTokens: 91,
			CacheReadTokens: 120000, CacheWriteTokens: 8000,
		},
		UsageIdentity{ReservationGroupID: &group})
	if !settled {
		t.Fatal("a forward the upstream reported counts for must discharge the reservation")
	}

	rows := repo.snapshot()
	if len(rows) != 1 {
		t.Fatalf("expected exactly one token_usage row, got %d", len(rows))
	}
	row := rows[0]
	if row.CacheReadTokens != 120000 {
		t.Errorf("cache_read_tokens = %d, want 120000 — this column was 0 on every "+
			"passthrough row, which is why the under-charge was invisible", row.CacheReadTokens)
	}
	if row.CacheCreationTokens != 8000 {
		t.Errorf("cache_creation_tokens = %d, want 8000", row.CacheCreationTokens)
	}
	if row.PromptTokens != 4 || row.CompletionTokens != 91 {
		t.Errorf("prompt/completion = %d/%d, want 4/91 (the cache classes are DISJOINT "+
			"from the prompt in this dialect, not carved out of it)",
			row.PromptTokens, row.CompletionTokens)
	}
	if row.TotalTokens != 128095 {
		t.Errorf("total_tokens = %d, want 128095 summed across all four classes",
			row.TotalTokens)
	}

	groups, amounts := limitRepo.snapshot()
	if len(groups) != 1 || groups[0] != group {
		t.Fatalf("expected exactly one finalize of %q, got %v", group, groups)
	}
	if amounts[0].TotalTokens != 128095 {
		t.Errorf("the usage limit was finalized at %d tokens, want 128095: a cached "+
			"forward consumes the cache-read tokens as surely as the uncached ones",
			amounts[0].TotalTokens)
	}
}

// TestRecordUsage_NoCacheTokensIsUnchanged pins that the uncached forward — the
// overwhelming majority — writes exactly the row it always did.
func TestRecordUsage_NoCacheTokensIsUnchanged(t *testing.T) {
	repo := &capturingTokenRepo{}
	tracking := usagetracking.NewService(
		tokenusage.NewService(repo), nil, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"gpt-5"}`, false)
	RecordUsage(c, tracking, nil, 42, "gpt-5", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 11, CompletionTokens: 7},
		UsageIdentity{})

	rows := repo.snapshot()
	if len(rows) != 1 {
		t.Fatalf("expected exactly one token_usage row, got %d", len(rows))
	}
	if rows[0].TotalTokens != 18 || rows[0].CacheReadTokens != 0 || rows[0].CacheCreationTokens != 0 {
		t.Fatalf("uncached forward wrote %+v; want total 18 and no cache tokens",
			rows[0])
	}
}
