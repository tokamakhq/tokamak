package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fastStub() *stub {
	c := defaultConfig()
	c.FirstDelay, c.Delay, c.Idle = 0, 0, 0
	return newStub(c)
}

func stubRequest(t *testing.T, s *stub, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handler().ServeHTTP(w, r)
	return w
}

func jsonBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func equalWireUsage(t *testing.T, actual any, expected map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	var normalized any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, normalized) {
		t.Fatalf("wrong native usage: got=%v want=%v", actual, normalized)
	}
}

type nativeFrame struct {
	name string
	data map[string]any
}

func nativeFrames(t *testing.T, w *httptest.ResponseRecorder) []nativeFrame {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("wrong native stream: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal("Messages/Responses must not use Chat [DONE]")
	}
	var frames []nativeFrame
	for _, frame := range strings.Split(strings.TrimSpace(w.Body.String()), "\n\n") {
		lines := strings.Split(frame, "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("wrong native SSE framing: %q", frame)
		}
		name := strings.TrimPrefix(lines[0], "event: ")
		var data map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &data); err != nil {
			t.Fatal(err)
		}
		if data["type"] != name {
			t.Fatalf("event and type disagree: %s %v", name, data)
		}
		frames = append(frames, nativeFrame{name, data})
	}
	return frames
}

func TestNativeMessagesJSONAndSSEUsage(t *testing.T) {
	s := fastStub()
	for _, prefix := range []string{"", "/v1"} {
		w := stubRequest(t, s, prefix+"/messages", `{"model":"usagestub-mini"}`)
		body := jsonBody(t, w)
		if w.Code != 200 || body["type"] != "message" || body["stop_reason"] != "end_turn" {
			t.Fatalf("invalid Messages completion: %s", w.Body)
		}
		equalWireUsage(t, body["usage"], messagesUsage(s.config, 7))
		w = stubRequest(t, s, prefix+"/messages", `{"model":"usagestub-mini","stream":true}`)
		frames := nativeFrames(t, w)
		var names []string
		for _, frame := range frames {
			names = append(names, frame.name)
		}
		if !reflect.DeepEqual(names, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}) {
			t.Fatalf("wrong Messages event sequence: %v", names)
		}
		start := frames[0].data["message"].(map[string]any)
		equalWireUsage(t, start["usage"], messagesUsage(s.config, 0))
		equalWireUsage(t, frames[4].data["usage"], map[string]any{"output_tokens": 7})
	}
}

func TestNativeResponsesJSONAndSSEUsage(t *testing.T) {
	s := fastStub()
	for _, prefix := range []string{"", "/v1"} {
		w := stubRequest(t, s, prefix+"/responses", `{"model":"usagestub-mini"}`)
		body := jsonBody(t, w)
		if w.Code != 200 || body["object"] != "response" || body["status"] != "completed" {
			t.Fatalf("invalid Responses completion: %s", w.Body)
		}
		equalWireUsage(t, body["usage"], responsesUsage(s.config))
		w = stubRequest(t, s, prefix+"/responses", `{"model":"usagestub-mini","stream":true}`)
		frames := nativeFrames(t, w)
		if len(frames) != 9 || frames[0].name != "response.created" || frames[4].name != "response.output_text.delta" || frames[8].name != "response.completed" {
			t.Fatalf("wrong Responses event sequence: %+v", frames)
		}
		for i, frame := range frames {
			if frame.data["sequence_number"] != float64(i) {
				t.Fatalf("wrong native sequence number: %v", frame.data)
			}
		}
		if frames[0].data["response"].(map[string]any)["usage"] != nil {
			t.Fatal("in-progress usage must remain null, not fabricated zero")
		}
		equalWireUsage(t, frames[8].data["response"].(map[string]any)["usage"], responsesUsage(s.config))
	}
}

func TestNativeExplicitZeroNotMissingUsage(t *testing.T) {
	s := fastStub()
	zero := s.usageFor(modelZero)
	for _, tc := range []struct {
		path     string
		expected map[string]any
	}{
		{"/chat/completions", chatUsage(zero)},
		{"/messages", messagesUsage(zero, 0)},
		{"/responses", responsesUsage(zero)},
	} {
		w := stubRequest(t, s, tc.path, `{"model":"usagestub-zero"}`)
		equalWireUsage(t, jsonBody(t, w)["usage"], tc.expected)
	}
	w := stubRequest(t, s, "/responses", `{"model":"usagestub-zero","stream":true}`)
	frames := nativeFrames(t, w)
	equalWireUsage(t, frames[len(frames)-1].data["response"].(map[string]any)["usage"], responsesUsage(zero))
	w = stubRequest(t, s, "/messages", `{"model":"usagestub-zero","stream":true}`)
	frames = nativeFrames(t, w)
	equalWireUsage(t, frames[0].data["message"].(map[string]any)["usage"], messagesUsage(zero, 0))
	equalWireUsage(t, frames[len(frames)-2].data["usage"], map[string]any{"output_tokens": 0})
}

func TestNativeImagesJSONAndMultipart(t *testing.T) {
	s := fastStub()
	for _, path := range []string{"/images/generations", "/v1/images/generations", "/images/edits", "/v1/images/edits"} {
		w := stubRequest(t, s, path, `{"model":"usagestub-mini","n":2}`)
		body := jsonBody(t, w)
		data := body["data"].([]any)
		if len(data) != 2 || data[0].(map[string]any)["b64_json"] != syntheticPNG {
			t.Fatalf("wrong synthetic image count/data: %v", body)
		}
		equalWireUsage(t, body["usage"], map[string]any{"input_tokens": 13, "output_tokens": 7, "total_tokens": 20,
			"input_tokens_details": map[string]any{"text_tokens": 13, "image_tokens": 0}})
	}
	var input bytes.Buffer
	form := multipart.NewWriter(&input)
	if err := form.WriteField("model", modelOK); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("n", "2"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("image", "dummy.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "dummy image bytes"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &input)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	if w.Code != 200 || len(jsonBody(t, w)["data"].([]any)) != 2 {
		t.Fatalf("invalid multipart synthetic Images response: %s", w.Body)
	}
	for _, body := range []string{`{"model":"usagestub-mini","n":11}`, `{"model":"usagestub-mini","stream":true}`} {
		if w := stubRequest(t, s, "/images/generations", body); w.Code != 400 {
			t.Fatalf("unsupported Images shape must fail explicitly: %d", w.Code)
		}
	}
}

func TestNativeConfiguredCountsAndErrorDialects(t *testing.T) {
	c := defaultConfig()
	c.InputTokens, c.OutputTokens, c.CachedTokens = 21, 9, 5
	c.CacheCreate, c.CacheCreate1h, c.ReasoningTokens = 4, 2, 3
	c.FirstDelay = 0
	c.ErrorStatus = 429
	s := newStub(c)
	for _, tc := range []struct {
		path     string
		expected map[string]any
	}{
		{"/chat/completions", chatUsage(c)}, {"/messages", messagesUsage(c, 9)}, {"/responses", responsesUsage(c)},
	} {
		w := stubRequest(t, s, tc.path, `{"model":"usagestub-mini"}`)
		equalWireUsage(t, jsonBody(t, w)["usage"], tc.expected)
		w = stubRequest(t, s, tc.path, `{"model":"usagestub-error","stream":true}`)
		body := jsonBody(t, w)
		if w.Code != 429 || w.Header().Get("Retry-After") != "1" || body["error"].(map[string]any)["type"] != "rate_limit_error" {
			t.Fatalf("wrong configured native error: %d %s", w.Code, w.Body)
		}
		if tc.path == "/messages" && body["type"] != "error" {
			t.Fatal("Messages error envelope changed dialect")
		}
	}
}

func TestNativeTerminationHasNoManufacturedFinalUsage(t *testing.T) {
	s := fastStub()
	for _, path := range []string{"/chat/completions", "/messages", "/responses"} {
		w := stubRequest(t, s, path, `{"model":"usagestub-terminate","stream":true}`)
		if strings.Count(w.Body.String(), "data: ") != 1 || strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "response.completed") || strings.Contains(w.Body.String(), "message_stop") {
			t.Fatalf("termination manufactured success: %s", w.Body)
		}
		if w := stubRequest(t, s, path, `{"model":"usagestub-terminate"}`); w.Code != 400 {
			t.Fatal("termination is a streaming-only case")
		}
	}
}

type cancellingWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancellingWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestNativeCancellationStopsDelaysAndIdleStreams(t *testing.T) {
	c := defaultConfig()
	c.FirstDelay = 0
	c.Delay, c.Idle = time.Minute, time.Minute
	s := newStub(c)
	for _, path := range []string{"/chat/completions", "/messages", "/responses"} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"usagestub-delay","stream":true}`)).WithContext(ctx)
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, r)
		if w.Body.Len() != 0 {
			t.Fatal("cancelled delay request wrote a response body")
		}
		ctx, cancel = context.WithCancel(context.Background())
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"usagestub-idle","stream":true}`)).WithContext(ctx)
		idle := &cancellingWriter{httptest.NewRecorder(), cancel}
		s.handler().ServeHTTP(idle, r)
		cancel()
		if strings.Count(idle.Body.String(), "data: ") != 1 {
			t.Fatalf("idle cancellation must stop after first native event: %s", idle.Body)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if pause(ctx, time.Minute) {
		t.Fatal("pause must honor cancellation instead of sleeping")
	}
}

type failedWriter struct{ header http.Header }

func (w *failedWriter) Header() http.Header { return w.header }
func (*failedWriter) WriteHeader(int)       {}
func (*failedWriter) Write([]byte) (int, error) {
	return 0, errors.New("dummy closed client")
}

func TestNativeWriteFailureAndBoundedConfiguration(t *testing.T) {
	s := fastStub()
	r := httptest.NewRequest(http.MethodPost, "/messages", strings.NewReader(`{"model":"usagestub-mini","stream":true}`))
	s.handler().ServeHTTP(&failedWriter{http.Header{}}, r)
	for _, mutate := range []func(*config){
		func(c *config) { c.InputTokens = -1 }, func(c *config) { c.CachedTokens = 14 },
		func(c *config) { c.CacheCreate1h = 3 }, func(c *config) { c.ReasoningTokens = 8 },
		func(c *config) { c.Delay = 2 * time.Minute }, func(c *config) { c.ErrorStatus = 200 },
		func(c *config) { c.TerminateAfter = 0 }, func(c *config) { c.ImageCount = 11 },
	} {
		c := defaultConfig()
		mutate(&c)
		if err := c.validate(); err == nil {
			t.Fatal("invalid synthetic configuration accepted")
		}
	}
	if err := defaultConfig().validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TOKAMAK_API_KEY", "OPENAI_BASE_URL", "STRIPE_SECRET", "PGPASSWORD", "HTTPS_PROXY"} {
		if err := rejectSecretEnvironment([]string{name + "=dummy-value"}); err == nil || strings.Contains(err.Error(), "dummy-value") {
			t.Fatalf("must reject setting names without values: %v", err)
		}
	}
	if err := rejectSecretEnvironment([]string{"PATH=/dummy", "TOKAMAK_API_KEY="}); err != nil {
		t.Fatal(err)
	}
}
