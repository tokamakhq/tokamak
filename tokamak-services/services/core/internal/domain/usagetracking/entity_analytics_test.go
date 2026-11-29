package usagetracking

import (
	"net/http"
	"strings"
	"testing"
)

func TestBuildTokenUsageMapsAnalyticsDimensions(t *testing.T) {
	keyID := "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"
	duration := 1234
	ttft := 210
	status := http.StatusOK
	upstream := http.StatusTooManyRequests

	event := UsageEvent{
		UserID:             7,
		Model:              "anthropic/claude-sonnet-4-5",
		Provider:           "anthropic",
		APIKeyID:           &keyID,
		DurationMS:         &duration,
		TimeToFirstTokenMS: &ttft,
		Status:             &status,
		UpstreamStatus:     &upstream,
		ErrorClass:         ErrorClassUpstreamRateLimited,
		FinishReason:       "stop",
		RecordTokenUsage:   true,
	}

	row := buildTokenUsage(event.normalize())

	if row.APIKeyID == nil || *row.APIKeyID != keyID {
		t.Fatalf("api_key_id not mapped: %v", row.APIKeyID)
	}
	if row.DurationMS == nil || *row.DurationMS != duration {
		t.Fatalf("duration_ms not mapped: %v", row.DurationMS)
	}
	if row.TimeToFirstTokenMS == nil || *row.TimeToFirstTokenMS != ttft {
		t.Fatalf("time_to_first_token_ms not mapped: %v", row.TimeToFirstTokenMS)
	}
	if row.Status == nil || *row.Status != int16(status) {
		t.Fatalf("status not mapped: %v", row.Status)
	}
	if row.UpstreamStatus == nil || *row.UpstreamStatus != int16(upstream) {
		t.Fatalf("upstream_status not mapped: %v", row.UpstreamStatus)
	}
	if row.ErrorClass == nil || *row.ErrorClass != ErrorClassUpstreamRateLimited {
		t.Fatalf("error_class not mapped: %v", row.ErrorClass)
	}
	if row.FinishReason == nil || *row.FinishReason != "stop" {
		t.Fatalf("finish_reason not mapped: %v", row.FinishReason)
	}
}

func TestBuildTokenUsageLeavesUnsetDimensionsNil(t *testing.T) {
	row := buildTokenUsage(UsageEvent{UserID: 7, Model: "m", Provider: "p", RecordTokenUsage: true}.normalize())
	if row.APIKeyID != nil || row.DurationMS != nil || row.TimeToFirstTokenMS != nil ||
		row.Status != nil || row.UpstreamStatus != nil || row.ErrorClass != nil || row.FinishReason != nil {
		t.Fatal("expected every analytics dimension to stay nil when uncaptured")
	}
}

func TestNormalizeTruncatesClassAndFinishReasonToColumnWidth(t *testing.T) {
	e := UsageEvent{
		ErrorClass:   strings.Repeat("x", 100),
		FinishReason: strings.Repeat("y", 100),
	}.normalize()
	if len(e.ErrorClass) != 64 {
		t.Fatalf("error_class not clamped to 64: %d", len(e.ErrorClass))
	}
	if len(e.FinishReason) != 32 {
		t.Fatalf("finish_reason not clamped to 32: %d", len(e.FinishReason))
	}
}

func TestNormalizeSkipsCostEstimateForZeroTokenEvents(t *testing.T) {
	e := UsageEvent{
		Model:            "model-nobody-priced",
		Provider:         "unknown",
		ErrorClass:       ErrorClassUpstreamError,
		RecordTokenUsage: true,
	}.normalize()
	if !e.CostUSD.IsZero() {
		t.Fatalf("failure event must cost zero, got %s", e.CostUSD)
	}
}

func TestClassifyStatus(t *testing.T) {
	cases := map[int]string{
		200: "",
		302: "",
		400: ErrorClassRequestRejected,
		404: ErrorClassRequestRejected,
		408: ErrorClassTimeout,
		429: ErrorClassUpstreamRateLimited,
		499: ErrorClassClientCancelled,
		500: ErrorClassUpstreamError,
		502: ErrorClassUpstreamError,
		504: ErrorClassTimeout,
	}
	for status, want := range cases {
		if got := ClassifyStatus(status); got != want {
			t.Fatalf("ClassifyStatus(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestNormalizeLowercasesModelIdentifiers(t *testing.T) {
	e := UsageEvent{
		Model:         " GPT-4O ",
		RoutingTarget: "OpenAI/GPT-4o-Mini",
		Provider:      "OpenAI",
	}.normalize()
	if e.Model != "gpt-4o" {
		t.Fatalf("model not lowercased: %q", e.Model)
	}
	if e.RoutingTarget != "openai/gpt-4o-mini" {
		t.Fatalf("routing target not lowercased: %q", e.RoutingTarget)
	}
	// Provider is a display name, not a filter key — casing is preserved.
	if e.Provider != "OpenAI" {
		t.Fatalf("provider casing must be preserved: %q", e.Provider)
	}
}
