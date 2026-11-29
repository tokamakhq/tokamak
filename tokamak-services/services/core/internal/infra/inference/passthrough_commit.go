package inference

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/config"
)

// defaultStreamEarlyCommit is used when no configuration snapshot is
// available (a nil config in tests) or a provider was built without the
// resolver.
const defaultStreamEarlyCommit = 30 * time.Second

// runtimeStreamEarlyCommit resolves STREAM_EARLY_COMMIT_AFTER from the live
// snapshot on every forward, like the other stream settings. Zero is off.
func runtimeStreamEarlyCommit() time.Duration {
	if cfg := config.Runtime(); cfg != nil {
		return config.ClampStreamSetting(cfg.StreamEarlyCommitAfter, config.MinStreamEarlyCommitAfter, config.MaxStreamEarlyCommitAfter)
	}
	return defaultStreamEarlyCommit
}

func (ip *InferenceProvider) earlyCommitNow() time.Duration {
	if ip == nil || ip.earlyCommit == nil {
		return defaultStreamEarlyCommit
	}
	return ip.earlyCommit()
}

// streamDialect is the API a streaming request arrived on. It decides the
// shape of the error event an early-committed stream ends with.
type streamDialect string

const (
	dialectChat      streamDialect = "chat"
	dialectMessages  streamDialect = "messages"
	dialectResponses streamDialect = "responses"
)

// streamDialectOf names the dialect a forward path belongs to, or "" for a
// path early commit does not handle (the raw passthrough route, count_tokens).
func streamDialectOf(path string) streamDialect {
	p := strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(p, "/chat/completions"):
		return dialectChat
	case strings.HasSuffix(p, "/messages"):
		return dialectMessages
	case strings.HasSuffix(p, "/responses"):
		return dialectResponses
	}
	return ""
}

// CommittedStreamError is a forward that failed after the stream had already
// been started for the client (see earlyCommit): no upstream status was ever
// obtained, exactly like any other forward error, but the response is already
// out — a 200 and an error event in the request's own dialect — so the caller
// must record the failure and write nothing more.
type CommittedStreamError struct {
	Cause error
}

func (e *CommittedStreamError) Error() string {
	return fmt.Sprintf("passthrough forward failed after the stream started: %v", e.Cause)
}

func (e *CommittedStreamError) Unwrap() error { return e.Cause }

// earlyCommit starts a streaming response before the upstream has answered.
//
// Some upstreams send no response headers until their first token, and a
// reasoning model can think for minutes first. Until then core has nothing to
// write, so the proxies in front of Tokamak see a silent connection and cut it
// (Cloudflare after 100s): streams whose first byte took longer than 100s were
// cut, across Anthropic, OpenAI and Google models, and were billed anyway.
//
// So for a streaming request on one of the three dialects, core waits `after`
// for the upstream's headers. An upstream that answers inside it — nearly every
// one, including every fast 429, 401 and 400 — is relayed exactly as before,
// real status and headers included. Past it, core commits the stream itself:
// a 200 `text/event-stream` with Tokamak's own headers, then keep-alive
// comments while it keeps waiting. When the upstream does answer, a streamed
// success is relayed as usual; anything else ends the stream with one error
// event in the dialect's own mid-stream error shape, and the usage row still
// records the upstream's real status.
type earlyCommit struct {
	w        http.ResponseWriter
	after    time.Duration
	start    time.Time
	dialect  streamDialect
	interval time.Duration
	// header is Tokamak's own response headers (the ticket's execution id).
	header http.Header
	// data is the writer the upstream's bytes go through once relayed; it is
	// what stamps the first-byte time, which a keep-alive must not.
	data io.Writer
	// model is the model the upstream was asked for; a synthesized
	// response.failed carries it, like a real one.
	model string

	done      bool
	keepAlive *sseKeepAlive
}

// do sends one attempt. Before the stream is committed it waits at most until
// `after` has passed since the first dispatch, then commits and keeps waiting.
func (c *earlyCommit) do(client *http.Client, r *http.Request) (*http.Response, error) {
	if c == nil || c.done {
		return client.Do(r)
	}
	type result struct {
		resp *http.Response
		err  error
	}
	answered := make(chan result, 1)
	go func() {
		resp, err := client.Do(r) //nolint:bodyclose // the body is handed to the caller through the channel, which closes it
		answered <- result{resp, err}
	}()
	wait := time.NewTimer(max(c.after-time.Since(c.start), 0))
	defer wait.Stop()
	select {
	case res := <-answered:
		return res.resp, res.err
	case <-wait.C:
		c.commit()
		res := <-answered
		return res.resp, res.err
	}
}

func (c *earlyCommit) committed() bool { return c != nil && c.done }

// commit writes the stream's status line and headers and starts the
// keep-alives. The first comment goes out at once: the headers alone may sit
// in a proxy's buffer, a body byte does not.
func (c *earlyCommit) commit() {
	h := c.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	for name, values := range c.header {
		h.Del(name)
		for _, v := range values {
			h.Add(name, v)
		}
	}
	c.w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(c.w, sseKeepAliveComment)
	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()
	}
	c.keepAlive = newSSEKeepAlive(c.w, c.data, c.interval)
	c.done = true
	log.Info().Str("dialect", string(c.dialect)).Dur("waited", time.Since(c.start)).
		Msg("[passthrough] upstream slow to answer; stream started early")
}

// failedResponse is the Response object a synthesized response.failed
// carries: the fields a real one always has (id, object, created_at, model,
// status, output), so strict stream decoders read it as a classified failure.
// No upstream response exists, so the id is Tokamak's own.
func (c *earlyCommit) failedResponse() map[string]any {
	var id [12]byte
	_, _ = rand.Read(id[:])
	return map[string]any{
		"id":         "resp_tokamak_" + hex.EncodeToString(id[:]),
		"object":     "response",
		"created_at": c.start.Unix(),
		"model":      c.model,
		"status":     "failed",
		"output":     []any{},
	}
}

// stop ends the keep-alives; safe to call when nothing was committed.
func (c *earlyCommit) stop() {
	if c != nil && c.keepAlive != nil {
		c.keepAlive.Stop()
	}
}

// fail ends a committed stream with an error event. upstreamBody is the
// provider's own error body when it sent one; message is what the caller sees
// when that body carries no usable error. Nothing names an internal address:
// transport errors embed the provider URL, so callers pass a generic message.
func (c *earlyCommit) fail(status int, upstreamBody []byte, message string) {
	c.stop()
	_, _ = c.w.Write(streamErrorEvent(c.dialect, status, upstreamBody, message, c.failedResponse()))
	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()
	}
}

// streamErrorEvent renders one error in the dialect's own mid-stream error
// shape — the shape the provider itself would send, which the OpenAI and
// Anthropic SDKs, Claude Code and Codex already handle:
//
//   - Chat Completions: `data: {"error":{...}}` (the OpenAI SDKs raise on it);
//   - Messages: `event: error` with `{"type":"error","error":{...}}`;
//   - Responses: `event: response.failed` with `response.error.code`, which
//     Codex classifies by code (rate_limit_exceeded, unknown_error, ...).
//
// A provider error body already in that shape is passed on as it is.
//
// response is the Response object a Responses failure is built on (see
// earlyCommit.failedResponse); nil gives the bare object, status and error.
func streamErrorEvent(d streamDialect, status int, upstreamBody []byte, message string, response map[string]any) []byte {
	upstreamMsg, upstreamType, upstreamCode := parseUpstreamError(upstreamBody)
	if upstreamMsg != "" {
		message = upstreamMsg
	}
	var b bytes.Buffer
	switch d {
	case dialectMessages:
		if isAnthropicError(upstreamBody) {
			writeEvent(&b, "error", compactJSON(upstreamBody))
			break
		}
		typ := upstreamType
		if typ == "" {
			typ = anthropicErrorType(status)
		}
		writeEvent(&b, "error", mustJSON(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": typ, "message": message},
		}))
	case dialectResponses:
		code := upstreamCode
		if code == "" {
			code = responsesErrorCode(status)
		}
		failed := map[string]any{"object": "response", "status": "failed"}
		for k, v := range response {
			failed[k] = v
		}
		failed["error"] = map[string]any{"code": code, "message": message}
		writeEvent(&b, "response.failed", mustJSON(map[string]any{"type": "response.failed", "response": failed}))
	default:
		if isOpenAIError(upstreamBody) {
			writeEvent(&b, "", compactJSON(upstreamBody))
			break
		}
		typ := upstreamType
		if typ == "" {
			typ = openAIErrorType(status)
		}
		errObj := map[string]any{"message": message, "type": typ}
		if upstreamCode != "" {
			errObj["code"] = upstreamCode
		}
		writeEvent(&b, "", mustJSON(map[string]any{"error": errObj}))
	}
	return b.Bytes()
}

func writeEvent(b *bytes.Buffer, event string, data []byte) {
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
}

// parseUpstreamError reads message, type and code from the error bodies the
// providers send: OpenAI `{"error":{"message","type","code"}}` and Anthropic
// `{"type":"error","error":{"type","message"}}`.
func parseUpstreamError(body []byte) (message, typ, code string) {
	var v struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &v) != nil || len(v.Error) == 0 {
		return "", "", ""
	}
	var e struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if json.Unmarshal(v.Error, &e) != nil {
		var s string
		if json.Unmarshal(v.Error, &s) == nil {
			return s, "", ""
		}
		return "", "", ""
	}
	if s, ok := e.Code.(string); ok {
		code = s
	}
	return e.Message, e.Type, code
}

func isAnthropicError(body []byte) bool {
	var v struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	return json.Unmarshal(body, &v) == nil && v.Type == "error" && len(v.Error) > 0 && v.Error[0] == '{'
}

func isOpenAIError(body []byte) bool {
	var v map[string]json.RawMessage
	if json.Unmarshal(body, &v) != nil {
		return false
	}
	e, ok := v["error"]
	return ok && len(v) == 1 && len(e) > 0 && e[0] == '{'
}

func compactJSON(body []byte) []byte {
	var b bytes.Buffer
	if json.Compact(&b, body) != nil {
		return mustJSON(string(body))
	}
	return b.Bytes()
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == 529:
		return "overloaded_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

func openAIErrorType(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	default:
		return "server_error"
	}
}

func responsesErrorCode(status int) string {
	if status == http.StatusTooManyRequests {
		return "rate_limit_exceeded"
	}
	return "unknown_error"
}

// errEarlyCommitNotStreamed marks an upstream success that was not an event
// stream, which a committed stream cannot carry.
var errEarlyCommitNotStreamed = errors.New("the provider answered a started stream with a non-streaming response")

// cappedBuffer keeps the first limit bytes written to it and accepts, but
// drops, the rest: the metered copy must still drain the whole body.
type cappedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.limit - c.buf.Len()
	if len(p) > room {
		c.truncated = true
	}
	if room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte   { return c.buf.Bytes() }
func (c *cappedBuffer) Truncated() bool { return c.truncated }

// maxSynthesizedBody bounds a non-streaming answer held to be re-sent as a
// stream. Past it the answer is not held whole, so it is not re-sent (and not
// charged).
const maxSynthesizedBody = 32 << 20

// deliver ends a committed stream with events built from a whole answer. They
// go through the data writer, so the first-byte time is when the answer
// reached the client.
func (c *earlyCommit) deliver(events []byte) {
	c.stop()
	_, _ = c.data.Write(events)
}

// synthesizeStream re-renders a complete, non-streaming answer as the stream
// the dialect would have sent for it, for a provider that ignored
// `stream: true` on a stream core had already started. It answers false for a
// body it does not recognise as that dialect's answer.
//
//   - Chat Completions: one chat.completion.chunk carrying each choice's whole
//     message as its delta (tool calls numbered), the usage, then [DONE].
//   - Messages: message_start, each content block as start / delta / stop
//     (text_delta, input_json_delta, thinking_delta + signature_delta; other
//     block types whole in their start), message_delta, message_stop.
//   - Responses: response.created; each output item added, its content filled
//     in with the events a live stream carries (content_part.added,
//     output_text / refusal delta and done, content_part.done for a message;
//     function_call_arguments delta and done for a function call), and done;
//     then the terminal event for the response's status.
func synthesizeStream(d streamDialect, body []byte) ([]byte, bool) {
	var b bytes.Buffer
	switch d {
	case dialectChat:
		var c map[string]json.RawMessage
		if json.Unmarshal(body, &c) != nil || jsonString(c["object"]) != "chat.completion" {
			return nil, false
		}
		var choices []map[string]json.RawMessage
		if json.Unmarshal(c["choices"], &choices) != nil {
			return nil, false
		}
		chunkChoices := make([]map[string]any, 0, len(choices))
		for _, ch := range choices {
			var msg map[string]json.RawMessage
			if json.Unmarshal(ch["message"], &msg) != nil {
				return nil, false
			}
			delta := map[string]any{}
			for k, v := range msg {
				delta[k] = v
			}
			if calls, ok := msg["tool_calls"]; ok {
				var list []map[string]json.RawMessage
				if json.Unmarshal(calls, &list) != nil {
					return nil, false
				}
				numbered := make([]map[string]any, 0, len(list))
				for i, call := range list {
					n := map[string]any{"index": i}
					for k, v := range call {
						n[k] = v
					}
					numbered = append(numbered, n)
				}
				delta["tool_calls"] = numbered
			}
			choice := map[string]any{"index": ch["index"], "delta": delta, "finish_reason": ch["finish_reason"]}
			if lp, ok := ch["logprobs"]; ok {
				choice["logprobs"] = lp
			}
			chunkChoices = append(chunkChoices, choice)
		}
		chunk := map[string]any{"object": "chat.completion.chunk", "choices": chunkChoices}
		for _, k := range []string{"id", "created", "model", "system_fingerprint", "service_tier", "usage"} {
			if v, ok := c[k]; ok {
				chunk[k] = v
			}
		}
		writeEvent(&b, "", mustJSON(chunk))
		writeEvent(&b, "", []byte("[DONE]"))
	case dialectMessages:
		var m map[string]json.RawMessage
		if json.Unmarshal(body, &m) != nil || jsonString(m["type"]) != "message" {
			return nil, false
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(m["content"], &blocks) != nil {
			return nil, false
		}
		start := map[string]any{}
		for k, v := range m {
			start[k] = v
		}
		start["content"] = []any{}
		start["stop_reason"] = nil
		start["stop_sequence"] = nil
		writeEvent(&b, "message_start", mustJSON(map[string]any{"type": "message_start", "message": start}))
		for i, block := range blocks {
			opening, deltas := anthropicBlockEvents(block)
			writeEvent(&b, "content_block_start", mustJSON(map[string]any{"type": "content_block_start", "index": i, "content_block": opening}))
			for _, delta := range deltas {
				writeEvent(&b, "content_block_delta", mustJSON(map[string]any{"type": "content_block_delta", "index": i, "delta": delta}))
			}
			writeEvent(&b, "content_block_stop", mustJSON(map[string]any{"type": "content_block_stop", "index": i}))
		}
		messageDelta := map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": m["stop_reason"], "stop_sequence": m["stop_sequence"]},
		}
		if u, ok := m["usage"]; ok {
			messageDelta["usage"] = u
		}
		writeEvent(&b, "message_delta", mustJSON(messageDelta))
		writeEvent(&b, "message_stop", []byte(`{"type":"message_stop"}`))
	case dialectResponses:
		var r map[string]json.RawMessage
		if json.Unmarshal(body, &r) != nil || jsonString(r["object"]) != "response" {
			return nil, false
		}
		var items []json.RawMessage
		if json.Unmarshal(r["output"], &items) != nil {
			return nil, false
		}
		created := map[string]any{}
		for k, v := range r {
			created[k] = v
		}
		created["status"] = "in_progress"
		created["output"] = []any{}
		writeEvent(&b, "response.created", mustJSON(map[string]any{"type": "response.created", "response": created}))
		for i, item := range items {
			writeResponsesItem(&b, i, item)
		}
		terminal := "response.completed"
		switch jsonString(r["status"]) {
		case "incomplete":
			terminal = "response.incomplete"
		case "failed":
			terminal = "response.failed"
		}
		writeEvent(&b, terminal, mustJSON(map[string]any{"type": terminal, "response": json.RawMessage(body)}))
	default:
		return nil, false
	}
	return b.Bytes(), true
}

// writeResponsesItem writes one output item the way a live Responses stream
// does: added with its content still empty, the content filled in by delta
// events — which is what SDK stream helpers and UIs render text from — then
// done with the item whole.
func writeResponsesItem(b *bytes.Buffer, index int, raw json.RawMessage) {
	var item map[string]json.RawMessage
	if json.Unmarshal(raw, &item) != nil {
		writeEvent(b, "response.output_item.added", mustJSON(map[string]any{"type": "response.output_item.added", "output_index": index, "item": raw}))
		writeEvent(b, "response.output_item.done", mustJSON(map[string]any{"type": "response.output_item.done", "output_index": index, "item": raw}))
		return
	}
	itemID := item["id"]
	opening := map[string]any{}
	for k, v := range item {
		opening[k] = v
	}
	var fill []func()
	switch jsonString(item["type"]) {
	case "message":
		var parts []map[string]json.RawMessage
		if json.Unmarshal(item["content"], &parts) == nil {
			opening["content"] = []any{}
			for j, part := range parts {
				fill = append(fill, func() { writeResponsesPart(b, itemID, index, j, part) })
			}
		}
	case "function_call":
		opening["arguments"] = ""
		fill = append(fill, func() {
			writeEvent(b, "response.function_call_arguments.delta", mustJSON(map[string]any{
				"type": "response.function_call_arguments.delta", "item_id": itemID, "output_index": index, "delta": item["arguments"],
			}))
			writeEvent(b, "response.function_call_arguments.done", mustJSON(map[string]any{
				"type": "response.function_call_arguments.done", "item_id": itemID, "output_index": index, "arguments": item["arguments"],
			}))
		})
	}
	writeEvent(b, "response.output_item.added", mustJSON(map[string]any{"type": "response.output_item.added", "output_index": index, "item": opening}))
	for _, f := range fill {
		f()
	}
	writeEvent(b, "response.output_item.done", mustJSON(map[string]any{"type": "response.output_item.done", "output_index": index, "item": raw}))
}

// writeResponsesPart fills in one content part of a message item.
func writeResponsesPart(b *bytes.Buffer, itemID json.RawMessage, index, contentIndex int, part map[string]json.RawMessage) {
	at := func(typ string) map[string]any {
		return map[string]any{"type": typ, "item_id": itemID, "output_index": index, "content_index": contentIndex}
	}
	with := func(m map[string]any, k string, v any) map[string]any {
		m[k] = v
		return m
	}
	var empty map[string]any
	var deltas []map[string]any
	switch jsonString(part["type"]) {
	case "output_text":
		empty = map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
		deltas = []map[string]any{
			with(at("response.output_text.delta"), "delta", part["text"]),
			with(at("response.output_text.done"), "text", part["text"]),
		}
	case "refusal":
		empty = map[string]any{"type": "refusal", "refusal": ""}
		deltas = []map[string]any{
			with(at("response.refusal.delta"), "delta", part["refusal"]),
			with(at("response.refusal.done"), "refusal", part["refusal"]),
		}
	default:
		empty = map[string]any{}
		for k, v := range part {
			empty[k] = v
		}
	}
	writeEvent(b, "response.content_part.added", mustJSON(with(at("response.content_part.added"), "part", empty)))
	for _, d := range deltas {
		typ, _ := d["type"].(string)
		writeEvent(b, typ, mustJSON(d))
	}
	writeEvent(b, "response.content_part.done", mustJSON(with(at("response.content_part.done"), "part", part)))
}

// anthropicBlockEvents splits one content block into the block a
// content_block_start carries and the deltas that fill it in.
func anthropicBlockEvents(block map[string]json.RawMessage) (map[string]any, []map[string]any) {
	switch jsonString(block["type"]) {
	case "text":
		return map[string]any{"type": "text", "text": ""},
			[]map[string]any{{"type": "text_delta", "text": block["text"]}}
	case "tool_use":
		input := block["input"]
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		return map[string]any{"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}},
			[]map[string]any{{"type": "input_json_delta", "partial_json": string(compactJSON(input))}}
	case "thinking":
		deltas := []map[string]any{{"type": "thinking_delta", "thinking": block["thinking"]}}
		if sig, ok := block["signature"]; ok {
			deltas = append(deltas, map[string]any{"type": "signature_delta", "signature": sig})
		}
		return map[string]any{"type": "thinking", "thinking": ""}, deltas
	}
	whole := map[string]any{}
	for k, v := range block {
		whole[k] = v
	}
	return whole, nil
}

func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
