package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These regression tests deliberately exercise the original handlers without
// starting a server or contacting a provider. Keep legacy usage and wire shapes.
func TestLegacyModels(t *testing.T) {
	w := httptest.NewRecorder()
	handleModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var body struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || body.Object != "list" || len(body.Data) < 2 {
		t.Fatalf("invalid model list: status=%d body=%s", w.Code, w.Body)
	}
	if body.Data[0].ID != modelOK || body.Data[1].ID != modelFail || body.Data[0].OwnedBy != "usagestub" {
		t.Fatalf("legacy models changed: %+v", body.Data)
	}
}

func TestLegacyChatJSON(t *testing.T) {
	for _, model := range []string{modelOK, "dummy-alias"} {
		t.Run(model, func(t *testing.T) {
			w := httptest.NewRecorder()
			handleChat(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`"}`)))
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || body["model"] != model || body["object"] != "chat.completion" {
				t.Fatalf("invalid completion: status=%d body=%s", w.Code, w.Body)
			}
			if !strings.HasPrefix(body["id"].(string), "chatcmpl-stub-") {
				t.Fatalf("invalid completion id: %v", body["id"])
			}
			assertLegacyUsage(t, body["usage"])
			choices := body["choices"].([]any)
			choice := choices[0].(map[string]any)
			message := choice["message"].(map[string]any)
			if len(choices) != 1 || choice["finish_reason"] != "stop" || message["role"] != "assistant" || message["content"] != "OK" {
				t.Fatalf("legacy content changed: %v", choices)
			}
		})
	}
}

func TestLegacyChatSSE(t *testing.T) {
	w := httptest.NewRecorder()
	handleChat(w, httptest.NewRequest(http.MethodPost, "/chat/completions", strings.NewReader(`{"model":"usagestub-mini","stream":true}`)))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("invalid stream headers: %d %v", w.Code, w.Header())
	}
	frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	if len(frames) != 5 || frames[4] != "data: [DONE]" {
		t.Fatalf("legacy stream framing changed: %s", w.Body)
	}
	var chunks []map[string]any
	for _, frame := range frames[:4] {
		if !strings.HasPrefix(frame, "data: ") || strings.Contains(frame, "event:") {
			t.Fatalf("legacy chat SSE names changed: %q", frame)
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &chunk); err != nil {
			t.Fatal(err)
		}
		if chunk["object"] != "chat.completion.chunk" || chunk["model"] != modelOK {
			t.Fatalf("invalid chunk: %v", chunk)
		}
		chunks = append(chunks, chunk)
	}
	for i, expected := range []map[string]any{{"role": "assistant"}, {"content": "OK"}, {}} {
		choice := chunks[i]["choices"].([]any)[0].(map[string]any)
		delta := choice["delta"].(map[string]any)
		if len(delta) != len(expected) {
			t.Fatalf("delta %d changed: %v", i, delta)
		}
		for key, value := range expected {
			if delta[key] != value {
				t.Fatalf("delta %d changed: %v", i, delta)
			}
		}
		if i < 2 && choice["finish_reason"] != nil || i == 2 && choice["finish_reason"] != "stop" {
			t.Fatalf("finish reason %d changed: %v", i, choice)
		}
	}
	if len(chunks[3]["choices"].([]any)) != 0 {
		t.Fatal("usage chunk must have empty choices")
	}
	assertLegacyUsage(t, chunks[3]["usage"])
}

func TestLegacyChatErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{"bad_json", `{`, http.StatusBadRequest},
		{"upstream_error", `{"model":"usagestub-error"}`, http.StatusInternalServerError},
		{"error_substring", `{"model":"dummy-error-alias","stream":true}`, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handleChat(w, httptest.NewRequest(http.MethodPost, "/chat/completions", strings.NewReader(tc.body)))
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || body["error"] == nil || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("invalid error response: status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func assertLegacyUsage(t *testing.T, value any) {
	t.Helper()
	usage, ok := value.(map[string]any)
	if !ok || usage["prompt_tokens"] != float64(13) || usage["completion_tokens"] != float64(7) || usage["total_tokens"] != float64(20) {
		t.Fatalf("legacy usage changed: %v", value)
	}
	details, ok := usage["prompt_tokens_details"].(map[string]any)
	if !ok || details["cached_tokens"] != float64(3) {
		t.Fatalf("legacy cache usage changed: %v", value)
	}
}
