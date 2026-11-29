package passthrough

import (
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/inference"
)

// TestRecordUsage_SuccessRowCarriesLatencyMetaAndUpstreamStatus pins the half
// of the table that was empty.
//
// The failure-only row always carried the relay's latency and the request
// envelope (user agent, request id, api key). The row every SUCCESSFUL forward
// writes carried neither: every passthrough 200 had NULL
// duration_ms, user_agent, request_id and api_key_id while every 502 had all
// four. Latency monitoring, per-key attribution and request-id lookups were
// therefore keyed off the failures. It also pins upstream_status on a relayed
// response, which used to stay NULL by design and made every passthrough row
// indistinguishable from "the upstream never answered".
func TestRecordUsage_SuccessRowCarriesLatencyMetaAndUpstreamStatus(t *testing.T) {
	repo := &capturingTokenRepo{}
	limits := usagelimits.NewService(&recordingLimitRepo{})
	tracking := usagetracking.NewService(tokenusage.NewService(repo), limits, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"m"}`, false)
	c.Request.Header.Set("User-Agent", "openrouter-migration-probe/1.0")
	c.Request.Header.Set("X-Client-Name", "qa-sweep")
	group := "grp_success_meta"

	settled := RecordUsage(c, tracking, limits, 42, "m", "openai", http.StatusOK,
		&inference.PassthroughUsage{
			Found: true, PromptTokens: 5, CompletionTokens: 9,
			DurationMs: 731, FirstByteMs: 88, UpstreamStatus: http.StatusOK,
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
	if row.DurationMS == nil || *row.DurationMS != 731 {
		t.Errorf("duration_ms = %v, want 731 — the success row never carried latency", ptrInt(row.DurationMS))
	}
	if row.TimeToFirstTokenMS == nil || *row.TimeToFirstTokenMS != 88 {
		t.Errorf("time_to_first_token_ms = %v, want 88", ptrInt(row.TimeToFirstTokenMS))
	}
	if row.UpstreamStatus == nil || int(*row.UpstreamStatus) != http.StatusOK {
		t.Errorf("upstream_status = %v, want 200 — a relayed status must not read as unreachable", row.UpstreamStatus)
	}
	if row.UserAgent == nil || *row.UserAgent != "openrouter-migration-probe/1.0" {
		t.Errorf("user_agent = %v, want the caller's — the request envelope never reached success rows", row.UserAgent)
	}
	if row.ClientName == nil || *row.ClientName != "unknown" {
		t.Errorf("client_name = %v, want unknown", row.ClientName)
	}
}

// TestRecordUsage_SynthesizedFailureLeavesUpstreamStatusNull pins the marker.
// When the forward obtained no status line, core synthesizes a 502 and records
// an empty PassthroughUsage; upstream_status must stay NULL there, because
// that NULL is now the one signal that separates "the upstream said 502" from
// "we never reached the upstream".
func TestRecordUsage_SynthesizedFailureLeavesUpstreamStatusNull(t *testing.T) {
	repo := &capturingTokenRepo{}
	tracking := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"m"}`, false)
	RecordUsage(c, tracking, nil, 42, "m", "openai", http.StatusBadGateway,
		&inference.PassthroughUsage{DurationMs: 412}, UsageIdentity{})

	rows := waitForRows(t, repo, 1)
	row := rows[0]
	if row.UpstreamStatus != nil {
		t.Errorf("upstream_status = %d on a synthesized 502, want NULL", *row.UpstreamStatus)
	}
	if row.Status == nil || int(*row.Status) != http.StatusBadGateway {
		t.Errorf("status = %v, want 502", row.Status)
	}
	if row.DurationMS == nil || *row.DurationMS != 412 {
		t.Errorf("duration_ms = %v, want 412 — failures kept their latency and must keep it", ptrInt(row.DurationMS))
	}
}

// waitForRows polls the capturing repo: the failure-only path submits its row
// through the tracking service's asynchronous Submit, so the write is not
// observable synchronously.
func waitForRows(t *testing.T, repo *capturingTokenRepo, n int) []tokenusage.TokenUsage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows := repo.snapshot()
		if len(rows) >= n {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d token_usage row(s), got %d", n, len(rows))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ptrInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
