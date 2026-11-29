// Command byokstub is a deterministic fake of the Anthropic and OpenAI APIs
// for bring-your-own-key runs (compose.byok-dev.yml): core's
// TOKAMAK_BYOK_ENDPOINT_OVERRIDES points both kinds at it, so an organization
// can add "its own" key, route real requests through it and watch the key
// fail, without a real provider account.
//
// Keys:
//   - sk-ant-test-good…, sk-proj-test-good…  succeed with fixed usage
//   - sk-ant-test-revoked…, sk-proj-test-revoked…  answer 401
//   - sk-…-test-ratelimited…  answer 429;  sk-…-test-5xx…  answer 500
//
// A model id starting "retired-" answers 404 in the provider's shape, as a
// retired model does.
//
// Responses created with store (the default) can be retrieved and deleted at
// /responses/{id} by the same key only.
//
// Models: claude-fable-5 answers 403 for every organization key (the "your
// plan does not include this model" case); a key containing "-platform" — the
// one a local platform provider is pointed here with — may use it, so Tokamak
// can serve the model the organization's key cannot. POST /_stub/revoke {"key": "..."} makes a good
// key answer 401 from then on, and POST /_stub/reset forgets every revocation.
//
// Usage: go run ./cmd/byokstub -addr :9877
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

var anthropicModels = []string{
	"claude-opus-5-5", "claude-opus-5", "claude-sonnet-5", "claude-haiku-4-5-20251001",
	"claude-fable-5-1", "claude-fable-5", "claude-opus-4-8",
}

var openaiModels = []string{"gpt-6-sol", "gpt-6-astra", "gpt-6-luna", "gpt-5.6-terra"}

var (
	mu      sync.Mutex
	revoked = map[string]bool{}
)

func main() {
	addr := flag.String("addr", ":9877", "listen address")
	flag.Parse()
	mux := http.NewServeMux()
	for _, prefix := range []string{"", "/v1"} {
		mux.HandleFunc(prefix+"/models", handleModels)
		mux.HandleFunc(prefix+"/models/", handleModel)
		mux.HandleFunc(prefix+"/messages", handleMessages)
		mux.HandleFunc(prefix+"/messages/count_tokens", handleCountTokens)
		mux.HandleFunc(prefix+"/chat/completions", handleChat)
		mux.HandleFunc(prefix+"/responses", handleResponses)
		mux.HandleFunc(prefix+"/responses/", handleStoredResponse)
	}
	mux.HandleFunc("/_stub/revoke", handleRevoke)
	mux.HandleFunc("/_stub/reset", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		revoked = map[string]bool{}
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	log.Printf("byokstub listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

// keyOf reads the caller's key in either provider's shape and says which API
// it is speaking.
// probeLatency is the fixed delay of the model list, the call a key test makes.
const probeLatency = 140 * time.Millisecond

func keyOf(r *http.Request) (key string, anthropic bool) {
	if k := r.Header.Get("X-Api-Key"); k != "" {
		return k, true
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), false
}

// authorize answers the key's failure, or returns false when the key may
// proceed.
func authorize(w http.ResponseWriter, r *http.Request) (anthropic bool, failed bool) {
	key, anthropic := keyOf(r)
	mu.Lock()
	isRevoked := revoked[key]
	mu.Unlock()
	switch {
	case key == "":
		fail(w, anthropic, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "missing API key")
	case isRevoked || strings.Contains(key, "-test-revoked"):
		fail(w, anthropic, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid x-api-key")
	case strings.Contains(key, "-test-ratelimited"):
		w.Header().Set("Retry-After", "5")
		fail(w, anthropic, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "rate limited")
	case strings.Contains(key, "-test-5xx"):
		fail(w, anthropic, http.StatusInternalServerError, "api_error", "server_error", "upstream is down")
	case strings.Contains(key, "-test-good"):
		if strings.Contains(key, "-test-slow") {
			time.Sleep(2 * time.Second)
		}
		if anthropic {
			w.Header().Set("Anthropic-Organization-Id", "org-stub-acme-anthropic")
		} else {
			w.Header().Set("Openai-Organization", "org-stub-acme-openai")
		}
		return anthropic, false
	default:
		fail(w, anthropic, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "unknown key")
	}
	return anthropic, true
}

func fail(w http.ResponseWriter, anthropic bool, status int, typ, code, msg string) {
	if anthropic {
		writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}})
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": code}})
}

func handleRevoke(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	mu.Lock()
	revoked[body.Key] = true
	mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"revoked": body.Key != ""})
}

func handleModels(w http.ResponseWriter, r *http.Request) {
	time.Sleep(probeLatency) // a key test that reads "0 ms" looks broken in a screenshot
	anthropic, failed := authorize(w, r)
	if failed {
		return
	}
	ids := openaiModels
	if anthropic {
		ids = anthropicModels
	}
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]any{"id": id, "object": "model", "type": "model", "display_name": id})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func handleModel(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	for _, m := range openaiModels {
		if m == id {
			writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "model"})
			return
		}
	}
	fail(w, false, http.StatusNotFound, "invalid_request_error", "model_not_found", "The model does not exist or you do not have access to it.")
}

type genRequest struct {
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
	Store  *bool  `json:"store"`
}

// stored holds the Responses objects created with store (the default), per
// key: like OpenAI, a stored response is visible only to the account that
// made it.
var stored = map[string]map[string]any{} // "key|id" → response

func decode(w http.ResponseWriter, r *http.Request, anthropic bool) (genRequest, bool) {
	var req genRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, anthropic, http.StatusBadRequest, "invalid_request_error", "invalid_request", "bad json")
		return req, false
	}
	if strings.HasPrefix(req.Model, "retired-") {
		// A model the account no longer has: each provider's own 404 shape.
		if anthropic {
			writeJSON(w, http.StatusNotFound, map[string]any{"type": "error", "error": map[string]any{"type": "not_found_error", "message": "model: " + req.Model}})
		} else {
			fail(w, false, http.StatusNotFound, "invalid_request_error", "model_not_found", "The model `"+req.Model+"` does not exist or you do not have access to it.")
		}
		return req, false
	}
	if key, _ := keyOf(r); req.Model == "claude-fable-5" && !strings.Contains(key, "-platform") {
		fail(w, anthropic, http.StatusForbidden, "permission_error", "model_not_permitted",
			"Your organization does not have access to claude-fable-5.")
		return req, false
	}
	return req, true
}

func handleCountTokens(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	if _, ok := decode(w, r, true); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": 12})
}

func handleMessages(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	req, ok := decode(w, r, true)
	if !ok {
		return
	}
	text := "Hello from your own Anthropic key (byokstub)."
	id := fmt.Sprintf("msg_stub_%d", time.Now().UnixNano())
	w.Header().Set("Request-Id", "req_stub_"+id[9:])
	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content":     []map[string]any{{"type": "text", "text": text}},
			"stop_reason": "end_turn",
			"usage": map[string]any{"input_tokens": 1200, "output_tokens": 300,
				"cache_read_input_tokens": 800, "cache_creation_input_tokens": 0},
		})
		return
	}
	sse(w, false, func(event func(name string, v map[string]any)) {
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model, "content": []any{},
			"usage": map[string]any{"input_tokens": 1200, "output_tokens": 1, "cache_read_input_tokens": 800, "cache_creation_input_tokens": 0}}})
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}})
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"},
			"usage": map[string]any{"output_tokens": 300}})
		event("message_stop", map[string]any{"type": "message_stop"})
	})
}

func handleChat(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	req, ok := decode(w, r, false)
	if !ok {
		return
	}
	id := fmt.Sprintf("chatcmpl-stub-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	usage := map[string]any{"prompt_tokens": 1000, "completion_tokens": 250, "total_tokens": 1250,
		"prompt_tokens_details": map[string]any{"cached_tokens": 0}}
	text := "Hello from your own OpenAI key (byokstub)."
	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "chat.completion", "created": created, "model": req.Model,
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
			"usage":   usage})
		return
	}
	sse(w, true, func(event func(string, map[string]any)) {
		chunk := func(delta map[string]any, finish any) map[string]any {
			return map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}}
		}
		event("", chunk(map[string]any{"role": "assistant", "content": text}, nil))
		event("", chunk(map[string]any{}, "stop"))
		event("", map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []map[string]any{}, "usage": usage})
	})
}

func handleResponses(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	req, ok := decode(w, r, false)
	if !ok {
		return
	}
	id := fmt.Sprintf("resp_stub_%d", time.Now().UnixNano())
	text := "Hello from your own OpenAI key (byokstub)."
	resp := map[string]any{"id": id, "object": "response", "status": "completed", "model": req.Model,
		"output": []map[string]any{{"type": "message", "role": "assistant",
			"content": []map[string]any{{"type": "output_text", "text": text}}}},
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 250, "total_tokens": 1250,
			"input_tokens_details": map[string]any{"cached_tokens": 0}}}
	if req.Store == nil || *req.Store {
		key, _ := keyOf(r)
		mu.Lock()
		stored[key+"|"+id] = resp
		mu.Unlock()
	}
	if !req.Stream {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	sse(w, false, func(event func(string, map[string]any)) {
		event("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "model": req.Model}})
		event("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "delta": text})
		event("response.completed", map[string]any{"type": "response.completed", "response": resp})
	})
}

// handleStoredResponse is GET and DELETE /responses/{id}: the stored object,
// for the key that created it only.
func handleStoredResponse(w http.ResponseWriter, r *http.Request) {
	_, failed := authorize(w, r)
	if failed {
		return
	}
	key, _ := keyOf(r)
	id := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/responses/"):], "/responses/")
	mu.Lock()
	resp, ok := stored[key+"|"+id]
	if ok && r.Method == http.MethodDelete {
		delete(stored, key+"|"+id)
	}
	mu.Unlock()
	if !ok {
		fail(w, false, http.StatusNotFound, "invalid_request_error", "not_found", "No response found with id '"+id+"'.")
		return
	}
	if r.Method == http.MethodDelete {
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "response.deleted", "deleted": true})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// sse writes one event stream. Only the Chat Completions dialect terminates
// with "data: [DONE]"; Anthropic and Responses streams end on their own event.
func sse(w http.ResponseWriter, done bool, body func(event func(name string, v map[string]any))) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	body(func(name string, v map[string]any) {
		b, _ := json.Marshal(v)
		if name != "" {
			fmt.Fprintf(w, "event: %s\n", name)
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	})
	if done {
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
