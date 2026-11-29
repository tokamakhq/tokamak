package main

import (
	"encoding/json"
	"net/http"
)

func (s *stub) chat(w http.ResponseWriter, r *http.Request) {
	var req generationRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Preserve the original malformed-JSON Chat error body.
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	if !s.prepare(w, r, req, false) {
		return
	}
	usage := chatUsage(s.usageFor(req.Model))
	id := s.id("chatcmpl-stub-")
	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "object": "chat.completion", "created": syntheticCreated, "model": req.Model,
			"choices": []map[string]any{{
				"index": 0, "message": map[string]any{"role": "assistant", "content": "OK"}, "finish_reason": "stop",
			}}, "usage": usage,
		})
		return
	}
	stream := s.stream(w, r, req.Model)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": syntheticCreated, "model": req.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	if !stream.emit("", chunk(map[string]any{"role": "assistant"}, nil)) ||
		!stream.emit("", chunk(map[string]any{"content": "OK"}, nil)) ||
		!stream.terminal("", chunk(map[string]any{}, "stop")) {
		return
	}
	// Legacy Chat final usage is unconditional, regardless of stream_options.
	if stream.terminal("", map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": syntheticCreated, "model": req.Model,
		"choices": []map[string]any{}, "usage": usage,
	}) {
		stream.done()
	}
}
