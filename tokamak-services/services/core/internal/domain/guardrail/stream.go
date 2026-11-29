package guardrail

import (
	"bytes"
	"io"
)

// holdback is how many bytes of model text a stream keeps back per channel. A
// deterministic match no longer than this can never be split across what was
// sent and what is held, so it is caught before any of its bytes leave.
const holdback = 256

// OutputPlan is what a forward applies to the answer: restore cloaked
// stand-ins and run the policy's output-stage rules.
type OutputPlan struct {
	compiled *Compiled
	opt      EvalOptions
	restorer *Restorer
	dialect  Dialect
	policy   string
	// failClosed is the organization's fail mode, for answers that cannot be
	// screened at all (see Unfilterable).
	failClosed bool
	onMatches  func([]Match)
}

// Unfilterable is asked when an answer cannot be screened: it is too large to
// hold, or in an encoding core cannot decode. An organization that fails open
// gets it relayed as is (refuse false); one that fails closed gets the
// dialect's 503 guardrail_unavailable instead.
func (p *OutputPlan) Unfilterable() (status int, body []byte, refuse bool) {
	if p == nil || !p.failClosed {
		return 0, nil, false
	}
	status, body = UnavailableBody(p.dialect)
	return status, body, true
}

// Active reports whether the plan changes or screens anything.
func (p *OutputPlan) Active() bool { return p != nil }

func (p *OutputPlan) record(ms []Match) {
	if p.onMatches != nil && len(ms) > 0 {
		p.onMatches(ms)
	}
}

// rewriteText restores stand-ins and applies output masks to complete text.
func (p *OutputPlan) rewriteText(s string) (string, *Match) {
	restored := p.restorer.Apply(s)
	if p.compiled == nil {
		return restored, nil
	}
	d := p.compiled.Evaluate([]Span{{Text: restored, Trust: TrustAssistant, Latest: true}}, p.opt)
	p.record(d.Matches)
	if d.Block != nil {
		return restored, d.Block
	}
	return d.RewrittenText(0), nil
}

// rewriteJSONText applies rewriteText to every string leaf of a JSON text (a
// tool call's arguments); text that is not JSON is treated as plain text.
func (p *OutputPlan) rewriteJSONText(js string) (string, *Match) {
	root, err := parseJSON([]byte(js))
	if err != nil {
		return p.rewriteText(js)
	}
	var edits []tokenEdit
	var block *Match
	var visit func(n *node)
	visit = func(n *node) {
		switch n.kind {
		case 's':
			out, b := p.rewriteText(n.str)
			if b != nil && block == nil {
				block = b
			}
			if out != n.str {
				edits = append(edits, tokenEdit{start: n.start, end: n.end, value: out})
			}
		case 'o':
			for _, v := range n.vals {
				visit(v)
			}
		case 'a':
			for _, v := range n.items {
				visit(v)
			}
		}
	}
	visit(root)
	if block != nil {
		return js, block
	}
	return string(applyTokenEdits([]byte(js), edits)), nil
}

// Body filters a complete non-streaming answer. It returns the status and body
// to send; a block becomes the dialect's refusal.
func (p *OutputPlan) Body(status int, body []byte) (int, []byte) {
	if status < 200 || status > 299 {
		return status, body
	}
	root, err := parseJSON(body)
	if err != nil {
		return status, body
	}
	spans := extractResponse(root)
	if len(spans) == 0 {
		return status, body
	}
	for i := range spans {
		spans[i].Text = p.restorer.Apply(spans[i].Text)
	}
	var d *Decision
	if p.compiled != nil {
		d = p.compiled.Evaluate(spans, p.opt)
		p.record(d.Matches)
		if d.Block != nil {
			return RefusalBody(p.dialect, p.policy, d.Block, StageOutput)
		}
	}
	var edits []tokenEdit
	for i, sp := range spans {
		out := sp.Text
		if d != nil {
			out = d.RewrittenText(i)
		}
		if out != sp.node.str {
			edits = append(edits, tokenEdit{start: sp.node.start, end: sp.node.end, value: out})
		}
	}
	return status, applyTokenEdits(body, edits)
}

// Stream wraps the client writer of an event-stream answer.
func (p *OutputPlan) Stream(dst io.Writer) io.WriteCloser {
	return &streamFilter{plan: p, dst: dst, text: map[string]*textChan{}, tools: map[string]*toolChan{}}
}

type textChan struct {
	pending string
	meta    []byte // responses: the raw item_id/output_index/content_index fields
}

type toolChan struct {
	start []byte // held content_block_start event (messages)
	json  string
	meta  []byte
}

type streamFilter struct {
	plan    *OutputPlan
	dst     io.Writer
	buf     []byte
	text    map[string]*textChan
	order   []string
	tools   map[string]*toolChan
	blocked bool
	err     error
	// chat: the latest chunk's id/created/model, for synthesized chunks
	chatHead []byte
	respID   []byte
}

func (f *streamFilter) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	if f.blocked {
		return len(p), nil // the rest of the upstream answer is metered, not sent
	}
	f.buf = append(f.buf, p...)
	for !f.blocked {
		end, sep := eventEnd(f.buf)
		if end < 0 {
			break
		}
		ev := f.buf[:end+sep]
		f.handle(ev, f.buf[:end])
		f.buf = f.buf[end+sep:]
	}
	if f.blocked {
		f.buf = nil
	}
	return len(p), f.err
}

// Close flushes anything still held (a stream that ended without its stop
// events). An unterminated tail (an upstream that ended without the last
// blank line) is screened as one final event, in order, not relayed raw.
func (f *streamFilter) Close() error {
	if f.blocked || f.err != nil {
		return f.err
	}
	if tail := bytes.TrimRight(f.buf, "\r\n"); len(bytes.TrimSpace(tail)) > 0 {
		f.buf = nil
		f.handle(append(append([]byte(nil), tail...), '\n', '\n'), tail)
		if f.blocked || f.err != nil {
			return f.err
		}
	}
	f.buf = nil
	for _, k := range f.order {
		ch := f.text[k]
		if ch == nil || ch.pending == "" {
			continue
		}
		out, blk := f.push(ch, "", true)
		if blk != nil {
			f.block()
			return f.err
		}
		f.emitTextDelta(k, ch, out)
	}
	return f.err
}

func eventEnd(b []byte) (int, int) {
	i := bytes.Index(b, []byte("\n\n"))
	j := bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case i < 0 && j < 0:
		return -1, 0
	case j >= 0 && (i < 0 || j < i):
		return j, 4
	default:
		return i, 2
	}
}

func (f *streamFilter) write(b []byte) {
	if f.err != nil {
		return
	}
	_, f.err = f.dst.Write(b)
}

func (f *streamFilter) writeEvent(name string, data []byte) {
	var b bytes.Buffer
	if name != "" {
		b.WriteString("event: ")
		b.WriteString(name)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	f.write(b.Bytes())
}

// parseEvent splits an SSE event into its name and single data payload.
func parseEvent(ev []byte) (name string, data []byte, ok bool) {
	lines := bytes.Split(bytes.ReplaceAll(ev, []byte("\r\n"), []byte("\n")), []byte("\n"))
	count := 0
	for _, ln := range lines {
		switch {
		case bytes.HasPrefix(ln, []byte("event:")):
			name = string(bytes.TrimSpace(ln[6:]))
		case bytes.HasPrefix(ln, []byte("data:")):
			data = bytes.TrimPrefix(ln[5:], []byte(" "))
			count++
		}
	}
	return name, data, count == 1
}

func (f *streamFilter) handle(full, ev []byte) {
	name, data, ok := parseEvent(ev)
	if !ok {
		f.write(full)
		return
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		f.flushAll()
		if !f.blocked {
			f.write(full)
		}
		return
	}
	root, err := parseJSON(data)
	if err != nil || root.kind != 'o' {
		f.write(full)
		return
	}
	switch f.plan.dialect {
	case DialectMessages:
		f.messages(full, name, data, root)
	case DialectResponses:
		f.responses(full, name, data, root)
	default:
		f.chat(full, data, root)
	}
}

func raw(data []byte, n *node) []byte {
	if n == nil {
		return nil
	}
	return data[n.start:n.end]
}

// push appends model text to a channel and returns what may be sent now.
func (f *streamFilter) push(ch *textChan, s string, final bool) (string, *Match) {
	ch.pending += s
	if !final && len(ch.pending) <= holdback {
		return "", nil
	}
	text := f.plan.restorer.Apply(ch.pending)
	cut := len(text)
	if !final {
		cut = clampUTF8(text, len(text)-holdback)
	}
	var d *Decision
	if f.plan.compiled != nil {
		d = f.plan.compiled.Evaluate([]Span{{Text: text, Trust: TrustAssistant, Latest: true}}, f.plan.opt)
		for _, m := range d.Matches {
			if (m.Action == ActionMask || m.Action == ActionBlock) && m.Start < cut && m.End > cut {
				cut = m.Start
			}
		}
	}
	var kept []*Match
	var recorded []Match
	if d != nil {
		for i := range d.Matches {
			m := &d.Matches[i]
			if m.End > cut {
				continue
			}
			recorded = append(recorded, *m)
			if m.Action == ActionBlock {
				f.plan.record(recorded)
				return "", m
			}
			if m.Action == ActionMask {
				kept = append(kept, m)
			}
		}
	}
	f.plan.record(recorded)
	out := applyReplacements(text[:cut], resolveOverlaps(kept))
	ch.pending = text[cut:]
	return out, nil
}

func (f *streamFilter) channel(key string, meta []byte) *textChan {
	ch := f.text[key]
	if ch == nil {
		ch = &textChan{meta: append([]byte(nil), meta...)}
		f.text[key] = ch
		f.order = append(f.order, key)
	}
	return ch
}

func (f *streamFilter) flushAll() {
	for _, k := range f.order {
		ch := f.text[k]
		if ch == nil || ch.pending == "" {
			continue
		}
		out, blk := f.push(ch, "", true)
		if blk != nil {
			f.block()
			return
		}
		f.emitTextDelta(k, ch, out)
	}
}

// emitTextDelta writes a synthesized delta carrying out on channel k.
func (f *streamFilter) emitTextDelta(k string, ch *textChan, out string) {
	if out == "" {
		return
	}
	switch f.plan.dialect {
	case DialectMessages:
		f.writeEvent("content_block_delta", []byte(`{"type":"content_block_delta","index":`+k+
			`,"delta":{"type":"text_delta","text":`+string(encodeJSONString(out))+`}}`))
	case DialectResponses:
		f.writeEvent("response.output_text.delta", []byte(`{"type":"response.output_text.delta",`+string(ch.meta)+
			`,"delta":`+string(encodeJSONString(out))+`}`))
	default:
		f.writeEvent("", f.chatChunk(`{"index":`+k[1:]+`,"delta":{"content":`+string(encodeJSONString(out))+`},"finish_reason":null}`))
	}
}

// ── block: end the stream the way the dialect already defines ──────────────

func (f *streamFilter) block() {
	if f.blocked {
		return
	}
	switch f.plan.dialect {
	case DialectMessages:
		for _, k := range f.order {
			if f.text[k] != nil {
				f.writeEvent("content_block_stop", []byte(`{"type":"content_block_stop","index":`+k+`}`))
			}
		}
		f.writeEvent("message_delta", []byte(`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":0}}`))
		f.writeEvent("message_stop", []byte(`{"type":"message_stop"}`))
	case DialectResponses:
		id := []byte(`null`)
		if f.respID != nil {
			id = f.respID
		}
		f.writeEvent("response.incomplete", []byte(`{"type":"response.incomplete","response":{"id":`+string(id)+
			`,"object":"response","status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`))
	default:
		f.writeEvent("", f.chatChunk(`{"index":0,"delta":{},"finish_reason":"content_filter"}`))
		f.write([]byte("data: [DONE]\n\n"))
	}
	f.blocked = true
}

// ── Anthropic Messages ─────────────────────────────────────────────────────

func (f *streamFilter) messages(full []byte, name string, data []byte, root *node) {
	idx := string(raw(data, root.get("index")))
	switch root.strOf("type") {
	case "content_block_start":
		cb := root.get("content_block")
		switch cb.strOf("type") {
		case "tool_use", "server_tool_use":
			f.tools[idx] = &toolChan{start: append([]byte(nil), full...)}
			return
		case "text":
			f.channel(idx, nil)
		}
	case "content_block_delta":
		delta := root.get("delta")
		switch delta.strOf("type") {
		case "text_delta":
			ch := f.channel(idx, nil)
			tn := delta.get("text")
			if tn == nil || tn.kind != 's' {
				break
			}
			out, blk := f.push(ch, tn.str, false)
			if blk != nil {
				f.block()
				return
			}
			if out == "" {
				return
			}
			f.writeEvent(name, applyTokenEdits(data, []tokenEdit{{start: tn.start, end: tn.end, value: out}}))
			return
		case "input_json_delta":
			if tc := f.tools[idx]; tc != nil {
				tc.json += delta.strOf("partial_json")
				return
			}
		}
	case "content_block_stop":
		if tc := f.tools[idx]; tc != nil {
			delete(f.tools, idx)
			out, blk := f.plan.rewriteJSONText(tc.json)
			if blk != nil {
				f.block()
				return
			}
			f.write(tc.start)
			f.writeEvent("content_block_delta", []byte(`{"type":"content_block_delta","index":`+idx+
				`,"delta":{"type":"input_json_delta","partial_json":`+string(encodeJSONString(out))+`}}`))
			f.write(full)
			return
		}
		if ch := f.text[idx]; ch != nil {
			out, blk := f.push(ch, "", true)
			if blk != nil {
				f.block()
				return
			}
			f.emitTextDelta(idx, ch, out)
			delete(f.text, idx)
		}
	}
	f.write(full)
}

// ── OpenAI Chat Completions ────────────────────────────────────────────────

func (f *streamFilter) chatChunk(choice string) []byte {
	head := f.chatHead
	if head == nil {
		head = []byte(`"object":"chat.completion.chunk"`)
	}
	return []byte(`{` + string(head) + `,"choices":[` + choice + `]}`)
}

func (f *streamFilter) chat(full, data []byte, root *node) {
	var head []string
	for _, k := range []string{"id", "object", "created", "model"} {
		if v := root.get(k); v != nil {
			head = append(head, `"`+k+`":`+string(raw(data, v)))
		}
	}
	if len(head) > 0 {
		f.chatHead = []byte(join(head, ","))
	}
	choices := root.get("choices")
	if choices == nil || choices.kind != 'a' || len(choices.items) == 0 {
		f.write(full)
		return
	}
	var edits []tokenEdit
	var pre [][]byte
	for _, ch := range choices.items {
		idx := string(raw(data, ch.get("index")))
		if idx == "" {
			idx = "0"
		}
		key := "c" + idx
		delta := ch.get("delta")
		fr := ch.get("finish_reason")
		finishing := fr != nil && fr.kind == 's'
		if delta != nil {
			if cn := delta.get("content"); cn != nil && cn.kind == 's' {
				out, blk := f.push(f.channel(key, nil), cn.str, finishing)
				if blk != nil {
					f.block()
					return
				}
				edits = append(edits, tokenEdit{start: cn.start, end: cn.end, value: out})
			} else if finishing {
				if tc := f.text[key]; tc != nil && tc.pending != "" {
					out, blk := f.push(tc, "", true)
					if blk != nil {
						f.block()
						return
					}
					pre = append(pre, f.chatChunk(`{"index":`+idx+`,"delta":{"content":`+string(encodeJSONString(out))+`},"finish_reason":null}`))
				}
			}
			if tcs := delta.get("tool_calls"); tcs != nil && tcs.kind == 'a' {
				for _, tcall := range tcs.items {
					k := string(raw(data, tcall.get("index")))
					tkey := key + "." + k
					tc := f.tools[tkey]
					if tc == nil {
						tc = &toolChan{meta: []byte(k)}
						f.tools[tkey] = tc
					}
					if fn := tcall.get("function"); fn != nil {
						if an := fn.get("arguments"); an != nil && an.kind == 's' {
							tc.json += an.str
							edits = append(edits, tokenEdit{start: an.start, end: an.end, value: ""})
						}
					}
				}
			}
		}
		if finishing {
			var calls []string
			for tkey, tc := range f.tools {
				if len(tkey) <= len(key) || tkey[:len(key)+1] != key+"." {
					continue
				}
				out, blk := f.plan.rewriteJSONText(tc.json)
				if blk != nil {
					f.block()
					return
				}
				calls = append(calls, `{"index":`+string(tc.meta)+`,"function":{"arguments":`+string(encodeJSONString(out))+`}}`)
				delete(f.tools, tkey)
			}
			if len(calls) > 0 {
				pre = append(pre, f.chatChunk(`{"index":`+idx+`,"delta":{"tool_calls":[`+join(calls, ",")+`]},"finish_reason":null}`))
			}
		}
	}
	for _, p := range pre {
		f.writeEvent("", p)
	}
	if len(edits) == 0 {
		f.write(full)
		return
	}
	f.writeEvent("", applyTokenEdits(data, edits))
}

// ── OpenAI Responses ───────────────────────────────────────────────────────

func (f *streamFilter) responses(full []byte, name string, data []byte, root *node) {
	t := root.strOf("type")
	switch t {
	case "response.created", "response.in_progress":
		if r := root.get("response"); r != nil {
			if id := r.get("id"); id != nil {
				f.respID = append([]byte(nil), raw(data, id)...)
			}
		}
	case "response.output_text.delta":
		dn := root.get("delta")
		if dn == nil || dn.kind != 's' {
			break
		}
		key := root.strOf("item_id") + "/" + string(raw(data, root.get("content_index")))
		meta := `"item_id":` + string(raw(data, root.get("item_id"))) + `,"output_index":` +
			string(raw(data, root.get("output_index"))) + `,"content_index":` + string(raw(data, root.get("content_index")))
		ch := f.channel(key, []byte(meta))
		out, blk := f.push(ch, dn.str, false)
		if blk != nil {
			f.block()
			return
		}
		if out == "" {
			return
		}
		f.writeEvent(name, applyTokenEdits(data, []tokenEdit{{start: dn.start, end: dn.end, value: out}}))
		return
	case "response.output_text.done":
		key := root.strOf("item_id") + "/" + string(raw(data, root.get("content_index")))
		if ch := f.text[key]; ch != nil {
			out, blk := f.push(ch, "", true)
			if blk != nil {
				f.block()
				return
			}
			f.emitTextDelta(key, ch, out)
			delete(f.text, key)
		}
		f.rewriteLeaves(name, data, root, full)
		return
	case "response.function_call_arguments.delta":
		id := root.strOf("item_id")
		tc := f.tools[id]
		if tc == nil {
			tc = &toolChan{}
			f.tools[id] = tc
		}
		tc.json += root.strOf("delta")
		return
	case "response.function_call_arguments.done":
		id := root.strOf("item_id")
		delete(f.tools, id)
		an := root.get("arguments")
		if an == nil || an.kind != 's' {
			break
		}
		out, blk := f.plan.rewriteJSONText(an.str)
		if blk != nil {
			f.block()
			return
		}
		f.writeEvent("response.function_call_arguments.delta", []byte(`{"type":"response.function_call_arguments.delta","item_id":`+
			string(raw(data, root.get("item_id")))+`,"output_index":`+string(raw(data, root.get("output_index")))+
			`,"delta":`+string(encodeJSONString(out))+`}`))
		f.writeEvent(name, applyTokenEdits(data, []tokenEdit{{start: an.start, end: an.end, value: out}}))
		return
	case "response.content_part.done", "response.output_item.done", "response.completed", "response.incomplete":
		f.rewriteLeaves(name, data, root, full)
		return
	}
	f.write(full)
}

// rewriteLeaves rewrites every text leaf of a summary event (done/completed),
// which repeats the full text the deltas already carried.
func (f *streamFilter) rewriteLeaves(name string, data []byte, root *node, full []byte) {
	var edits []tokenEdit
	blocked := false
	var visit func(n *node, key string)
	visit = func(n *node, key string) {
		switch n.kind {
		case 's':
			if blocked || (key != "text" && key != "arguments" && key != "delta") {
				return
			}
			var out string
			var b *Match
			if key == "arguments" {
				out, b = f.plan.rewriteJSONText(n.str)
			} else {
				out, b = f.plan.rewriteText(n.str)
			}
			if b != nil {
				// Text that only appears in a summary event (no deltas came
				// first) can still match a block rule: end the stream rather
				// than send the restored original.
				blocked = true
				return
			}
			if out != n.str {
				edits = append(edits, tokenEdit{start: n.start, end: n.end, value: out})
			}
		case 'o':
			if skipTypes[n.strOf("type")] {
				return
			}
			for i, k := range n.keys {
				visit(n.vals[i], k)
			}
		case 'a':
			for _, it := range n.items {
				visit(it, key)
			}
		}
	}
	visit(root, "")
	if blocked {
		f.block()
		return
	}
	if len(edits) == 0 {
		f.write(full)
		return
	}
	f.writeEvent(name, applyTokenEdits(data, edits))
}

func join(parts []string, sep string) string {
	var b bytes.Buffer
	for i, p := range parts {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(p)
	}
	return b.String()
}
