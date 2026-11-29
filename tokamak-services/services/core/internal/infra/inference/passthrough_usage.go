package inference

import (
	"bytes"
	"fmt"
	"math"
	"strings"
)

// Kept as a large-response fixture boundary; live capture retains a structural
// projection of at most 64 KiB, independent of generated content length.
const maxUsageScanBytes = 1 << 20
const usageTailBytes = 64 << 10

// usageScanner observes forwarded bytes without changing them.
type usageScanner struct {
	sse          bool
	projection   usageProjection
	dataLine     bool
	ledger       *sseUsageLedger
	line         bytes.Buffer
	captureError bool
	errBuf       bytes.Buffer
	headCap      int
	headBuf      bytes.Buffer
	// lastOut and lastEnv memoize the most recent event's decode. Consecutive
	// events usually project to identical bytes (generated text is replaced by
	// null), and decoding identical bytes yields an identical envelope, so a
	// repeat is not decoded again. Sound only because the ledger never
	// mutates an envelope it is handed.
	lastOut    []byte
	lastEnv    *wireEnvelope
	lastCached bool
}

// Head returns the captured body head, nil when none was asked for.
func (s *usageScanner) Head() []byte {
	if s == nil || s.headCap <= 0 || s.headBuf.Len() == 0 {
		return nil
	}
	return append([]byte(nil), s.headBuf.Bytes()...)
}

// errorBodyCap bounds the captured error body.
const errorBodyCap = 4096

// ErrorBody returns the captured head of a failure body, "" otherwise.
func (s *usageScanner) ErrorBody() string {
	if !s.captureError {
		return ""
	}
	return s.errBuf.String()
}

func newUsageScanner(contentType string) *usageScanner {
	return &usageScanner{
		sse:    strings.Contains(strings.ToLower(contentType), "text/event-stream"),
		ledger: newSSEUsageLedger(),
	}
}

func (u *usageScanner) Write(p []byte) (int, error) {
	if u.headCap > 0 && u.headBuf.Len() < u.headCap {
		if room := u.headCap - u.headBuf.Len(); room < len(p) {
			u.headBuf.Write(p[:room])
		} else {
			u.headBuf.Write(p)
		}
	}
	if u.captureError && u.errBuf.Len() < errorBodyCap {
		if room := errorBodyCap - u.errBuf.Len(); room < len(p) {
			u.errBuf.Write(p[:room])
		} else {
			u.errBuf.Write(p)
		}
	}
	if u.sse {
		u.feedSSE(p)
	} else {
		u.captureJSON(p)
	}
	return len(p), nil
}

// feedSSE splits the chunk on newlines, folding every completed line into the
// ledger and carrying the unfinished remainder over to the next Write.
func (u *usageScanner) feedSSE(p []byte) {
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if nl < 0 {
			u.bufferLineFragment(p)
			return
		}
		u.bufferLineFragment(p[:nl])
		u.flushSSELine()
		p = p[nl+1:]
	}
}

func (u *usageScanner) bufferLineFragment(frag []byte) {
	// Only a line's first five bytes are kept, to recognise "data:"; the rest
	// of a data line goes to the projection as one slice.
	for len(frag) > 0 && u.line.Len() < 5 {
		u.line.WriteByte(frag[0])
		frag = frag[1:]
		if u.line.Len() == 5 {
			u.dataLine = u.line.String() == "data:"
		}
	}
	if u.dataLine && len(frag) > 0 {
		u.projection.Write(frag)
	}
}
func (u *usageScanner) flushSSELine() {
	if u.dataLine {
		u.projection.Write([]byte("\n"))
		if env := u.eventEnvelope(); env != nil {
			if u.ledger == nil {
				u.ledger = newSSEUsageLedger()
			}
			u.ledger.add(env)
		}
		// Keep only incomplete JSON for multi-line SSE data. A complete but
		// invalid payload (including [DONE]) must not poison the next event.
		if !u.projection.continuable() {
			u.projection.reset()
		}
	}
	if len(bytes.TrimSpace(u.line.Bytes())) == 0 {
		u.projection.reset()
	}
	u.line.Reset()
	u.dataLine = false
}

// eventEnvelope is projection.envelope for one completed SSE event, decoded at
// most once per distinct projected payload.
func (u *usageScanner) eventEnvelope() *wireEnvelope {
	p := &u.projection
	if p.invalid || p.inString || len(p.stack) > 0 {
		return nil
	}
	if u.lastCached && bytes.Equal(p.out.Bytes(), u.lastOut) {
		return u.lastEnv
	}
	env := p.envelope()
	u.lastOut = append(u.lastOut[:0], p.out.Bytes()...)
	u.lastEnv, u.lastCached = env, true
	return env
}

// captureJSON keeps the head up to the cap and, past it, a sliding tail window.
func (u *usageScanner) captureJSON(p []byte) { u.projection.Write(p) }

// anthropicUsage / openAIUsage cover both wire shapes. Fields are pointers so a
// missing key is distinguishable from a real zero.
type wireUsage struct {
	// Anthropic
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
	// Anthropic's cache classes. THEY ARE DISJOINT FROM input_tokens — separate
	// classes, not a breakdown of it — so they add to the prompt figure rather
	// than being carved out of it, and each is priced on its own catalog line.
	// Cache WRITES are typically dearer than ordinary prompt tokens, so dropping
	// that class under-rates a settlement more than dropping cache-read does.
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	// CacheCreation is Anthropic's per-TTL breakdown of cache_creation_input_tokens:
	// writes made with the default five-minute TTL and with `ttl: "1h"`. The two
	// are priced differently upstream (1.25x and 2x base input at list), so the
	// 1h half is metered on its own. An upstream that sends only the
	// flat figure has all of it treated as 5m.
	CacheCreation *struct {
		Ephemeral5mInputTokens *int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens *int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	// OpenAI
	PromptTokens     *int `json:"prompt_tokens"`
	CompletionTokens *int `json:"completion_tokens"`
	// PromptTokensDetails is OpenAI's cache breakdown, and its `cached_tokens` is
	// a SUBSET of prompt_tokens rather than disjoint from it — the opposite
	// relation to Anthropic's. Passing the raw pair through would charge every
	// cached token twice, once at the full prompt rate and again at the cache-read
	// rate, so the subset is subtracted out. See mergeWireUsage.
	PromptTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	// Responses uses input_tokens_details for the same inclusive cache breakdown.
	InputTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	// Type and Seconds are the duration form of OpenAI's transcription usage,
	// `{"type": "duration", "seconds": 3}` (whisper-1, gpt-transcribe): the
	// whole billed seconds, upstream's own figure.
	Type    string   `json:"type"`
	Seconds *float64 `json:"seconds"`
	// Estimated marks a provisional mid-stream count. Not part of the OpenAI
	// spec — vLLM and the routing front-ends built on it add it to interim
	// frames whose numbers describe the upstream's own rewritten prompt, not
	// the caller's. See sseUsageLedger for why that distinction is load-bearing.
	Estimated bool `json:"estimated"`
}

// wireCounts is one usage object normalized onto the four DISJOINT classes the
// price catalog charges separately, plus whether the report contradicted itself.
//
// The normalization is where the two dialects stop differing: Anthropic hands
// over classes that are already disjoint, OpenAI hands over a prompt total with
// a cached subset inside it. Both leave here as "prompt tokens that were NOT
// served from cache" plus the cache classes.
type wireCounts struct {
	prompt     *int
	completion *int
	cacheRead  *int
	cacheWrite *int
	// cacheWrite1h is the one-hour part of cacheWrite, a subset rather than a
	// fifth class. Nil when the report states no TTL split.
	cacheWrite1h  *int
	inconsistent  bool
	contradiction string
}

// any reports whether the object carried a counter at all. It is what presence
// keys on: a usage object that states nothing evidences nothing.
func (c wireCounts) any() bool {
	return c.prompt != nil || c.completion != nil || c.cacheRead != nil || c.cacheWrite != nil
}

// counts normalizes one wire usage object. Never called on a nil receiver.
func (u *wireUsage) counts() wireCounts {
	out := wireCounts{
		prompt:     firstNonNil(u.InputTokens, u.PromptTokens),
		completion: firstNonNil(u.OutputTokens, u.CompletionTokens),
		cacheWrite: u.CacheCreationInputTokens,
	}
	if cc := u.CacheCreation; cc != nil {
		out.cacheWrite1h = cc.Ephemeral1hInputTokens
		// THE FLAT FIGURE IS THE TOTAL WHEN IT IS PRESENT. The breakdown only says
		// how much of it was written at 1h; whatever the 1h part does not cover is
		// 5m, which is also how a flat-only report is read. Only a report with a
		// breakdown and no flat figure takes its total from the breakdown.
		if out.cacheWrite == nil && (cc.Ephemeral5mInputTokens != nil || cc.Ephemeral1hInputTokens != nil) {
			sum := 0
			if cc.Ephemeral5mInputTokens != nil {
				sum += *cc.Ephemeral5mInputTokens
			}
			if cc.Ephemeral1hInputTokens != nil {
				sum += *cc.Ephemeral1hInputTokens
			}
			out.cacheWrite = &sum
		}
	}

	// The Anthropic class first, because it needs no arithmetic: it is already
	// disjoint from input_tokens.
	var cachedTokens *int
	if u.InputTokensDetails != nil {
		cachedTokens = u.InputTokensDetails.CachedTokens
	}
	if cachedTokens == nil && u.PromptTokensDetails != nil {
		cachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if u.CacheReadInputTokens != nil {
		out.cacheRead = u.CacheReadInputTokens
	} else if cachedTokens != nil {
		// OpenAI's shape. cached_tokens is part of prompt_tokens, so the disjoint
		// prompt figure is the difference.
		cached := *cachedTokens
		out.cacheRead = &cached
		if out.prompt != nil {
			// AN INCONSISTENT PAIR IS REFUSED, NOT REPAIRED. More cached than prompt is
			// a contradiction under the dialect's own schema, and the "obvious" repair —
			// clamp the difference to zero — prices the entire prompt at the cheaper
			// cache-read rate, which is a charge invented from a breakdown the provider
			// never reported. The Responses dialect settled this question the same way;
			// see disjointInputTokens.
			if cached > *out.prompt {
				out.inconsistent = true
				out.contradiction = fmt.Sprintf(
					"cached_tokens (%d) exceeds the prompt_tokens (%d) it is a subset of",
					cached, *out.prompt)
			} else {
				disjoint := *out.prompt - cached
				out.prompt = &disjoint
			}
		}
	}

	// A negative count is not a small number, it is a broken report.
	//
	// Walked in a FIXED order rather than over a map, so the contradiction an
	// operator reads names the same field every time the same body arrives.
	for _, c := range []struct {
		name string
		v    *int
	}{
		{"prompt", out.prompt}, {"completion", out.completion},
		{"cache_read", out.cacheRead}, {"cache_write", out.cacheWrite},
		{"cache_write_1h", out.cacheWrite1h},
	} {
		if c.v != nil && *c.v < 0 {
			out.inconsistent = true
			if out.contradiction == "" {
				out.contradiction = fmt.Sprintf("a negative %s token count (%d)", c.name, *c.v)
			}
		}
	}
	// The 1h figure is PART of the cache-write total, so a larger one cannot be
	// true. Refused like every other contradiction rather than clamped: clamping
	// would pick one of the two figures and charge from it.
	if out.cacheWrite1h != nil && out.cacheWrite != nil && *out.cacheWrite1h > *out.cacheWrite {
		out.inconsistent = true
		if out.contradiction == "" {
			out.contradiction = fmt.Sprintf(
				"ephemeral_1h_input_tokens (%d) exceeds the cache_creation_input_tokens (%d) it is part of",
				*out.cacheWrite1h, *out.cacheWrite)
		}
	}
	return out
}

type wireEnvelope struct {
	Type       string `json:"type"`
	Status     string `json:"status"`
	StopReason string `json:"stop_reason"`
	Delta      *struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// ID identifies the completion an OpenAI frame belongs to. A router that
	// retries or chains upstream calls emits several ids in one client stream.
	ID     string     `json:"id"`
	Object string     `json:"object"`
	Model  string     `json:"model"`
	Usage  *wireUsage `json:"usage"`
	// Anthropic streaming nests the initial usage under `message`.
	Message *struct {
		ID    string     `json:"id"`
		Model string     `json:"model"`
		Usage *wireUsage `json:"usage"`
	} `json:"message"`
	// The Responses dialect streams `response.created` etc. with the object
	// nested under `response`; its id is what a later retrieve/cancel names.
	Response *struct {
		Status string     `json:"status"`
		ID     string     `json:"id"`
		Model  string     `json:"model"`
		Usage  *wireUsage `json:"usage"`
	} `json:"response"`
}

// responseID is the upstream object id this frame carries, "" when none.
func (e *wireEnvelope) responseID() string {
	switch {
	case e.Response != nil && e.Response.ID != "":
		return e.Response.ID
	case e.Message != nil && e.Message.ID != "":
		return e.Message.ID
	case e.Object != "chat.completion.chunk" && e.ID != "":
		return e.ID
	}
	return ""
}

// isOpenAIChunk reports whether this event follows OpenAI's per-completion
// usage schedule. Anthropic events carry a `type` and no `object`, so anything
// unrecognised falls through to the conservative merge fold.
func (e *wireEnvelope) isOpenAIChunk() bool {
	return e.Object == "chat.completion.chunk" || e.Object == "chat.completion"
}

// Usage returns what could be extracted. Never nil.
//
// Both wire shapes are handled because a passthrough provider may serve either,
// and core does not get to inspect the request to know which — that is the whole
// point of the flag.
func (u *usageScanner) Usage() *PassthroughUsage {
	out := &PassthroughUsage{}
	if u == nil {
		return out
	}

	if u.sse {
		// A stream that ended without a trailing newline still owes its last line.
		u.flushSSELine()
		if u.ledger == nil {
			return out
		}
		return u.ledger.total()
	}

	env := u.projection.envelope()
	if env == nil {
		return out
	}
	mergeWireUsage(out, env.Usage)
	// The Images API evidences its work with the images themselves: a
	// response that carries some is a measured outcome whether or not the
	// upstream also reported a usage block.
	if u.projection.images > 0 {
		out.Images = u.projection.images
		out.Found = true
	}
	out.Model = env.Model
	out.ResponseID = env.responseID()
	out.FinishReason = env.finishReason()
	if env.Status == "failed" {
		out.ErrorClass = "upstream_error"
	}
	return out
}

// sseUsageLedger folds one stream's usage events into a single total.
//
// The two dialects report usage on incompatible schedules, so they cannot share
// a fold:
//
//   - Anthropic sends ONE logical message and splits its counters across two
//     events: input_tokens on message_start, the final output_tokens on
//     message_delta. Keeping the larger of each counter reassembles the halves,
//     because a later event never reports fewer tokens than an earlier one.
//
//   - OpenAI sends one AUTHORITATIVE frame per completion, on the terminal
//     chunk (`choices: []`, requested via stream_options.include_usage).
//     Providers may also emit interim frames mid-stream. Those are not
//     comparable to the terminal one: on a routing upstream they count the
//     prompt the router rewrote and sent to its backend, not the prompt the
//     caller sent. Observed against a live RouterHGNN front-end, one completion
//     reported prompt_tokens 2045 on its interim frame (flagged
//     `"estimated": true`) and 9 on its terminal frame — the same request, two
//     different accounting bases, 227x apart.
//
// Folding those by max therefore billed callers for the provider's internal
// prompt expansion, and mixed an estimated prompt with a measured completion
// into one usage row. So the OpenAI fold keeps the last authoritative frame per
// completion id and sums across ids — the sum also covers a router that splices
// several completions into one client stream, where taking any single frame
// would silently drop the others.
type sseUsageLedger struct {
	// merged holds Anthropic and unrecognised events, max-folded.
	merged PassthroughUsage
	// openAI holds one entry per completion id, in first-seen order.
	openAI     map[string]*openAIUsageFrame
	order      []string
	model      string
	responseID string
}

// openAIUsageFrame is the best usage known for one OpenAI completion.
//
// cacheRead is carried per frame rather than folded into the ledger's merged
// half because it is part of the frame's own accounting basis: an interim
// estimate's cached count describes the prompt the router rewrote, and the first
// measured frame replaces it wholesale along with everything else.
type openAIUsageFrame struct {
	prompt        int
	completion    int
	cacheRead     int
	cacheWrite    int
	cacheWrite1h  int
	inconsistent  bool
	contradiction string
	authoritative bool
	found         bool
}

func newSSEUsageLedger() *sseUsageLedger {
	return &sseUsageLedger{openAI: make(map[string]*openAIUsageFrame)}
}

func (l *sseUsageLedger) add(env *wireEnvelope) {
	if reason := env.finishReason(); reason != "" {
		l.merged.FinishReason = reason
	}
	if env.Type == "error" || env.Type == "response.failed" {
		l.merged.ErrorClass = "upstream_error"
	}
	if env.Model != "" {
		l.model = env.Model
	}
	if l.responseID == "" {
		l.responseID = env.responseID()
	}
	if env.Message != nil && env.Message.Model != "" && l.model == "" {
		l.model = env.Message.Model
	}
	if env.Response != nil {
		if env.Response.Model != "" {
			l.model = env.Response.Model
		}
		// Responses reports usage on the nested terminal response object.
		// Fold by response id so repeated terminal snapshots count only once.
		l.addOpenAI(&wireEnvelope{ID: env.Response.ID, Usage: env.Response.Usage})
		return
	}

	if env.isOpenAIChunk() {
		l.addOpenAI(env)
		return
	}

	mergeWireUsage(&l.merged, env.Usage)
	if env.Message != nil {
		mergeWireUsage(&l.merged, env.Message.Usage)
	}
}

func (l *sseUsageLedger) addOpenAI(env *wireEnvelope) {
	if env.Usage == nil {
		return
	}
	c := env.Usage.counts()
	if !c.any() {
		return
	}

	frame, ok := l.openAI[env.ID]
	if !ok {
		frame = &openAIUsageFrame{}
		l.openAI[env.ID] = frame
		l.order = append(l.order, env.ID)
	}

	authoritative := !env.Usage.Estimated
	// Once a completion has reported measured counts, no later estimate may
	// walk them back.
	if frame.found && frame.authoritative && !authoritative {
		return
	}
	// The first measured frame replaces any estimate wholesale: the two count
	// different things, so carrying a field over would blend the bases. The cache
	// classes go with them for the same reason — and so does the contradiction,
	// which belonged to the basis being discarded.
	if authoritative && !frame.authoritative {
		frame.prompt, frame.completion, frame.cacheRead, frame.cacheWrite, frame.cacheWrite1h = 0, 0, 0, 0, 0
		frame.inconsistent, frame.contradiction = false, ""
	}
	if c.prompt != nil {
		frame.prompt = *c.prompt
	}
	if c.completion != nil {
		frame.completion = *c.completion
	}
	if c.cacheRead != nil {
		frame.cacheRead = *c.cacheRead
	}
	if c.cacheWrite != nil {
		// The TTL split travels with the total it splits: a later report that
		// restates the total without a split is all 5m, so the 1h part can never
		// outlive the figure it is part of.
		frame.cacheWrite = *c.cacheWrite
		frame.cacheWrite1h = 0
		if c.cacheWrite1h != nil {
			frame.cacheWrite1h = *c.cacheWrite1h
		}
	}
	if c.inconsistent {
		frame.inconsistent = true
		if frame.contradiction == "" {
			frame.contradiction = c.contradiction
		}
	}
	frame.authoritative = frame.authoritative || authoritative
	frame.found = true
}

func (l *sseUsageLedger) total() *PassthroughUsage {
	out := &PassthroughUsage{
		Found:              l.merged.Found,
		ErrorClass:         l.merged.ErrorClass,
		FinishReason:       l.merged.FinishReason,
		PromptTokens:       l.merged.PromptTokens,
		CompletionTokens:   l.merged.CompletionTokens,
		CacheReadTokens:    l.merged.CacheReadTokens,
		CacheWriteTokens:   l.merged.CacheWriteTokens,
		CacheWrite1hTokens: l.merged.CacheWrite1hTokens,
		AudioSeconds:       l.merged.AudioSeconds,
		Inconsistent:       l.merged.Inconsistent,
		Contradiction:      l.merged.Contradiction,
		Model:              l.model,
		ResponseID:         l.responseID,
	}
	for _, id := range l.order {
		frame := l.openAI[id]
		if frame == nil || !frame.found {
			continue
		}
		out.PromptTokens += frame.prompt
		out.CompletionTokens += frame.completion
		out.CacheReadTokens += frame.cacheRead
		out.CacheWriteTokens += frame.cacheWrite
		out.CacheWrite1hTokens += frame.cacheWrite1h
		out.Found = true
		// ONE CONTRADICTED FRAME CONTRADICTS THE STREAM. The frames are summed, so a
		// breakdown that cannot be believed poisons the sum it is part of — there is
		// no honest figure to charge for the rest.
		if frame.inconsistent {
			out.Inconsistent = true
			if out.Contradiction == "" {
				out.Contradiction = frame.contradiction
			}
		}
	}
	return out
}

// mergeWireUsage folds one usage object into the running total, keeping the
// larger of each counter so a split Anthropic stream ends up with both halves.
//
// ALL FOUR CLASSES ARE FOLDED, and the cache pair is the half that used to be
// missing entirely. Anthropic splits its counters across two events —
// message_start carries the input side INCLUDING both cache classes,
// message_delta carries the running output count — so a fold that only knew
// about two of them dropped the cache figures even when the wire carried them.
func mergeWireUsage(out *PassthroughUsage, u *wireUsage) {
	if u == nil {
		return
	}
	c := u.counts()
	// FOUND MEANS "A USAGE OBJECT WAS DECODED", not "a counter went up".
	//
	// Setting it only when a count STRICTLY EXCEEDS the running total — which
	// starts at zero — meant a provider that explicitly reported an all-zero usage
	// object never set it. The settler then read that evidenced-zero interaction as
	// unevidenced and took AT-39's default rule: no charge, the whole ceiling
	// booked as platform exposure, the route flagged. For a generation the provider
	// had told us was free.
	//
	// The counters keep their max-merge — a split Anthropic stream still ends up
	// with both halves — but presence is now a property of the report existing.
	if c.any() {
		out.Found = true
	}
	if c.inconsistent {
		out.Inconsistent = true
		if out.Contradiction == "" {
			out.Contradiction = c.contradiction
		}
	}
	takeLarger(&out.PromptTokens, c.prompt)
	takeLarger(&out.CompletionTokens, c.completion)
	takeLarger(&out.CacheReadTokens, c.cacheRead)
	takeLarger(&out.CacheWriteTokens, c.cacheWrite)
	// Max-folded on its own. Each event's 1h figure is within that event's
	// total, so the larger 1h figure stays within the larger total.
	takeLarger(&out.CacheWrite1hTokens, c.cacheWrite1h)
	// A duration report is evidence on its own, with no token counter: the
	// transcription is priced per second. Rounded up, as upstream bills.
	if u.Type == "duration" && u.Seconds != nil {
		out.Found = true
		if s := *u.Seconds; s > 0 {
			secs := int(math.Ceil(s))
			takeLarger(&out.AudioSeconds, &secs)
		}
	}
}

// takeLarger is the max-merge, one counter at a time.
func takeLarger(dst *int, v *int) {
	if v != nil && *v > *dst {
		*dst = *v
	}
}

func firstNonNil(values ...*int) *int {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func (e *wireEnvelope) finishReason() string {
	if e.Delta != nil && e.Delta.StopReason != "" {
		return e.Delta.StopReason
	}
	if e.StopReason != "" {
		return e.StopReason
	}
	for _, c := range e.Choices {
		if c.FinishReason != "" {
			return c.FinishReason
		}
	}
	if e.Response != nil && e.Response.Status != "" {
		return e.Response.Status
	}
	return e.Status
}
