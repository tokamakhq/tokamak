package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type generationRequest struct {
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
	N      int    `json:"n"`
}

func decodeRequest(w http.ResponseWriter, r *http.Request, messages bool) (generationRequest, bool) {
	var req generationRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, messages, "bad json")
		return req, false
	}
	return req, true
}

func writeError(w http.ResponseWriter, status int, messages bool, message string) {
	typ := "server_error"
	if status < 500 {
		typ = "invalid_request_error"
	}
	if status == http.StatusTooManyRequests {
		typ = "rate_limit_error"
		w.Header().Set("Retry-After", "1")
	}
	if messages {
		if status >= 500 {
			typ = "api_error"
		}
		writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": message}})
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"type": typ, "message": message}})
}

func (s *stub) prepare(w http.ResponseWriter, r *http.Request, req generationRequest, messages bool) bool {
	if r.Context().Err() != nil {
		return false
	}
	// Preserve the original Chat alias/substring failure behavior in all dialects.
	if strings.Contains(req.Model, "error") {
		writeError(w, s.config.ErrorStatus, messages, "usagestub: deliberate upstream failure")
		return false
	}
	if !req.Stream && modelCase(req.Model) == modelTerminate {
		writeError(w, http.StatusBadRequest, messages, "usagestub-terminate requires stream: true")
		return false
	}
	return s.waitBefore(r, req.Model, req.Stream)
}

func (s *stub) id(prefix string) string {
	return fmt.Sprintf("%s%d", prefix, s.nextID.Add(1))
}

const syntheticCreated = 1791936000

type streamWriter struct {
	w     http.ResponseWriter
	r     *http.Request
	c     config
	model string
	count int
}

func (s *stub) stream(w http.ResponseWriter, r *http.Request, model string) *streamWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	return &streamWriter{w: w, r: r, c: s.config, model: model}
}

func (s *streamWriter) ready() bool {
	if s.r.Context().Err() != nil {
		return false
	}
	if modelCase(s.model) == modelTerminate && s.count >= s.c.TerminateAfter {
		return false
	}
	if s.count == 0 && !pause(s.r.Context(), s.c.FirstDelay) {
		return false
	}
	if s.count == 1 && modelCase(s.model) == modelIdle && !pause(s.r.Context(), s.c.Idle) {
		return false
	}
	return true
}

func (s *streamWriter) emit(name string, value map[string]any) bool {
	if !s.ready() {
		return false
	}
	if strings.HasPrefix(name, "response.") {
		value["sequence_number"] = s.count
	}
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	frame := "data: " + string(data) + "\n\n"
	if name != "" {
		frame = "event: " + name + "\n" + frame
	}
	if _, err := fmt.Fprint(s.w, frame); err != nil {
		return false
	}
	s.count++
	return s.flush()
}

func (s *streamWriter) terminal(name string, value map[string]any) bool {
	if modelCase(s.model) == modelTerminate {
		return false // incomplete streams never manufacture final usage/stop evidence
	}
	return s.emit(name, value)
}

func (s *streamWriter) done() {
	if s.r.Context().Err() != nil || modelCase(s.model) == modelTerminate {
		return
	}
	if _, err := fmt.Fprint(s.w, "data: [DONE]\n\n"); err == nil {
		s.flush()
	}
}

func (s *streamWriter) flush() bool {
	if s.r.Context().Err() != nil {
		return false
	}
	if _, ok := s.w.(http.Flusher); !ok {
		return true
	}
	return http.NewResponseController(s.w).Flush() == nil
}

func chatUsage(c config) map[string]any {
	return map[string]any{
		"prompt_tokens": c.InputTokens, "completion_tokens": c.OutputTokens,
		"total_tokens":          c.InputTokens + c.OutputTokens,
		"prompt_tokens_details": map[string]any{"cached_tokens": c.CachedTokens},
	}
}

func messagesUsage(c config, output int) map[string]any {
	return map[string]any{
		"input_tokens": c.InputTokens, "output_tokens": output,
		"cache_read_input_tokens": c.CachedTokens, "cache_creation_input_tokens": c.CacheCreate,
		"cache_creation": map[string]any{"ephemeral_5m_input_tokens": c.CacheCreate - c.CacheCreate1h, "ephemeral_1h_input_tokens": c.CacheCreate1h},
	}
}

func responsesUsage(c config) map[string]any {
	return map[string]any{
		"input_tokens": c.InputTokens, "output_tokens": c.OutputTokens,
		"total_tokens":          c.InputTokens + c.OutputTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": c.CachedTokens},
		"output_tokens_details": map[string]any{"reasoning_tokens": c.ReasoningTokens},
	}
}
