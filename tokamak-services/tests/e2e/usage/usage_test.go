// Package usage_test is the end-to-end suite for the analytics/usage
// pipeline: it fires real inference through the gateway (and one OTLP
// export, which must not become a usage row) with an API key and asserts the
// rows surface — attributed to that key —
// on the usage API v2 (/v1/usage/me/requests, /v1/generation,
// /v1/usage/me/activity, /v1/usage/me/keys, /v1/usage/me/keys/:id).
//
// Requirements (skipped otherwise):
//   - TEST_API_KEY: an sk_* key of the target stack (key attribution is the
//     point of the suite, so a JWT is not a substitute).
//   - TEST_USAGE_MODEL: a model served by a registered provider (default
//     "tokamak-1-preview").
//   - TEST_USAGE_FAIL_MODEL (optional): a model routed to an upstream that
//     always fails (tests/cmd/usagestub serves "usagestub-error") — enables
//     the failure-row test.
//
// Capture is asynchronous (bounded batch writer, USAGE_WRITER_FLUSH_MS
// default 500), so every assertion polls.
package usage_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

const pollTimeout = 30 * time.Second
const pollEvery = 500 * time.Millisecond

// generation mirrors the caller-facing fields this suite asserts on.
type generation struct {
	ID                 int64       `json:"id"`
	RequestID          *string     `json:"request_id"`
	ExecutionID        *string     `json:"execution_id"`
	Model              string      `json:"model"`
	Provider           string      `json:"provider"`
	PromptTokens       int         `json:"prompt_tokens"`
	CompletionTokens   int         `json:"completion_tokens"`
	CacheReadTokens    int         `json:"cache_read_tokens"`
	TotalTokens        int         `json:"total_tokens"`
	Stream             bool        `json:"stream"`
	Source             string      `json:"source"`
	Status             *int        `json:"status"`
	UpstreamStatus     *int        `json:"upstream_status"`
	ErrorClass         *string     `json:"error_class"`
	FinishReason       *string     `json:"finish_reason"`
	DurationMS         *int        `json:"duration_ms"`
	TimeToFirstTokenMS *int        `json:"time_to_first_token_ms"`
	APIKeyID           *string     `json:"api_key_id"`
	EstimatedCostUSD   json.Number `json:"estimated_cost_usd"`
	CreatedAt          time.Time   `json:"created_at"`
}

type generationPage struct {
	Data       []generation `json:"data"`
	NextCursor string       `json:"next_cursor"`
}

type activityPoint struct {
	BucketTime   time.Time `json:"bucket_time"`
	TotalTokens  int64     `json:"total_tokens"`
	RequestCount int64     `json:"request_count"`
}

type keySummary struct {
	APIKeyID     *string   `json:"api_key_id"`
	TotalTokens  int64     `json:"total_tokens"`
	RequestCount int64     `json:"request_count"`
	ErrorCount   int64     `json:"error_count"`
	LastUsedAt   time.Time `json:"last_used_at"`
}

func skipUnlessAPIKey(t *testing.T) {
	t.Helper()
	testclient.SkipIfNoAPI(t)
	if os.Getenv("TEST_API_KEY") == "" || testclient.AccessToken == "" {
		t.Skip("TEST_API_KEY not set (key attribution is what this suite proves)")
	}
}

func usageModel() string {
	if m := os.Getenv("TEST_USAGE_MODEL"); m != "" {
		return m
	}
	return "tokamak-1-preview"
}

// fireChat sends one chat completion and returns the raw response.
func fireChat(t *testing.T, model string, stream bool) (*http.Response, []byte) {
	t.Helper()
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "user", "content": "Reply with the single word OK. (" + testclient.TestRunID + ")"},
		},
		"max_tokens": 16,
		"stream":     stream,
	}
	if stream {
		// Ask for the final usage chunk (OpenAI stream contract); providers
		// that ignore stream_options simply stream without usage.
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	return testclient.Post(t, "/v1/chat/completions", body)
}

// waitForGeneration polls /v1/usage/me/requests with the given query until a
// row matching accept appears, and returns it.
func waitForGeneration(t *testing.T, query string, accept func(generation) bool) generation {
	t.Helper()
	deadline := time.Now().Add(pollTimeout)
	var lastBody []byte
	for time.Now().Before(deadline) {
		resp, body := testclient.Get(t, "/v1/usage/me/requests?"+query)
		lastBody = body
		if resp.StatusCode == http.StatusOK {
			var page generationPage
			testclient.ParseJSONInto(t, body, &page)
			for _, g := range page.Data {
				if accept(g) {
					return g
				}
			}
		}
		time.Sleep(pollEvery)
	}
	t.Fatalf("no matching usage row surfaced within %s for query %q; last page: %s", pollTimeout, query, string(lastBody))
	return generation{}
}

// TestChatCompletionRecordsUsageWithKeyAttribution fires a non-streaming
// chat completion authenticated by API key and proves the row lands with
// tokens, request-grade dimensions, and — the A5 claim — the key id, then
// reads the same row back via /v1/generation.
func TestChatCompletionRecordsUsageWithKeyAttribution(t *testing.T) {
	skipUnlessAPIKey(t)
	start := time.Now().Add(-5 * time.Second)

	resp, body := fireChat(t, usageModel(), false)
	testclient.RequireStatus(t, resp, http.StatusOK, body)

	row := waitForGeneration(t,
		fmt.Sprintf("model=%s&limit=50", strings.ToLower(usageModel())),
		func(g generation) bool {
			return !g.Stream && g.TotalTokens > 0 && g.CreatedAt.After(start)
		})

	if row.APIKeyID == nil || *row.APIKeyID == "" {
		t.Fatalf("api_key_id missing on an API-key-authenticated request (A5 regression): %+v", row)
	}
	if row.Status == nil || *row.Status != http.StatusOK {
		t.Errorf("status = %v, want 200", row.Status)
	}
	if row.DurationMS == nil || *row.DurationMS <= 0 {
		t.Errorf("duration_ms not captured: %v", row.DurationMS)
	}
	if row.FinishReason == nil || *row.FinishReason == "" {
		t.Errorf("finish_reason not captured")
	}
	if row.ExecutionID == nil || *row.ExecutionID == "" {
		t.Fatalf("execution_id missing — /v1/generation lookup impossible: %+v", row)
	}

	// /v1/generation is keyed by the execution id (the id the inference
	// response carries in X-Tokamak-Execution-Id), not the request id.
	genResp, genBody := testclient.Get(t, "/v1/generation?id="+*row.ExecutionID)
	testclient.RequireStatus(t, genResp, http.StatusOK, genBody)
	var envelope struct {
		Data struct {
			ID                     string `json:"id"`
			NativeTokensPrompt     int    `json:"native_tokens_prompt"`
			NativeTokensCompletion int    `json:"native_tokens_completion"`
			NativeTokensTotal      int    `json:"native_tokens_total"`
		} `json:"data"`
	}
	testclient.ParseJSONInto(t, genBody, &envelope)
	if envelope.Data.ID != *row.ExecutionID || envelope.Data.NativeTokensTotal != row.TotalTokens ||
		envelope.Data.NativeTokensPrompt != row.PromptTokens || envelope.Data.NativeTokensCompletion != row.CompletionTokens {
		t.Errorf("/v1/generation disagrees with the listing: %+v vs %+v", envelope.Data, row)
	}
}

// TestStreamingChatRecordsTTFT proves a streamed completion records
// stream=true with a time-to-first-token measurement.
func TestStreamingChatRecordsTTFT(t *testing.T) {
	skipUnlessAPIKey(t)
	start := time.Now().Add(-5 * time.Second)

	resp, body := fireChat(t, usageModel(), true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream request failed: %d %s", resp.StatusCode, string(body))
	}

	row := waitForGeneration(t,
		fmt.Sprintf("model=%s&limit=50", strings.ToLower(usageModel())),
		func(g generation) bool {
			return g.Stream && g.TotalTokens > 0 && g.CreatedAt.After(start)
		})

	if row.APIKeyID == nil {
		t.Fatalf("api_key_id missing on streamed request: %+v", row)
	}
	if row.TimeToFirstTokenMS == nil || *row.TimeToFirstTokenMS <= 0 {
		t.Errorf("time_to_first_token_ms not captured on a streamed request: %v", row.TimeToFirstTokenMS)
	}
	if row.DurationMS == nil || *row.DurationMS < *row.TimeToFirstTokenMS {
		t.Errorf("duration_ms (%v) must cover TTFT (%v)", row.DurationMS, row.TimeToFirstTokenMS)
	}
}

// TestUpstreamFailureRecordsErrorRow proves a failing upstream still writes
// an analytics row carrying the error class (pre-A2, errored requests left
// no row at all). Needs TEST_USAGE_FAIL_MODEL routed to an always-failing
// upstream (tests/cmd/usagestub's "usagestub-error").
func TestUpstreamFailureRecordsErrorRow(t *testing.T) {
	skipUnlessAPIKey(t)
	failModel := os.Getenv("TEST_USAGE_FAIL_MODEL")
	if failModel == "" {
		t.Skip("TEST_USAGE_FAIL_MODEL not set")
	}
	start := time.Now().Add(-5 * time.Second)

	// An upstream failure is forwarded as-is (status and body mirrored), so
	// the caller sees the upstream's 5xx; the analytics row is where the
	// attribution lives — that is the point.
	resp, _ := fireChat(t, failModel, false)
	if resp.StatusCode < 500 {
		t.Fatalf("an always-failing upstream should surface as a 5xx, got %d", resp.StatusCode)
	}

	row := waitForGeneration(t,
		fmt.Sprintf("model=%s&status=error&limit=50", strings.ToLower(failModel)),
		func(g generation) bool {
			return g.ErrorClass != nil && g.CreatedAt.After(start)
		})

	if *row.ErrorClass == "" {
		t.Errorf("empty error_class on failure row: %+v", row)
	}
	if row.APIKeyID == nil {
		t.Errorf("failure rows must attribute the key too: %+v", row)
	}
	if row.TotalTokens != 0 {
		t.Errorf("failure row should carry zero tokens, got %d", row.TotalTokens)
	}
}

// TestActivityKeysAndDetailReflectTraffic fires one completion and walks the
// aggregate surfaces: per-key summaries, the key-filtered hour-granularity
// activity series, and the single-key drilldown.
func TestActivityKeysAndDetailReflectTraffic(t *testing.T) {
	skipUnlessAPIKey(t)
	start := time.Now().Add(-5 * time.Second)

	resp, body := fireChat(t, usageModel(), false)
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	row := waitForGeneration(t,
		fmt.Sprintf("model=%s&limit=50", strings.ToLower(usageModel())),
		func(g generation) bool { return g.TotalTokens > 0 && g.CreatedAt.After(start) })
	if row.APIKeyID == nil {
		t.Fatal("cannot test per-key surfaces without key attribution")
	}
	keyID := *row.APIKeyID

	// Per-key summaries include this key with real traffic.
	deadline := time.Now().Add(pollTimeout)
	var summaries []keySummary
	for time.Now().Before(deadline) {
		sResp, sBody := testclient.Get(t, "/v1/usage/me/keys")
		testclient.RequireStatus(t, sResp, http.StatusOK, sBody)
		testclient.ParseJSONInto(t, sBody, &summaries)
		found := false
		for _, s := range summaries {
			if s.APIKeyID != nil && *s.APIKeyID == keyID && s.RequestCount > 0 {
				found = true
			}
		}
		if found {
			break
		}
		time.Sleep(pollEvery)
	}

	day := time.Now().UTC().Format("2006-01-02")
	yesterday := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02")

	// Hour-granularity activity filtered to this key has today's bucket.
	aResp, aBody := testclient.Get(t,
		fmt.Sprintf("/v1/usage/me/activity?granularity=hour&api_key_id=%s&start_date=%s&end_date=%s", keyID, yesterday, day))
	testclient.RequireStatus(t, aResp, http.StatusOK, aBody)
	var points []activityPoint
	testclient.ParseJSONInto(t, aBody, &points)
	if len(points) == 0 {
		t.Errorf("key-filtered hour activity is empty for key %s", keyID)
	}

	// The single-key drilldown agrees.
	dResp, dBody := testclient.Get(t,
		fmt.Sprintf("/v1/usage/me/keys/%s?start_date=%s&end_date=%s", keyID, yesterday, day))
	testclient.RequireStatus(t, dResp, http.StatusOK, dBody)
	var detail struct {
		Data struct {
			APIKeyID string `json:"api_key_id"`
			Totals   struct {
				RequestCount int64 `json:"request_count"`
			} `json:"totals"`
			Daily          []activityPoint `json:"daily"`
			RecentRequests []generation    `json:"recent_requests"`
		} `json:"data"`
	}
	testclient.ParseJSONInto(t, dBody, &detail)
	if detail.Data.Totals.RequestCount < 1 {
		t.Errorf("key detail totals empty: %s", string(dBody))
	}
	if len(detail.Data.RecentRequests) < 1 {
		t.Errorf("key detail has no recent requests: %s", string(dBody))
	}
}

// TestOTLPIngestAcknowledgesWithoutUsageRow posts a claude_code.api_request
// OTLP log record authenticated by X-API-Key. The OTLP importer feeds the
// client-telemetry store, never token_usage: legacy source=otlp usage events
// are rejected (docs/reference/client-telemetry.md), so the export is
// acknowledged with 200 and must NOT surface as a usage row. Every OTLP
// failure path answers 200 {} by design, so the row check runs against the
// usage API, never the ingest response.
func TestOTLPIngestAcknowledgesWithoutUsageRow(t *testing.T) {
	skipUnlessAPIKey(t)

	// A unique lowercase model name is the correlation handle.
	model := "e2e-otlp-" + strings.ToLower(strings.Trim(testclient.TestRunID, "_"))
	payload := map[string]any{
		"resourceLogs": []map[string]any{{
			"scopeLogs": []map[string]any{{
				"logRecords": []map[string]any{{
					"timeUnixNano": fmt.Sprintf("%d", time.Now().UnixNano()),
					"body":         map[string]any{"stringValue": "claude_code.api_request"},
					"attributes": []map[string]any{
						{"key": "model", "value": map[string]any{"stringValue": model}},
						{"key": "input_tokens", "value": map[string]any{"intValue": "11"}},
						{"key": "output_tokens", "value": map[string]any{"intValue": "7"}},
						{"key": "duration_ms", "value": map[string]any{"intValue": "123"}},
					},
				}},
			}},
		}},
	}

	buf, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost,
		testclient.BaseURL+"/v1/telemetry/users/e2e/v1/logs", bytes.NewReader(buf))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	// X-API-Key is the OTEL_EXPORTER_OTLP_HEADERS canonical channel.
	req.Header.Set("X-API-Key", testclient.AccessToken)
	resp, err := testclient.HTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OTLP ingest answered %d (%s) — should always be 200", resp.StatusCode, string(respBody))
	}

	// Capture is asynchronous; give a (wrongly) written row time to surface.
	time.Sleep(3 * time.Second)
	resp, body := testclient.Get(t, "/v1/usage/me/requests?model="+model+"&limit=10")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var page generationPage
	testclient.ParseJSONInto(t, body, &page)
	if len(page.Data) != 0 {
		t.Fatalf("OTLP ingest must not create usage rows (legacy source=otlp is rejected), got: %s", string(body))
	}
}
