package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/creditgate"
)

// Session types, as OpenAI names them in session.type.
const (
	typeRealtime      = "realtime"
	typeTranscription = "transcription"
)

// drainWait is how long a closing session waits for the responses and
// transcriptions it has in flight to report their usage.
const drainWait = 10 * time.Second

// writeTimeout bounds one frame write in either direction.
const writeTimeout = 10 * time.Second

// session relays one realtime session and meters it. client is nil for a
// WebRTC call, whose browser talks to OpenAI directly and whose events core
// sees on the control channel (upstream) only.
type session struct {
	h        *Handler
	id       string
	meter    *meter
	kind     string // typeRealtime or typeTranscription
	model    pricedModel
	cap      int
	upstream *websocket.Conn
	client   *websocket.Conn
	// browserDriven: the turns are started by a browser core cannot see
	// (WebRTC), so each is admitted when upstream reports it.
	browserDriven bool
	// claim, set for a WebRTC call, takes a response or input item for this
	// replica. Two replicas' control channels see the same events while a
	// call is handed over; only the one holding the claim admits and
	// settles it, so nothing is started or charged twice.
	claim func(ctx context.Context, kind, id string) bool
	// releasing are the generations ("<kind>:<id>") this session is settling
	// unreported and has not yet marked released; a report arriving
	// meanwhile is this session's to bill. Guarded by mu.
	releasing map[string]bool
	// release marks a claimed generation settled unreported; reclaim takes
	// such a mark, once, for the replica that later sees it report. Both are
	// in the store, so the report may reach any replica's channel — after a
	// re-attach, a handover, or a sweep adopting the call.
	release func(ctx context.Context, kind, id string)
	reclaim func(ctx context.Context, kind, id string) bool

	mu            sync.Mutex
	transcription *pricedModel
	wantAuto      bool // the client's create_response
	vadOn         bool
	rate          int64 // input audio bytes per second, as upstream reports it
	// pendingRate is the rate a client's session.update asked for, until
	// upstream's session.updated says what it decodes at. It can only
	// lengthen a bound: a client naming a rate upstream refuses or ignores
	// must not shrink the seconds its audio is admitted for.
	pendingRate int64
	// The input audio timeline, in seconds: audioTotal is all the audio
	// appended (WebSocket); a call's audio reaches upstream as WebRTC media
	// core never sees, in real time, so its timeline is the time since start.
	// commitPoint is where the last committed item ended — the VAD's
	// audio_end_ms (speechEnd) when it reported one, since a VAD commit can
	// leave audio after it in the buffer for the next item.
	audioTotal  float64
	start       time.Time
	commitPoint float64
	speechEnd   float64
	pending     []*ticket
	byEvent     map[string]*ticket
	byResponse  map[string]*ticket
	byItem      map[string]*ticket
	nextEvent   int
	refused     error

	lastFrame atomic.Int64
	closing   atomic.Bool
	done      chan struct{}
	doneOnce  sync.Once
	reason    atomic.Value // closeReason
}

type closeReason struct {
	code websocket.StatusCode
	text string
}

func newSession(h *Handler, id string, m *meter, kind string, model pricedModel, cap int) *session {
	s := &session{h: h, id: id, meter: m, kind: kind, model: model, cap: cap, wantAuto: true, vadOn: true,
		rate: 48000, byEvent: map[string]*ticket{}, byResponse: map[string]*ticket{}, byItem: map[string]*ticket{},
		start: time.Now(), done: make(chan struct{})}
	s.touch()
	return s
}

func (s *session) touch() { s.lastFrame.Store(time.Now().UnixNano()) }

// rearm puts the session on a fresh control channel after the last one
// dropped, keeping its tickets: the turns in flight settle from what the new
// channel reports. Only runCall calls it, once the old channel's reader has
// returned.
func (s *session) rearm(upstream *websocket.Conn) {
	s.upstream = upstream
	s.done = make(chan struct{})
	s.doneOnce = sync.Once{}
	s.closing.Store(false)
	s.touch()
	s.mu.Lock()
	carried := map[*ticket]bool{}
	for _, tk := range s.byResponse {
		carried[tk] = true
	}
	for _, tk := range s.byItem {
		carried[tk] = true
	}
	s.mu.Unlock()
	if len(carried) > 0 {
		time.AfterFunc(carriedWait, func() { s.settleUnreported(context.Background(), carried) })
	}
}

// end asks the session to close, once, for reason.
func (s *session) end(code websocket.StatusCode, text string) {
	s.doneOnce.Do(func() {
		s.reason.Store(closeReason{code: code, text: text})
		close(s.done)
	})
}

func (s *session) closeReason() closeReason {
	if r, ok := s.reason.Load().(closeReason); ok {
		return r
	}
	return closeReason{code: websocket.StatusNormalClosure}
}

func (s *session) writeUpstream(ctx context.Context, raw []byte) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	return s.upstream.Write(wctx, websocket.MessageText, raw)
}

func (s *session) writeClient(ctx context.Context, raw []byte) {
	if s.client == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if err := s.client.Write(wctx, websocket.MessageText, raw); err != nil {
		s.end(websocket.StatusGoingAway, "client write failed")
	}
}

// initialUpdate is the session.update core sends before the client's first
// frame: a finite output cap (OpenAI's default is "inf") and, whatever VAD
// mode is in force, no automatic responses — a turn upstream starts on its
// own is a turn core could not admit first.
func (s *session) initialUpdate() []byte {
	sess := map[string]any{"type": s.kind}
	if s.kind == typeRealtime {
		sess["max_output_tokens"] = s.cap
		sess["audio"] = map[string]any{"input": map[string]any{
			"turn_detection": map[string]any{"type": "server_vad", "create_response": false},
		}}
	}
	raw, _ := json.Marshal(map[string]any{"type": "session.update", "event_id": "tkrt_init", "session": sess})
	return raw
}

// presented rewrites a session object as the client asked for it: core's
// create_response=false is shown as the client's own choice.
func (s *session) presented(raw []byte, eventType string) []byte {
	o, err := decodeObject(raw)
	if err != nil {
		return raw
	}
	sess := o.child("session")
	td := sess.child("audio").child("input").child("turn_detection")
	if td == nil {
		return raw
	}
	s.mu.Lock()
	td["create_response"] = s.wantAuto
	s.mu.Unlock()
	if eventType != "" {
		o["type"] = eventType
	}
	out, err := json.Marshal(o)
	if err != nil {
		return raw
	}
	return out
}

// fromClient applies core's controls to one client frame and forwards it.
func (s *session) fromClient(ctx context.Context, raw []byte) error {
	ev, err := eventType(raw)
	if err != nil {
		s.writeClient(ctx, errorEvent("invalid_request_error", "invalid_json", err.Error(), "", ""))
		return nil
	}
	switch ev.Type {
	case "input_audio_buffer.append":
		var a struct {
			Audio string `json:"audio"`
		}
		_ = json.Unmarshal(raw, &a)
		s.mu.Lock()
		s.audioTotal += float64(audioBytes(a.Audio)) / float64(s.inputRateLocked())
		s.mu.Unlock()
	case "input_audio_buffer.clear":
		s.mu.Lock()
		s.commitPoint, s.speechEnd = s.audioNowLocked(), 0
		s.mu.Unlock()
	case "session.update":
		out, problem := s.controlSessionUpdate(ctx, raw)
		if problem != nil {
			s.writeClient(ctx, problem)
			return nil
		}
		raw = out
	case "response.create":
		return s.clientResponse(ctx, raw, ev)
	}
	return s.writeUpstream(ctx, raw)
}

// controlSessionUpdate enforces the session controls on a client update:
// the model is the one the session was opened for, the output cap holds,
// automatic responses stay core's to start, and a transcription model must
// be a priced catalog model. It answers the frame to send, or an error event
// for the client and nothing to send.
func (s *session) controlSessionUpdate(ctx context.Context, raw []byte) ([]byte, []byte) {
	o, err := decodeObject(raw)
	if err != nil {
		return nil, errorEvent("invalid_request_error", "invalid_json", "session.update must be a JSON object", "", "")
	}
	ev := envelope{EventID: o.str("event_id")}
	sess := o.child("session")
	if sess == nil {
		return raw, nil
	}
	// OpenAI ignores a changed model silently; core removes it so nothing
	// downstream reads a model the session was not admitted for.
	delete(sess, "model")
	if s.kind == typeRealtime {
		sess["max_output_tokens"] = capTokens(sess["max_output_tokens"], s.cap)
	}
	input := sess.child("audio").child("input")
	if input != nil {
		if format := input.child("format"); format != nil {
			s.mu.Lock()
			s.pendingRate = bytesPerSecond(format)
			s.mu.Unlock()
		}
		if v, present := input["turn_detection"]; present {
			if td, ok := v.(map[string]any); ok && td != nil {
				want := true
				if b, ok := td["create_response"].(bool); ok {
					want = b
				}
				td["create_response"] = false
				s.mu.Lock()
				s.wantAuto, s.vadOn = want, true
				s.mu.Unlock()
			} else {
				s.mu.Lock()
				s.vadOn = false
				s.mu.Unlock()
			}
		}
		if v, present := input["transcription"]; present {
			tr, ok := v.(map[string]any)
			if !ok || tr == nil {
				s.mu.Lock()
				s.transcription = nil
				s.mu.Unlock()
			} else {
				name, _ := tr["model"].(string)
				model, problem := s.h.resolveTranscriptionModel(ctx, name)
				if problem != "" {
					return nil, errorEvent("invalid_request_error", "model_not_found", problem,
						"session.audio.input.transcription.model", ev.EventID)
				}
				tr["model"] = model.upstream
				s.mu.Lock()
				s.transcription = &model
				s.mu.Unlock()
			}
		}
	}
	out, err := json.Marshal(o)
	if err != nil {
		return nil, errorEvent("invalid_request_error", "invalid_json", "session.update could not be re-encoded", "", ev.EventID)
	}
	return out, nil
}

// clientResponse admits a client's response.create, caps it, and sends it.
func (s *session) clientResponse(ctx context.Context, raw []byte, ev envelope) error {
	o, err := decodeObject(raw)
	if err != nil {
		s.writeClient(ctx, errorEvent("invalid_request_error", "invalid_json", "response.create must be a JSON object", "", ev.EventID))
		return nil
	}
	resp := o.ensureChild("response")
	resp["max_output_tokens"] = capTokens(resp["max_output_tokens"], s.cap)
	delete(resp, "model")
	return s.startTurn(ctx, o)
}

// startTurn admits one turn and sends its response.create upstream.
func (s *session) startTurn(ctx context.Context, create object) error {
	tk, err := s.meter.openTurn(ctx, s.model, s.cap)
	if err != nil {
		s.refuse(ctx, err, create.str("event_id"))
		return nil
	}
	eventID := create.str("event_id")
	s.mu.Lock()
	if eventID == "" {
		s.nextEvent++
		eventID = fmt.Sprintf("tkrt_evt_%d", s.nextEvent)
		create["event_id"] = eventID
	}
	s.pending = append(s.pending, tk)
	s.byEvent[eventID] = tk
	s.mu.Unlock()
	raw, err := json.Marshal(create)
	if err != nil {
		s.dropPending(ctx, tk, eventID, "response.create could not be encoded")
		return nil
	}
	if err := tk.dispatch(ctx, func() error { return s.writeUpstream(ctx, raw) }); err != nil {
		s.dropPending(ctx, tk, eventID, "response.create could not be sent upstream")
		return err
	}
	return nil
}

func (s *session) dropPending(ctx context.Context, tk *ticket, eventID, reason string) {
	s.mu.Lock()
	delete(s.byEvent, eventID)
	for i, p := range s.pending {
		if p == tk {
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	if tk.awaitDispatch() {
		// It went out and the upstream refused it: nothing was generated.
		tk.settle(ctx, settledUsage{known: true, outcome: billingsettle.OutcomeProviderRejectedBeforeWork, reason: reason})
		return
	}
	tk.abandon(ctx, reason)
}

// refuse ends a session whose next generation billing will not admit: the
// client gets OpenAI's error event (insufficient_quota for a credit refusal)
// and the socket closes with 1008.
func (s *session) refuse(ctx context.Context, err error, eventID string) {
	code, message := "insufficient_quota", "the organization's credit or usage limit does not cover another turn"
	if refusal, ok := creditgate.Refused(err); ok && refusal != nil {
		message = refusal.Detail
		if refusal.Code != "insufficient_credit" && refusal.HTTPStatus != 402 {
			code = refusal.Code
		}
	} else if !isLimitError(err) {
		code, message = "billing_unavailable", "billing could not admit the turn; retry shortly"
	}
	s.mu.Lock()
	s.refused = err
	s.mu.Unlock()
	log.Info().Err(err).Str("session", s.id).Str("code", code).Msg("[realtime] turn refused; closing the session")
	s.writeClient(ctx, errorEvent("insufficient_quota", code, message, "", eventID))
	s.end(websocket.StatusPolicyViolation, code)
}

// fromUpstream meters one upstream event and forwards it to the client.
func (s *session) fromUpstream(ctx context.Context, raw []byte) {
	ev, err := eventType(raw)
	if err != nil {
		s.writeClient(ctx, raw)
		return
	}
	switch ev.Type {
	case "session.created", "session.updated":
		s.observeSession(ctx, raw)
		raw = s.presented(raw, "")
	case "input_audio_buffer.committed":
		s.committed(ctx, raw)
	case "input_audio_buffer.speech_stopped":
		var e struct {
			AudioEndMs float64 `json:"audio_end_ms"`
		}
		_ = json.Unmarshal(raw, &e)
		s.mu.Lock()
		s.speechEnd = e.AudioEndMs / 1000
		s.mu.Unlock()
	case "input_audio_buffer.cleared":
		s.mu.Lock()
		s.commitPoint, s.speechEnd = s.audioNowLocked(), 0
		s.mu.Unlock()
	case "response.created":
		s.responseCreated(ctx, raw)
	case "response.done":
		s.responseDone(ctx, raw)
	case "conversation.item.input_audio_transcription.completed", "conversation.item.input_audio_transcription.failed":
		s.itemTranscribed(ctx, raw, ev.Type)
	case "error":
		s.upstreamError(ctx, raw)
	}
	s.writeClient(ctx, raw)
}

// observeSession tracks the input format a session reports and, for a
// WebRTC call whose browser updates the session over its own data channel,
// the transcription model: input transcriptions are metered on it, and one
// that is not a priced catalog model is turned off.
func (s *session) observeSession(ctx context.Context, raw []byte) {
	o, err := decodeObject(raw)
	if err != nil {
		return
	}
	input := o.child("session").child("audio").child("input")
	if format := input.child("format"); format != nil {
		s.mu.Lock()
		s.rate, s.pendingRate = bytesPerSecond(format), 0
		s.mu.Unlock()
	}
	if !s.browserDriven || input == nil {
		return
	}
	v, present := input["transcription"]
	if !present {
		return
	}
	tr, _ := v.(map[string]any)
	name, _ := tr["model"].(string)
	if name == "" {
		s.mu.Lock()
		s.transcription = nil
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	current := s.transcription
	s.mu.Unlock()
	if current != nil && (name == current.upstream || name == current.key) {
		return
	}
	model, problem := s.h.resolveTranscriptionModel(ctx, name)
	if problem != "" {
		log.Warn().Str("session", s.id).Str("model", name).Str("problem", problem).
			Msg("[realtime] a call turned on input transcription with a model core cannot meter; turning it off")
		s.mu.Lock()
		s.transcription = nil
		s.mu.Unlock()
		_ = s.writeUpstream(ctx, mustJSON(map[string]any{"type": "session.update", "event_id": "tkrt_transcription",
			"session": map[string]any{"type": typeRealtime, "audio": map[string]any{"input": map[string]any{"transcription": nil}}}}))
		return
	}
	s.mu.Lock()
	s.transcription = &model
	s.mu.Unlock()
}

// inputRateLocked is the input rate a byte count is read at: the one
// upstream reports, or a lower one a client asked for and upstream has not
// confirmed (a longer bound). Callers hold mu.
func (s *session) inputRateLocked() int64 {
	rate := s.rate
	if s.pendingRate > 0 && s.pendingRate < rate {
		rate = s.pendingRate
	}
	return max(rate, 1)
}

// audioNowLocked is the end of the input audio timeline. Callers hold mu.
func (s *session) audioNowLocked() float64 {
	if s.browserDriven {
		return time.Since(s.start).Seconds()
	}
	return s.audioTotal
}

// committed is an input item: the moment its transcription (if any) is
// admitted, and, with server VAD and automatic responses, the moment core
// starts the turn the client asked to have started for it.
func (s *session) committed(ctx context.Context, raw []byte) {
	var c struct {
		ItemID string `json:"item_id"`
	}
	_ = json.Unmarshal(raw, &c)
	if s.claim != nil && c.ItemID != "" && !s.claim(ctx, "item", c.ItemID) {
		return // another replica's control channel took this commit
	}
	s.mu.Lock()
	// The item holds at most the audio since the last commit point; what the
	// VAD left after its own end stays in the buffer for the next item.
	now := s.audioNowLocked()
	seconds := int64(math.Ceil(max(now-s.commitPoint, 0))) + 1
	next := now
	if s.speechEnd > s.commitPoint && s.speechEnd < now {
		next = s.speechEnd
	}
	s.commitPoint, s.speechEnd = next, 0
	transcription := s.transcription
	auto := s.kind == typeRealtime && s.vadOn && s.wantAuto
	s.mu.Unlock()
	if transcription != nil && c.ItemID != "" {
		tk, err := s.meter.openTranscription(ctx, *transcription, seconds)
		if err != nil {
			s.refuse(ctx, err, "")
			return
		}
		_ = tk.dispatch(ctx, func() error { return nil })
		s.mu.Lock()
		s.byItem[c.ItemID] = tk
		s.mu.Unlock()
	}
	if auto {
		_ = s.startTurn(ctx, object{"type": "response.create"})
	}
}

func (s *session) responseCreated(ctx context.Context, raw []byte) {
	var r struct {
		Response struct {
			ID              string `json:"id"`
			MaxOutputTokens any    `json:"max_output_tokens"`
		} `json:"response"`
	}
	_ = json.Unmarshal(raw, &r)
	if s.claim != nil && !s.claim(ctx, "response", r.Response.ID) {
		// Another replica admitted this response. A response.create this one
		// sent for it was never charged here.
		s.mu.Lock()
		var tk *ticket
		var eventID string
		if len(s.pending) > 0 {
			tk = s.pending[0]
			for id, p := range s.byEvent {
				if p == tk {
					eventID = id
				}
			}
		}
		s.mu.Unlock()
		if tk != nil {
			s.dropPending(ctx, tk, eventID, "another replica metered the response")
		}
		return
	}
	s.mu.Lock()
	var tk *ticket
	if len(s.pending) > 0 {
		tk = s.pending[0]
		s.pending = s.pending[1:]
		for id, p := range s.byEvent {
			if p == tk {
				delete(s.byEvent, id)
			}
		}
	}
	s.mu.Unlock()
	if tk == nil && s.browserDriven {
		// The browser started this turn; admit it now. A refusal cancels it
		// and ends the call.
		var err error
		tk, err = s.meter.openTurn(ctx, s.model, s.browserTurnCap(r.Response.MaxOutputTokens))
		if err != nil {
			_ = s.writeUpstream(ctx, mustJSON(map[string]any{"type": "response.cancel", "response_id": r.Response.ID}))
			s.refuse(ctx, err, "")
			return
		}
		_ = tk.dispatch(ctx, func() error { return nil })
	}
	if tk == nil {
		log.Warn().Str("session", s.id).Str("response", r.Response.ID).
			Msg("[realtime] upstream started a response core did not admit; it will settle with no ticket")
		return
	}
	s.mu.Lock()
	s.byResponse[r.Response.ID] = tk
	s.mu.Unlock()
}

func (s *session) responseDone(ctx context.Context, raw []byte) {
	var r struct {
		Response struct {
			ID              string          `json:"id"`
			Status          string          `json:"status"`
			Usage           json.RawMessage `json:"usage"`
			MaxOutputTokens any             `json:"max_output_tokens"`
		} `json:"response"`
	}
	_ = json.Unmarshal(raw, &r)
	s.mu.Lock()
	tk := s.byResponse[r.Response.ID]
	delete(s.byResponse, r.Response.ID)
	s.mu.Unlock()
	if tk == nil {
		tk = s.unseen(ctx, "response", r.Response.ID, func() (*ticket, error) {
			return s.meter.openTurn(ctx, s.model, s.browserTurnCap(r.Response.MaxOutputTokens))
		})
	}
	if tk == nil {
		return
	}
	usage, known, err := parseTurnUsage(r.Response.Usage)
	if err != nil {
		log.Error().Err(err).Str("session", s.id).Msg("[realtime] response.done usage contradicts itself; settling with no rated figure")
	}
	tk.settle(ctx, settledUsage{known: known, turn: usage, outcome: outcomeOf(r.Response.Status), status: r.Response.Status})
}

// realtimeOutputMax is the most output tokens one OpenAI Realtime response
// can carry ("inf" means this), for a catalog model that states no limit.
const realtimeOutputMax = 4096

// browserTurnCap is the output bound a browser-started turn is admitted at.
// The browser's response.create went straight to the provider, so its own
// max_output_tokens — as response.created reports it — holds, not core's
// cap: a larger figure, or "inf", is admitted as such, up to the model's
// limit. Absent, the session's cap (which core keeps in force) applies.
func (s *session) browserTurnCap(v any) int {
	limit := realtimeOutputMax
	if pm := s.model.providerModel; pm != nil && pm.TokenLimits != nil && pm.TokenLimits.MaxCompletionTokens > 0 {
		limit = pm.TokenLimits.MaxCompletionTokens
	}
	switch n := v.(type) {
	case float64:
		if n >= 1 && int(n) > s.cap {
			return min(int(n), limit)
		}
	case string:
		if n == "inf" {
			return max(limit, s.cap)
		}
	}
	return s.cap
}

// unseen is the ticket for a call's generation whose start core never saw:
// it began while the control channel was being re-attached, so its
// response.created (or committed item) reached no channel. The replica that
// claims it admits it now and settles it from what it reported; one another
// replica claimed is theirs. nil when there is nothing to settle here.
func (s *session) unseen(ctx context.Context, kind, id string, open func() (*ticket, error)) *ticket {
	if !s.browserDriven || s.claim == nil || id == "" {
		return nil
	}
	// A generation this session is releasing, or one some replica released,
	// is taken back by whichever sees it report; anything else must win its
	// claim.
	s.mu.Lock()
	mine := s.releasing[kind+":"+id]
	delete(s.releasing, kind+":"+id)
	s.mu.Unlock()
	if !mine && !s.claim(ctx, kind, id) && (s.reclaim == nil || !s.reclaim(ctx, kind, id)) {
		return nil
	}
	tk, err := open()
	if err != nil {
		// It was served before it could be admitted; the organization can
		// afford no more, so the call ends.
		s.refuse(ctx, err, "")
		return nil
	}
	_ = tk.dispatch(ctx, func() error { return nil })
	return tk
}

// carriedWait is how long a turn carried over a re-attach may go unreported
// on the new channel. Its response.done may have been sent while no channel
// was attached; it then never comes, and the turn's hold is released rather
// than kept until the call ends. One that does report later (a long turn) is
// admitted again then and settled from its usage, so it is not lost.
var carriedWait = 2 * time.Minute

// settleUnreported settles, with no rated figure, whichever of carried are
// still open: their generations reported to no channel.
func (s *session) settleUnreported(ctx context.Context, carried map[*ticket]bool) {
	left := map[string]*ticket{}
	s.mu.Lock()
	for id, tk := range s.byResponse {
		if carried[tk] {
			delete(s.byResponse, id)
			left["response:"+id] = tk
		}
	}
	for id, tk := range s.byItem {
		if carried[tk] {
			delete(s.byItem, id)
			left["item:"+id] = tk
		}
	}
	s.releasingLocked(left)
	s.mu.Unlock()
	s.settleReleased(ctx, left, "unreported_after_reattach")
}

// releasingLocked records left as releasing. Callers hold mu and call it in
// the same critical section that takes the tickets out of the maps, so there
// is no moment a report could find neither a ticket nor a releasing entry.
func (s *session) releasingLocked(left map[string]*ticket) {
	if s.releasing == nil {
		s.releasing = map[string]bool{}
	}
	for key := range left {
		if !strings.HasPrefix(key, "pending:") {
			s.releasing[key] = true
		}
	}
}

// settleReleased settles generations that never reported, with no rated
// figure (the conservative release AT-39 prescribes), and marks each
// released so that a report arriving later, on any replica, is still billed.
// Keys are "<kind>:<id>"; a pending turn upstream never started has no id.
//
// From the moment a ticket leaves the maps (releasingLocked) until its mark
// is written, a report for it is this session's; the mark is written only
// for those no report took, under mu, so the two cannot interleave.
func (s *session) settleReleased(ctx context.Context, left map[string]*ticket, reason string) {
	for _, tk := range left {
		tk.settle(ctx, settledUsage{outcome: billingsettle.OutcomeClientDisconnect, reason: reason})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range left {
		if !s.releasing[key] {
			continue // a report took it, and billed it
		}
		delete(s.releasing, key)
		if kind, id, ok := strings.Cut(key, ":"); ok && s.release != nil {
			s.release(ctx, kind, id)
		}
	}
}

func (s *session) itemTranscribed(ctx context.Context, raw []byte, typ string) {
	var it struct {
		ItemID string          `json:"item_id"`
		Usage  json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(raw, &it)
	s.mu.Lock()
	tk := s.byItem[it.ItemID]
	delete(s.byItem, it.ItemID)
	transcription := s.transcription
	s.mu.Unlock()
	usage, known := parseItemUsage(it.Usage)
	if tk == nil && transcription != nil {
		tk = s.unseen(ctx, "item", it.ItemID, func() (*ticket, error) {
			return s.meter.openTranscription(ctx, *transcription, usage.Seconds+1)
		})
	}
	if tk == nil {
		return
	}
	outcome := billingsettle.OutcomeProviderSuccess
	if typ == "conversation.item.input_audio_transcription.failed" {
		outcome = billingsettle.OutcomeProviderErrorAfterWork
	}
	tk.settle(ctx, settledUsage{known: known, seconds: usage.Seconds, outcome: outcome, status: "completed"})
}

// upstreamError releases the turn a response.create error names: it never
// started, so nothing is charged.
func (s *session) upstreamError(ctx context.Context, raw []byte) {
	var e struct {
		Error struct {
			EventID string `json:"event_id"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	if e.Error.EventID == "" {
		return
	}
	s.mu.Lock()
	tk := s.byEvent[e.Error.EventID]
	s.mu.Unlock()
	if tk != nil {
		s.dropPending(ctx, tk, e.Error.EventID, "upstream refused the response.create")
	}
}

// drain waits for the generations in flight to report, then settles what
// never did. It runs once the session is closing; the upstream reader keeps
// settling while it waits. cancel stops the responses in flight first: right
// when the conversation is over, wrong for a WebRTC call this replica is
// only handing over, whose user is still listening to the answer.
func (s *session) drain(ctx context.Context, upstreamOpen, cancel bool) {
	if upstreamOpen {
		if cancel {
			s.mu.Lock()
			ids := make([]string, 0, len(s.byResponse))
			for id := range s.byResponse {
				ids = append(ids, id)
			}
			s.mu.Unlock()
			for _, id := range ids {
				_ = s.writeUpstream(ctx, mustJSON(map[string]any{"type": "response.cancel", "response_id": id}))
			}
		}
		deadline := time.Now().Add(drainWait)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			open := len(s.byResponse) + len(s.byItem) + len(s.pending)
			s.mu.Unlock()
			if open == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	s.mu.Lock()
	left := map[string]*ticket{}
	for id, tk := range s.byResponse {
		left["response:"+id] = tk
	}
	for id, tk := range s.byItem {
		left["item:"+id] = tk
	}
	for i, tk := range s.pending {
		left[fmt.Sprintf("pending:%d", i)] = tk
	}
	s.byResponse, s.byItem, s.pending, s.byEvent = map[string]*ticket{}, map[string]*ticket{}, nil, map[string]*ticket{}
	s.releasingLocked(left)
	s.mu.Unlock()
	// No usage came back (the session was cut first). On a call that goes on
	// elsewhere, the report can still arrive on another channel.
	s.settleReleased(ctx, left, "session_closed_before_usage")
}

// watch closes the session at its maximum duration, after idleness, or when
// the replica drains.
func (s *session) watch(ctx context.Context, maxDuration, idle time.Duration, drain <-chan struct{}) {
	deadline := time.NewTimer(maxDuration)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ctx.Done():
			s.end(websocket.StatusGoingAway, "request cancelled")
			return
		case <-drain:
			s.end(websocket.StatusGoingAway, "server restarting; reconnect")
			return
		case <-deadline.C:
			s.end(websocket.StatusNormalClosure, "session_expired")
			return
		case <-tick.C:
			if idle > 0 && time.Since(time.Unix(0, s.lastFrame.Load())) > idle {
				s.end(websocket.StatusNormalClosure, "session_idle")
				return
			}
		}
	}
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func isLimitError(err error) bool {
	var limit *usagelimits.LimitExceededError
	return errors.As(err, &limit)
}
