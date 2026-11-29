package main

import "net/http"

func (s *stub) messages(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRequest(w, r, true)
	if !ok || !s.prepare(w, r, req, true) {
		return
	}
	c := s.usageFor(req.Model)
	id := s.id("msg_stub_")
	w.Header().Set("Request-Id", "req_stub_"+id)
	message := func(output int, completed bool) map[string]any {
		content := []map[string]any{}
		var stopReason any
		if completed {
			content = append(content, map[string]any{"type": "text", "text": "OK"})
			stopReason = "end_turn"
		}
		return map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content": content, "stop_reason": stopReason, "stop_sequence": nil,
			"usage": messagesUsage(c, output),
		}
	}
	if !req.Stream {
		writeJSON(w, http.StatusOK, message(c.OutputTokens, true))
		return
	}
	stream := s.stream(w, r, req.Model)
	for _, event := range []struct {
		name string
		data map[string]any
	}{
		{"message_start", map[string]any{"type": "message_start", "message": message(0, false)}},
		{"content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "OK"}}},
		{"content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}},
	} {
		if !stream.emit(event.name, event.data) {
			return
		}
	}
	if stream.terminal("message_delta", map[string]any{
		"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": c.OutputTokens},
	}) {
		stream.terminal("message_stop", map[string]any{"type": "message_stop"})
	}
}

func (s *stub) responses(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRequest(w, r, false)
	if !ok || !s.prepare(w, r, req, false) {
		return
	}
	id := s.id("resp_stub_")
	itemID := "msg_" + id
	part := map[string]any{"type": "output_text", "text": "OK", "annotations": []any{}, "logprobs": []any{}}
	item := map[string]any{"id": itemID, "type": "message", "status": "completed", "role": "assistant", "content": []map[string]any{part}}
	response := map[string]any{
		"id": id, "object": "response", "created_at": syntheticCreated, "status": "completed", "model": req.Model,
		"output": []map[string]any{item}, "usage": responsesUsage(s.usageFor(req.Model)), "error": nil, "incomplete_details": nil,
	}
	if !req.Stream {
		writeJSON(w, http.StatusOK, response)
		return
	}
	stream := s.stream(w, r, req.Model)
	started := map[string]any{
		"id": id, "object": "response", "created_at": syntheticCreated, "status": "in_progress", "model": req.Model,
		"output": []any{}, "usage": nil, "error": nil, "incomplete_details": nil,
	}
	for _, event := range []struct {
		name string
		data map[string]any
	}{
		{"response.created", map[string]any{"type": "response.created", "response": started}},
		{"response.in_progress", map[string]any{"type": "response.in_progress", "response": started}},
		{"response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": itemID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}}},
		{"response.content_part.added", map[string]any{"type": "response.content_part.added", "item_id": itemID, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}}}},
		{"response.output_text.delta", map[string]any{"type": "response.output_text.delta", "item_id": itemID, "output_index": 0, "content_index": 0, "delta": "OK", "logprobs": []any{}}},
		{"response.output_text.done", map[string]any{"type": "response.output_text.done", "item_id": itemID, "output_index": 0, "content_index": 0, "text": "OK", "logprobs": []any{}}},
		{"response.content_part.done", map[string]any{"type": "response.content_part.done", "item_id": itemID, "output_index": 0, "content_index": 0, "part": part}},
		{"response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item}},
	} {
		if !stream.emit(event.name, event.data) {
			return
		}
	}
	stream.terminal("response.completed", map[string]any{"type": "response.completed", "response": response})
}
