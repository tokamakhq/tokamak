package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/inference"
	"tokamak/core/internal/infra/realtimestore"
)

// fakeOpenAI is the slice of the OpenAI Realtime GA protocol the relay acts
// on, with the behaviour verified live on 2026-11-02: session.created first,
// session.updated per update, response.created + response.done (with usage)
// per response.create, and input_audio_buffer.committed + a duration-billed
// transcription per commit.
type fakeOpenAI struct {
	mu       sync.Mutex
	received []map[string]any
	header   http.Header
	// callSession is the session OpenAI was sent when a call was created.
	callSession map[string]any
	// callScript, when set, replaces what a call's control channel sends
	// after attaching.
	callScript func(send func(v any), attach int)
	// hungUp are the call ids hung up.
	hungUp []string
	// attaches counts control-channel attaches. dropFirst closes the first
	// one after its script; goneAfterDrop answers 404 to any later one, as
	// OpenAI does for a call that has ended (verified live 2026-11-03).
	attaches      int
	dropFirst     bool
	goneAfterDrop bool
	// dropEvery makes each of the first dropEvery+1 attaches drop after its
	// script, as dropFirst does for the first.
	dropEvery int
	// spoken are the texts speech turns asked to read; speak, when set,
	// answers what the model said for (model, text), else the text itself.
	spoken []string
	speak  func(model, text string) string
	// attachStatus answers an attach (by number) with this HTTP status.
	attachStatus map[int]int
	// h is the Handler under test.
	h *Handler
}

func (f *fakeOpenAI) frames(typ string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, m := range f.received {
		if m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/realtime/calls" {
		_ = r.ParseMultipartForm(1 << 20)
		var sess map[string]any
		_ = json.Unmarshal([]byte(r.FormValue("session")), &sess)
		f.mu.Lock()
		f.callSession = sess
		f.mu.Unlock()
		w.Header().Set("Location", "/v1/realtime/calls/rtc_test")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0\r\nanswer"))
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/hangup") {
		f.mu.Lock()
		f.hungUp = append(f.hungUp, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/realtime/calls/"), "/hangup"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	f.mu.Lock()
	f.header = r.Header.Clone()
	attach := 0
	if r.URL.Query().Get("call_id") != "" {
		f.attaches++
		attach = f.attaches
	}
	gone := f.goneAfterDrop && attach > 1
	drop := (f.dropFirst && attach == 1) || (attach > 0 && attach <= f.dropEvery+1)
	status := f.attachStatus[attach]
	f.mu.Unlock()
	if gone {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if status != 0 {
		http.Error(w, "unavailable", status)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	ctx := context.Background()
	send := func(v any) { raw, _ := json.Marshal(v); _ = conn.Write(ctx, websocket.MessageText, raw) }
	if r.URL.Query().Get("call_id") != "" {
		// A call's control channel: no session.created on attach, and the
		// browser starts the next turn on its own a little later.
		f.mu.Lock()
		script := f.callScript
		f.mu.Unlock()
		if script == nil {
			script = func(send func(v any), _ int) {
				time.Sleep(300 * time.Millisecond)
				send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_call", "status": "in_progress"}})
				send(callDone("resp_call"))
			}
		}
		go func() {
			script(send, attach)
			if drop {
				conn.CloseNow()
			}
		}()
		for {
			_, raw, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			f.mu.Lock()
			f.received = append(f.received, m)
			f.mu.Unlock()
		}
	}
	session := map[string]any{"type": "realtime", "model": r.URL.Query().Get("model"), "max_output_tokens": "inf",
		"audio": map[string]any{"input": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000},
			"turn_detection": map[string]any{"type": "server_vad", "create_response": true}}}}
	send(map[string]any{"type": "session.created", "session": session})
	n := 0
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		f.mu.Lock()
		f.received = append(f.received, m)
		f.mu.Unlock()
		switch m["type"] {
		case "session.update":
			if s, ok := m["session"].(map[string]any); ok {
				// An input rate OpenAI does not decode is refused, and the
				// session keeps decoding at 24 kHz.
				if a, ok := s["audio"].(map[string]any); ok {
					if in, ok := a["input"].(map[string]any); ok {
						if f, ok := in["format"].(map[string]any); ok && f["rate"] != nil && f["rate"] != float64(24000) {
							send(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
								"code": "invalid_value", "param": "session.audio.input.format.rate", "event_id": m["event_id"]}})
							continue
						}
					}
				}
				if v, ok := s["max_output_tokens"]; ok {
					session["max_output_tokens"] = v
				}
				if a, ok := s["audio"].(map[string]any); ok {
					if in, ok := a["input"].(map[string]any); ok {
						if td, ok := in["turn_detection"]; ok {
							session["audio"].(map[string]any)["input"].(map[string]any)["turn_detection"] = td
						}
					}
				}
			}
			send(map[string]any{"type": "session.updated", "session": session})
		case "response.create":
			n++
			id := "resp_" + string(rune('a'+n))
			if resp, _ := m["response"].(map[string]any); resp != nil && resp["conversation"] == "none" {
				// An out-of-band speech turn: read the <read> text aloud.
				text := ""
				if in, _ := resp["input"].([]any); len(in) > 0 {
					content := in[0].(map[string]any)["content"].([]any)
					text = content[0].(map[string]any)["text"].(string)
				}
				text = strings.TrimSuffix(strings.TrimPrefix(text, "<read>"), "</read>")
				f.mu.Lock()
				f.spoken = append(f.spoken, text)
				speak := f.speak
				f.mu.Unlock()
				said := text
				if speak != nil {
					said = speak(r.URL.Query().Get("model"), text)
				}
				send(map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress"}})
				send(map[string]any{"type": "response.output_audio.delta", "delta": base64.StdEncoding.EncodeToString([]byte("PCM:" + said))})
				send(map[string]any{"type": "response.output_audio_transcript.done", "transcript": said})
				send(map[string]any{"type": "response.done", "response": map[string]any{"id": id, "status": "completed",
					"usage": map[string]any{"total_tokens": 150, "input_tokens": 100, "output_tokens": 50,
						"input_token_details":  map[string]any{"text_tokens": 100},
						"output_token_details": map[string]any{"text_tokens": 10, "audio_tokens": 40}}}})
				continue
			}
			send(map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress"}})
			send(map[string]any{"type": "response.done", "response": map[string]any{"id": id, "status": "completed",
				"usage": map[string]any{"total_tokens": 193, "input_tokens": 44, "output_tokens": 149,
					"input_token_details": map[string]any{"text_tokens": 21, "audio_tokens": 23, "image_tokens": 0, "cached_tokens": 0,
						"cached_tokens_details": map[string]any{"text_tokens": 0, "audio_tokens": 0, "image_tokens": 0}},
					"output_token_details": map[string]any{"text_tokens": 46, "audio_tokens": 103, "reasoning_tokens": 14}}}})
		case "input_audio_buffer.commit":
			send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_1"})
			send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_1",
				"transcript": "hello", "usage": map[string]any{"type": "duration", "seconds": 3}})
		}
	}
}

// callDone is a browser turn's response.done on a call's control channel.
func callDone(id string) map[string]any {
	return map[string]any{"type": "response.done", "response": map[string]any{"id": id, "status": "completed",
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 20,
			"input_token_details":  map[string]any{"text_tokens": 4, "audio_tokens": 6},
			"output_token_details": map[string]any{"text_tokens": 5, "audio_tokens": 15}}}}
}

type fakeResolver struct {
	// fail answers every lookup with a database error.
	fail   bool
	models map[string]*domainmodel.ProviderModel
	// inactive are found only when inactive models are asked for.
	inactive map[string]*domainmodel.ProviderModel
	// byID are the offerings ProviderModelByID reads, whatever fail says:
	// a read by id is no selection and no price lookup.
	byID map[uint]*domainmodel.ProviderModel
}

func (r fakeResolver) ProviderModelByID(_ context.Context, id uint) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, ok := r.byID[id]
	if !ok {
		return nil, nil, nil
	}
	return pm, &domainmodel.Provider{ID: pm.ProviderID, DisplayName: "OpenAI", Kind: domainmodel.ProviderOpenAI, Active: true}, nil
}

// CallProviderForModelKey finds inactive models too. Like the production
// lookup it reads no price: neither fail (a failed selection) nor the
// installed price source affects it.
func (r fakeResolver) CallProviderForModelKey(_ context.Context, id string) (*domainmodel.Provider, error) {
	pm, ok := r.inactive[id]
	if !ok {
		pm, ok = r.models[id]
	}
	if !ok {
		return nil, nil
	}
	return &domainmodel.Provider{ID: pm.ProviderID, DisplayName: "OpenAI", Kind: domainmodel.ProviderOpenAI}, nil
}

// SelectProviderModelAtLegacyPrices returns the row as stored: like the
// production selection it reads no offering price in any mode.
func (r fakeResolver) SelectProviderModelAtLegacyPrices(_ context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if r.fail {
		return nil, nil, errors.New("database unavailable")
	}
	pm, ok := r.models[id]
	if !ok {
		return nil, nil, nil
	}
	return pm, &domainmodel.Provider{ID: pm.ProviderID, Active: true, DisplayName: "OpenAI", Kind: domainmodel.ProviderOpenAI}, nil
}

type fakeUpstreams struct{ base string }

func (u fakeUpstreams) ResolveRealtimeUpstream(context.Context, *domainmodel.Provider) (inference.RealtimeUpstream, error) {
	return inference.RealtimeUpstream{BaseURL: u.base, Header: http.Header{"Authorization": {"Bearer sk-provider"}}}, nil
}

func realtimePM(id string) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ModelPublicID: id, ProviderOriginalModelID: id, Active: true,
		TokenLimits: &domainmodel.TokenLimits{ContextLength: 32000},
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{
			{Unit: domainmodel.Per1KPromptTokens, Amount: 4000}, {Unit: domainmodel.Per1KCompletionTokens, Amount: 24000},
			{Unit: domainmodel.Per1KAudioInputTokens, Amount: 32000}, {Unit: domainmodel.Per1KAudioOutputTokens, Amount: 64000},
		}}}
}

func transcribePM(id string) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ModelPublicID: id, ProviderOriginalModelID: id, Active: true,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KAudioInputSeconds, Amount: 75000}}}}
}

func testSettings(maxSession time.Duration) settings {
	s := defaultSettings
	s.maxSession, s.idle, s.maxOutput, s.maxPerOrg = maxSession, time.Minute, 1000, 5
	s.speechModel = "gpt-realtime-2.1"
	return s
}

type settled struct {
	model     string
	u         settledUsage
	requestID string
	// upstreamRequestID is the HTTP request id the client saw.
	upstreamRequestID string
}

// harness is a realtime Handler in front of fakeOpenAI, behind a gin route
// that authenticates the way core's chain does.
func harness(t *testing.T) (*fakeOpenAI, string, func() []settled) {
	return harnessWith(t, time.Minute)
}

func harnessWith(t *testing.T, maxSession time.Duration) (*fakeOpenAI, string, func() []settled) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	up := &fakeOpenAI{}
	upstream := httptest.NewServer(up)
	t.Cleanup(upstream.Close)

	var mu sync.Mutex
	var got []settled
	h := &Handler{
		cfg:       testSettings(maxSession),
		resolver:  fakeResolver{models: map[string]*domainmodel.ProviderModel{"gpt-realtime-2.1": realtimePM("gpt-realtime-2.1"), "gpt-transcribe": transcribePM("gpt-transcribe")}},
		upstreams: fakeUpstreams{base: upstream.URL + "/v1"},
		store:     realtimestore.NewMemory(),
		http:      upstream.Client(),
		perOrg:    map[string]int{},
		sessions:  map[*session]struct{}{},
		drain:     make(chan struct{}),
		owner:     "test",
		observe: func(tk *ticket, u settledUsage) {
			mu.Lock()
			defer mu.Unlock()
			s := settled{model: tk.model.key, u: u}
			e := tk.event(u)
			if e.RequestID != nil {
				s.requestID = *e.RequestID
			}
			if e.UpstreamRequestID != nil {
				s.upstreamRequestID = *e.UpstreamRequestID
			}
			got = append(got, s)
		},
	}
	up.h = h
	engine := gin.New()
	auth := func(next gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Set("X-Request-Id", "req_http_1") // what middleware.RequestID stamps
			contract.SetAppUser(c, &contract.AppUser{ID: 7})
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7}})
			next(c)
		}
	}
	engine.GET("/v1/realtime", auth(h.Connect))
	engine.POST("/v1/realtime/calls", auth(h.Calls))
	engine.POST("/v1/audio/speech", auth(h.Speech))
	engine.POST("/v1/realtime/calls/:callId/hangup", auth(h.Hangup))
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return up, "ws" + strings.TrimPrefix(srv.URL, "http"), func() []settled {
		mu.Lock()
		defer mu.Unlock()
		return append([]settled(nil), got...)
	}
}

func readEvent(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func readUntil(t *testing.T, conn *websocket.Conn, typ string) map[string]any {
	t.Helper()
	for i := 0; i < 50; i++ {
		if m := readEvent(t, conn); m["type"] == typ {
			return m
		}
	}
	t.Fatalf("no %s event", typ)
	return nil
}

func write(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	raw, _ := json.Marshal(v)
	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, raw))
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, 20*time.Millisecond)
}

func TestSession_AppliesControlsAndSettlesEachTurn(t *testing.T) {
	up, url, settlements := harness(t)
	conn, resp, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-realtime-2.1", //nolint:bodyclose // websocket.Dial owns the handshake body
		&websocket.DialOptions{Subprotocols: []string{"realtime"}})
	require.NoError(t, err)
	defer conn.CloseNow()
	require.Equal(t, "realtime", resp.Header.Get("Sec-WebSocket-Protocol"))

	// The provider key reached upstream; the session opened on the
	// provider's model id.
	require.Equal(t, "Bearer sk-provider", up.header.Get("Authorization"))
	require.Empty(t, up.header.Get("Openai-Beta"))

	// The client's first event is session.created, showing automatic
	// responses as the client's own default, while upstream was told none.
	created := readEvent(t, conn)
	require.Equal(t, "session.created", created["type"])
	td := created["session"].(map[string]any)["audio"].(map[string]any)["input"].(map[string]any)["turn_detection"].(map[string]any)
	require.Equal(t, true, td["create_response"])
	initial := up.frames("session.update")[0]["session"].(map[string]any)
	require.EqualValues(t, 1000, initial["max_output_tokens"])

	// A client update keeps the session's model, the cap, and core's VAD control.
	write(t, conn, map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime", "model": "gpt-other",
		"max_output_tokens": "inf", "audio": map[string]any{"input": map[string]any{
			"turn_detection": map[string]any{"type": "semantic_vad", "create_response": true},
			"transcription":  map[string]any{"model": "gpt-transcribe"}}}}})
	readUntil(t, conn, "session.updated")
	sent := up.frames("session.update")[1]["session"].(map[string]any)
	require.NotContains(t, sent, "model")
	require.EqualValues(t, 1000, sent["max_output_tokens"])
	sentTD := sent["audio"].(map[string]any)["input"].(map[string]any)["turn_detection"].(map[string]any)
	require.Equal(t, false, sentTD["create_response"])
	require.Equal(t, "semantic_vad", sentTD["type"])

	// A client response.create is capped and settled from its response.done.
	write(t, conn, map[string]any{"type": "response.create", "response": map[string]any{"max_output_tokens": 50000}})
	readUntil(t, conn, "response.done")
	creates := up.frames("response.create")
	require.Len(t, creates, 1)
	require.EqualValues(t, 1000, creates[0]["response"].(map[string]any)["max_output_tokens"])
	require.NotEmpty(t, creates[0]["event_id"])

	// A committed item: its transcription settles on the transcription
	// model, and the automatic response the client asked for is started by
	// core.
	write(t, conn, map[string]any{"type": "input_audio_buffer.append", "audio": strings.Repeat("A", 64000)})
	write(t, conn, map[string]any{"type": "input_audio_buffer.commit"})
	readUntil(t, conn, "conversation.item.input_audio_transcription.completed")
	eventually(t, func() bool { return len(up.frames("response.create")) == 2 })

	eventually(t, func() bool { return len(settlements()) == 3 })
	got := settlements()
	var turns, items int
	ids := map[string]bool{}
	for _, s := range got {
		ids[s.requestID] = true
		require.Equal(t, "req_http_1", s.upstreamRequestID, "the HTTP request id is kept beside the turn's own")
		switch s.model {
		case "gpt-realtime-2.1":
			turns++
			require.True(t, s.u.known)
			require.EqualValues(t, 21, s.u.turn.TextInput)
			require.EqualValues(t, 23, s.u.turn.AudioInput)
			require.EqualValues(t, 46, s.u.turn.TextOutput)
			require.EqualValues(t, 103, s.u.turn.AudioOutput)
		case "gpt-transcribe":
			items++
			require.True(t, s.u.known)
			require.EqualValues(t, 3, s.u.seconds)
		}
	}
	require.Equal(t, 2, turns)
	require.Equal(t, 1, items)
	// One upgrade request, three rows: each needs its own request id, or an
	// unpartitioned token_usage keeps only the first.
	require.Len(t, ids, 3)
	require.NotContains(t, ids, "")
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestSession_RefusesAnUnpricedTranscriptionModel(t *testing.T) {
	up, url, _ := harness(t)
	conn, _, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-realtime-2.1", nil) //nolint:bodyclose // websocket.Dial owns the handshake body
	require.NoError(t, err)
	defer conn.CloseNow()
	readEvent(t, conn)
	write(t, conn, map[string]any{"type": "session.update", "event_id": "evt_1", "session": map[string]any{"type": "realtime",
		"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"model": "gpt-unknown"}}}}})
	ev := readUntil(t, conn, "error")
	require.Equal(t, "model_not_found", ev["error"].(map[string]any)["code"])
	require.Len(t, up.frames("session.update"), 1, "the refused update must not reach upstream")
}

func TestConnect_RefusesBeforeUpgradingWhenTheModelIsUnknownOrNotAWebSocket(t *testing.T) {
	_, url, _ := harness(t)
	_, resp, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-nope", nil) //nolint:bodyclose // websocket.Dial owns the handshake body
	require.Error(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	httpURL := "http" + strings.TrimPrefix(url, "ws")
	plain, err := http.Get(httpURL + "/v1/realtime?model=gpt-realtime-2.1")
	require.NoError(t, err)
	defer plain.Body.Close()
	require.Equal(t, http.StatusUpgradeRequired, plain.StatusCode)
}

func TestCalls_CreatesTheCallWithControlsAndSettlesFromTheControlChannel(t *testing.T) {
	up, url, settlements := harness(t)
	httpURL := "http" + strings.TrimPrefix(url, "ws")
	resp, err := http.Post(httpURL+"/v1/realtime/calls?model=gpt-realtime-2.1", "application/sdp", strings.NewReader("v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n"))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, "/v1/realtime/calls/rtc_test", resp.Header.Get("Location"))

	up.mu.Lock()
	sess := up.callSession
	up.mu.Unlock()
	require.EqualValues(t, 1000, sess["max_output_tokens"])
	td := sess["audio"].(map[string]any)["input"].(map[string]any)["turn_detection"].(map[string]any)
	require.Equal(t, false, td["create_response"], "automatic responses are core's to start")

	// The browser's own turn, seen only on the control channel, is admitted
	// late and settled once.
	eventually(t, func() bool { return len(settlements()) == 1 })
	got := settlements()[0]
	require.True(t, got.u.known)
	require.EqualValues(t, 6, got.u.turn.AudioInput)
	require.EqualValues(t, 15, got.u.turn.AudioOutput)
}

func TestSession_ClosesAtItsMaximumDuration(t *testing.T) {
	_, url, _ := harnessWith(t, 700*time.Millisecond)
	conn, _, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-realtime-2.1", nil) //nolint:bodyclose // websocket.Dial owns the handshake body
	require.NoError(t, err)
	defer conn.CloseNow()
	readEvent(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			var ce websocket.CloseError
			require.ErrorAs(t, err, &ce)
			require.Equal(t, websocket.StatusNormalClosure, ce.Code)
			require.Equal(t, "session_expired", ce.Reason)
			return
		}
	}
}

func postCall(t *testing.T, url string, session map[string]any) *http.Response {
	t.Helper()
	var buf strings.Builder
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("sdp", "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n"))
	raw, _ := json.Marshal(session)
	require.NoError(t, w.WriteField("session", string(raw)))
	require.NoError(t, w.Close())
	resp, err := http.Post("http"+strings.TrimPrefix(url, "ws")+"/v1/realtime/calls", w.FormDataContentType(), strings.NewReader(buf.String()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// A call created with input transcription meters each transcribed item on
// the transcription model, bounded by the time the audio could have taken to
// arrive (WebRTC media core never sees).
func TestCalls_MetersInputTranscriptionOnTheCallsTranscriptionModel(t *testing.T) {
	up, url, settlements := harness(t)
	up.callScript = func(send func(v any), _ int) {
		time.Sleep(200 * time.Millisecond)
		send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_c"})
		send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_c",
			"transcript": "hi", "usage": map[string]any{"type": "duration", "seconds": 1}})
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1", //nolint:bodyclose // the post helper closes the body in t.Cleanup
		"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"model": "gpt-transcribe"}}}})
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	eventually(t, func() bool { return len(settlements()) == 1 })
	got := settlements()[0]
	require.Equal(t, "gpt-transcribe", got.model)
	require.True(t, got.u.known)
	require.EqualValues(t, 1, got.u.seconds)
}

// A transcription model the browser turns on over its data channel is
// metered when it is a priced catalog model and turned off when it is not.
func TestCalls_TracksTheBrowsersTranscriptionModel(t *testing.T) {
	up, url, settlements := harness(t)
	up.callScript = func(send func(v any), _ int) {
		time.Sleep(200 * time.Millisecond)
		updated := func(model string) map[string]any {
			return map[string]any{"type": "session.updated", "session": map[string]any{"type": "realtime", "max_output_tokens": 1000,
				"audio": map[string]any{"input": map[string]any{
					"turn_detection": map[string]any{"type": "server_vad", "create_response": false},
					"transcription":  map[string]any{"model": model}}}}}
		}
		send(updated("whisper-unpriced"))
		time.Sleep(200 * time.Millisecond)
		send(updated("gpt-transcribe"))
		time.Sleep(200 * time.Millisecond)
		send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_b"})
		send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_b",
			"usage": map[string]any{"type": "duration", "seconds": 1}})
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	eventually(t, func() bool { return len(settlements()) == 1 })
	require.Equal(t, "gpt-transcribe", settlements()[0].model)
	var off bool
	for _, f := range up.frames("session.update") {
		in := f["session"].(map[string]any)["audio"].(map[string]any)["input"].(map[string]any)
		if v, ok := in["transcription"]; ok && v == nil {
			off = true
		}
	}
	require.True(t, off, "an unpriced transcription model must be turned off")
}

// A replica draining hands a call over: the answer the user is hearing is
// not cancelled, and it is settled from its own response.done.
func TestCalls_HandingOverDoesNotCancelTheAnswerInFlight(t *testing.T) {
	up, url, settlements := harness(t)
	created := make(chan struct{})
	up.callScript = func(send func(v any), _ int) {
		time.Sleep(200 * time.Millisecond)
		send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_long", "status": "in_progress"}})
		close(created)
		time.Sleep(time.Second)
		send(callDone("resp_long"))
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	<-created
	time.Sleep(100 * time.Millisecond)
	up.h.Drain()

	eventually(t, func() bool { return len(settlements()) == 1 })
	require.True(t, settlements()[0].u.known, "settled from response.done, not cut short")
	require.Empty(t, up.frames("response.cancel"))
}

// While a call is handed over both replicas' control channels see the same
// events; the claim lets exactly one admit each response and commit.
func TestSession_ClaimsLetOneReplicaMeterEachEvent(t *testing.T) {
	up, _, settlements := harness(t)
	h := up.h
	model, _, problem := h.resolveModel(context.Background(), "gpt-realtime-2.1", "openai.realtime")
	require.Empty(t, problem)
	rec := callRecord{CallID: "rtc_claim", UserID: 7, Started: time.Now(), Expires: time.Now().Add(time.Minute)}
	replica := func(owner string) *session {
		m := &meter{c: requestFor(rec), userID: 7, sessionID: rec.CallID, turnKind: billingroute.ProducerRealtimeCallTurn, observe: h.observe}
		s := newSession(h, rec.CallID, m, typeRealtime, model, 1000)
		s.browserDriven = true
		s.claim = func(ctx context.Context, kind, id string) bool {
			won, err := h.store.SetNX(ctx, claimKeyPrefix+rec.CallID+":"+kind+":"+id, owner, time.Minute)
			return err == nil && won
		}
		return s
	}
	a, b := replica("a"), replica("b")
	created := mustJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_x"}})
	done := mustJSON(callDone("resp_x"))
	for _, s := range []*session{a, b} {
		s.fromUpstream(context.Background(), created)
	}
	for _, s := range []*session{a, b} {
		s.fromUpstream(context.Background(), done)
	}
	require.Len(t, settlements(), 1)
}

func TestConnect_RefusesATranscriptionSessionTheOrganizationCannotAfford(t *testing.T) {
	up, url, _ := harness(t)
	up.h.refuse = func(req creditgate.Request) error {
		return &creditgate.RefusalError{Refusal: &billingadmission.Refusal{HTTPStatus: http.StatusPaymentRequired, Code: "insufficient_credit"}}
	}
	_, resp, err := websocket.Dial(context.Background(), url+"/v1/realtime?intent=transcription", nil) //nolint:bodyclose // websocket.Dial owns the handshake body
	require.Error(t, err)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusPaymentRequired, resp.StatusCode)
	require.Empty(t, up.frames("session.update"), "nothing was dialled upstream")
}

// A settlement that arrives while Dispatch is still doing its bookkeeping
// waits for it instead of abandoning a turn the provider served.
func TestTicket_SettlementWaitsForADispatchInFlight(t *testing.T) {
	tk := &ticket{m: &meter{}}
	ch := make(chan struct{})
	tk.dispatching = ch
	got := make(chan bool, 1)
	go func() { got <- tk.awaitDispatch() }()
	select {
	case <-got:
		t.Fatal("awaitDispatch returned before Dispatch did")
	case <-time.After(50 * time.Millisecond):
	}
	tk.dispatched = true
	close(ch)
	require.True(t, <-got)
	require.False(t, (&ticket{m: &meter{}}).awaitDispatch(), "a ticket never dispatched")
}

// An unowned call whose model is no longer served is hung up, not forgotten
// while it runs on unmetered at the provider.
func TestSweep_HangsUpACallWhoseModelIsNoLongerServed(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	h.resolver = fakeResolver{models: map[string]*domainmodel.ProviderModel{},
		inactive: map[string]*domainmodel.ProviderModel{"gpt-old": realtimePM("gpt-old")}}
	require.NoError(t, h.saveCall(context.Background(), callRecord{CallID: "rtc_old", UserID: 7, Model: "gpt-old",
		Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	h.sweepOnce(context.Background())
	up.mu.Lock()
	hung := append([]string(nil), up.hungUp...)
	up.mu.Unlock()
	require.Equal(t, []string{"rtc_old"}, hung)
	_, found := h.loadCall(context.Background(), "rtc_old")
	require.False(t, found, "the record goes once the call is hung up")
}

// A client naming an input rate cannot shrink the seconds its audio is
// admitted for: the bound uses the rate upstream decodes at.
func TestSession_AClientRateCannotShrinkTheTranscriptionBound(t *testing.T) {
	up, url, _ := harness(t)
	var mu sync.Mutex
	var admitted []int64
	up.h.refuse = func(req creditgate.Request) error {
		if req.Dialect == "openai.transcription" {
			mu.Lock()
			admitted = append(admitted, req.Units.AudioInputSeconds)
			mu.Unlock()
		}
		return nil
	}
	conn, _, err := websocket.Dial(context.Background(), url+"/v1/realtime?model=gpt-realtime-2.1", nil) //nolint:bodyclose // websocket.Dial owns the handshake body
	require.NoError(t, err)
	defer conn.CloseNow()
	readEvent(t, conn)
	write(t, conn, map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime",
		"audio": map[string]any{"input": map[string]any{"turn_detection": nil, "transcription": map[string]any{"model": "gpt-transcribe"}}}}})
	readUntil(t, conn, "session.updated")
	// Upstream refuses this rate: no session.updated reports it.
	write(t, conn, map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime",
		"audio": map[string]any{"input": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 1e9}}}}})
	readUntil(t, conn, "error")
	// Five seconds of 24 kHz 16-bit PCM, base64: 240000 bytes.
	write(t, conn, map[string]any{"type": "input_audio_buffer.append", "audio": strings.Repeat("A", 320000)})
	write(t, conn, map[string]any{"type": "input_audio_buffer.commit"})
	readUntil(t, conn, "conversation.item.input_audio_transcription.completed")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []int64{6}, admitted)
}

func (f *fakeOpenAI) hung() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hungUp...)
}

// A call whose next turn billing refuses is hung up, or the browser would go
// on being served with nothing metered.
func TestCalls_ARefusedTurnHangsUpTheCall(t *testing.T) {
	up, url, _ := harness(t)
	var admissions int
	var mu sync.Mutex
	up.h.refuse = func(creditgate.Request) error {
		mu.Lock()
		defer mu.Unlock()
		if admissions++; admissions > 1 { // the connect-time probe passes
			return &creditgate.RefusalError{Refusal: &billingadmission.Refusal{HTTPStatus: http.StatusPaymentRequired, Code: "insufficient_credit"}}
		}
		return nil
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { return len(up.hung()) == 1 })
	eventually(t, func() bool { _, found := up.h.loadCall(context.Background(), "rtc_test"); return !found })
}

// A control channel that drops is attached again: the call outlives its
// sideband, and the second channel goes on metering it.
func TestCalls_ADroppedControlChannelIsAttachedAgain(t *testing.T) {
	up, url, _ := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), _ int) { time.Sleep(100 * time.Millisecond) }
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { up.mu.Lock(); defer up.mu.Unlock(); return up.attaches == 2 })
	_, found := up.h.loadCall(context.Background(), "rtc_test")
	require.True(t, found)
	require.Empty(t, up.hung())
}

// A dropped channel whose call has ended is answered 404 on re-attach: the
// call is hung up (a no-op at the provider) and forgotten.
func TestCalls_AnEndedCallIsForgottenWhenItsChannelDrops(t *testing.T) {
	up, url, _ := harness(t)
	up.dropFirst, up.goneAfterDrop = true, true
	up.callScript = func(send func(v any), _ int) { time.Sleep(100 * time.Millisecond) }
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { _, found := up.h.loadCall(context.Background(), "rtc_test"); return !found })
}

// A lookup that fails is not an answer: the sweeper leaves the call for a
// later sweep instead of hanging up a call that may well be servable.
func TestSweep_ATransientLookupErrorDoesNotHangUp(t *testing.T) {
	up, _, _ := harness(t)
	up.h.resolver = fakeResolver{fail: true}
	require.NoError(t, up.h.saveCall(context.Background(), callRecord{CallID: "rtc_live", UserID: 7, Model: "gpt-realtime-2.1",
		Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	up.h.sweepOnce(context.Background())
	require.Empty(t, up.hung())
	_, found := up.h.loadCall(context.Background(), "rtc_live")
	require.True(t, found)
	leased, _, _ := up.h.store.Get(context.Background(), leaseKeyPrefix+"rtc_live")
	require.Empty(t, leased, "the lease is released for the next sweep")
}

// The caller can end a call whose model was deactivated mid-call.
func TestHangup_EndsACallWhoseModelIsNoLongerServed(t *testing.T) {
	up, url, _ := harness(t)
	up.h.resolver = fakeResolver{models: map[string]*domainmodel.ProviderModel{},
		inactive: map[string]*domainmodel.ProviderModel{"gpt-old": realtimePM("gpt-old")}}
	require.NoError(t, up.h.saveCall(context.Background(), callRecord{CallID: "rtc_old", UserID: 7, Model: "gpt-old",
		Started: time.Now(), Expires: time.Now().Add(time.Minute)}))
	resp, err := http.Post("http"+strings.TrimPrefix(url, "ws")+"/v1/realtime/calls/rtc_old/hangup", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"rtc_old"}, up.hung())
}

// Each attach holds the lease under its own token, so a control channel that
// ended cannot release the lease of the attach that followed it on the same
// replica (seen live: the sweeper adopted a dropped call during the
// re-attach pause, the dropped channel's deferred release freed that lease,
// and the next sweep attached a second channel).
func TestLease_AnEndedAttachCannotReleaseItsSuccessorsLease(t *testing.T) {
	up, _, _ := harness(t)
	h, ctx := up.h, context.Background()
	key := leaseKeyPrefix + "rtc_lease"
	first := h.leaseHolder()
	ok, err := h.store.SetNX(ctx, key, first, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, h.store.Release(ctx, key, first))
	second := h.leaseHolder()
	ok, err = h.store.SetNX(ctx, key, second, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, h.store.Release(ctx, key, first))
	holder, found, err := h.store.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, second, holder)
}

// While a dropped channel re-attaches, sweeps racing it never put a second
// control channel on the call.
func TestCalls_ReattachingAndSweepingNeverDoubleAttach(t *testing.T) {
	up, url, _ := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), _ int) { time.Sleep(100 * time.Millisecond) }
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		up.h.sweepOnce(context.Background())
		time.Sleep(20 * time.Millisecond)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	require.Equal(t, 2, up.attaches, "one attach, then exactly one re-attach")
}

// A turn in flight when the control channel drops keeps its ticket: the
// re-attached channel delivers its response.done, which settles it with its
// real usage, once.
func TestCalls_ATurnInFlightAcrossADropSettlesFromTheNewChannel(t *testing.T) {
	up, url, settlements := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), attach int) {
		time.Sleep(100 * time.Millisecond)
		if attach == 1 {
			send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_across", "status": "in_progress"}})
			time.Sleep(100 * time.Millisecond)
			return // the channel drops here
		}
		send(callDone("resp_across"))
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { return len(settlements()) == 1 })
	time.Sleep(200 * time.Millisecond)
	got := settlements()
	require.Len(t, got, 1)
	require.True(t, got[0].u.known, "settled with the usage the new channel reported")
	require.EqualValues(t, 15, got[0].u.turn.AudioOutput)
}

// An attach that fails for any reason but "no such call" is retried, and the
// call is never hung up for it.
func TestCalls_ATransientAttachFailureIsRetriedNotHungUp(t *testing.T) {
	up, url, _ := harness(t)
	up.dropFirst = true
	up.attachStatus = map[int]int{2: http.StatusBadGateway, 3: http.StatusServiceUnavailable}
	up.callScript = func(send func(v any), _ int) { time.Sleep(100 * time.Millisecond) }
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { up.mu.Lock(); defer up.mu.Unlock(); return up.attaches == 4 })
	require.Empty(t, up.hung())
	_, found := up.h.loadCall(context.Background(), "rtc_test")
	require.True(t, found)
}

// maxReattach bounds failures in a row: a call whose channel has dropped
// and come back more times than that still survives its next failed attach.
func TestCalls_ReattachFailuresAreCountedInARow(t *testing.T) {
	up, url, _ := harness(t)
	drops := maxReattach + 1
	up.callScript = func(send func(v any), attach int) { time.Sleep(50 * time.Millisecond) }
	up.dropEvery = drops // the first drops+1 attaches each drop
	up.attachStatus = map[int]int{drops + 2: http.StatusBadGateway}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Eventually(t, func() bool { up.mu.Lock(); defer up.mu.Unlock(); return up.attaches == drops+3 },
		time.Duration(drops+6)*time.Second, 50*time.Millisecond, "the attach after the failure still happens")
	require.Empty(t, up.hung())
}

// A browser turn that starts while the control channel is being re-attached
// has its response.created reach no channel; its response.done on the new
// channel admits and settles it, once.
func TestCalls_ATurnStartedInTheReattachGapIsStillMetered(t *testing.T) {
	up, url, settlements := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), attach int) {
		time.Sleep(100 * time.Millisecond)
		if attach == 2 {
			send(callDone("resp_gap"))
			send(callDone("resp_gap")) // a duplicate is not settled twice
		}
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { return len(settlements()) == 1 })
	time.Sleep(200 * time.Millisecond)
	got := settlements()
	require.Len(t, got, 1)
	require.True(t, got[0].u.known)
}

// A turn carried over a re-attach whose response.done went to no channel is
// released after carriedWait, not held until the call ends.
func TestCalls_ACarriedTurnTheNewChannelNeverReportsIsReleased(t *testing.T) {
	old := carriedWait
	carriedWait = 300 * time.Millisecond
	t.Cleanup(func() { carriedWait = old })
	up, url, settlements := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), attach int) {
		time.Sleep(100 * time.Millisecond)
		if attach == 1 {
			send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_lost", "status": "in_progress"}})
			time.Sleep(100 * time.Millisecond)
		}
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { return len(settlements()) == 1 })
	got := settlements()[0]
	require.False(t, got.u.known)
	require.Equal(t, "unreported_after_reattach", got.u.reason)
	_, found := up.h.loadCall(context.Background(), "rtc_test")
	require.True(t, found, "the call goes on")
}

// A carried turn released unreported that does report later — a long turn —
// is settled from its usage rather than lost.
func TestCalls_ACarriedTurnReportingAfterItsReleaseIsStillBilled(t *testing.T) {
	old := carriedWait
	carriedWait = 300 * time.Millisecond
	t.Cleanup(func() { carriedWait = old })
	up, url, settlements := harness(t)
	up.dropFirst = true
	up.callScript = func(send func(v any), attach int) {
		time.Sleep(100 * time.Millisecond)
		if attach == 1 {
			send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_long", "status": "in_progress"}})
			time.Sleep(100 * time.Millisecond)
			return
		}
		time.Sleep(800 * time.Millisecond) // past carriedWait
		send(callDone("resp_long"))
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { return len(settlements()) == 2 })
	got := settlements()
	require.False(t, got[0].u.known, "released unreported")
	require.True(t, got[1].u.known, "then billed from its own response.done")
}

// A turn one replica settled unreported (its channel was lost, or it gave
// up re-attaching) that reports on another replica's channel is billed
// there, once.
func TestSession_AReleasedTurnIsBilledByTheReplicaThatSeesItReport(t *testing.T) {
	up, _, settlements := harness(t)
	h := up.h
	model, _, problem := h.resolveModel(context.Background(), "gpt-realtime-2.1", "openai.realtime")
	require.Empty(t, problem)
	rec := callRecord{CallID: "rtc_rel", UserID: 7, Started: time.Now(), Expires: time.Now().Add(time.Minute)}
	replica := func(owner string) *session {
		m := &meter{c: requestFor(rec), userID: 7, sessionID: rec.CallID, turnKind: billingroute.ProducerRealtimeCallTurn, observe: h.observe}
		s := newSession(h, rec.CallID, m, typeRealtime, model, 1000)
		s.browserDriven = true
		key := func(kind, id string) string { return claimKeyPrefix + rec.CallID + ":" + kind + ":" + id }
		s.claim = func(ctx context.Context, kind, id string) bool {
			won, err := h.store.SetNX(ctx, key(kind, id), owner, time.Minute)
			return err == nil && won
		}
		s.release = func(ctx context.Context, kind, id string) {
			_ = h.store.Set(ctx, key(kind, id), releasedClaim, time.Minute)
		}
		s.reclaim = func(ctx context.Context, kind, id string) bool {
			won, err := h.store.Swap(ctx, key(kind, id), releasedClaim, owner, time.Minute)
			return err == nil && won
		}
		return s
	}
	a, b := replica("a"), replica("b")
	ctx := context.Background()
	a.fromUpstream(ctx, mustJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_r"}}))
	a.drain(ctx, false, false) // a gives the call up before the turn reports
	done := mustJSON(callDone("resp_r"))
	b.fromUpstream(ctx, done)
	b.fromUpstream(ctx, done)
	got := settlements()
	require.Len(t, got, 2)
	require.False(t, got[0].u.known, "a released it unreported")
	require.True(t, got[1].u.known, "b billed it from its report, once")
}

// A report that arrives while its turn is being released on this replica
// (between the ticket leaving the maps and the release mark being written)
// is billed here, and the mark is then not written, so no replica bills it
// again.
func TestSession_AReportDuringItsOwnReleaseIsBilledOnce(t *testing.T) {
	up, _, settlements := harness(t)
	h := up.h
	model, _, problem := h.resolveModel(context.Background(), "gpt-realtime-2.1", "openai.realtime")
	require.Empty(t, problem)
	rec := callRecord{CallID: "rtc_win", UserID: 7, Started: time.Now(), Expires: time.Now().Add(time.Minute)}
	m := &meter{c: requestFor(rec), userID: 7, sessionID: rec.CallID, turnKind: billingroute.ProducerRealtimeCallTurn, observe: h.observe}
	s := newSession(h, rec.CallID, m, typeRealtime, model, 1000)
	s.browserDriven = true
	key := func(kind, id string) string { return claimKeyPrefix + rec.CallID + ":" + kind + ":" + id }
	s.claim = func(ctx context.Context, kind, id string) bool {
		won, err := h.store.SetNX(ctx, key(kind, id), "a", time.Minute)
		return err == nil && won
	}
	var released []string
	s.release = func(ctx context.Context, kind, id string) { released = append(released, kind+":"+id) }
	s.reclaim = func(ctx context.Context, kind, id string) bool { return false }
	ctx := context.Background()
	s.fromUpstream(ctx, mustJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_w"}}))

	// Take the ticket out as drain does, then let the report land before
	// settleReleased runs.
	s.mu.Lock()
	left := map[string]*ticket{"response:resp_w": s.byResponse["resp_w"]}
	delete(s.byResponse, "resp_w")
	s.releasingLocked(left)
	s.mu.Unlock()
	s.fromUpstream(ctx, mustJSON(callDone("resp_w")))
	s.settleReleased(ctx, left, "session_closed_before_usage")

	var known int
	for _, g := range settlements() {
		if g.u.known {
			known++
		}
	}
	require.Equal(t, 1, known, "the report was billed")
	require.Empty(t, released, "and no release mark invites a second bill")
}

// A browser's response.create goes straight to the provider, so a turn it
// starts with a larger max_output_tokens (or "inf") than core's cap is
// admitted at that figure, up to the model's limit — not at core's cap.
func TestCalls_ABrowserTurnIsAdmittedAtItsOwnOutputLimit(t *testing.T) {
	up, url, _ := harness(t)
	var mu sync.Mutex
	var admitted []int64
	up.h.refuse = func(req creditgate.Request) error {
		if req.Units.MaxOutputTokens != nil {
			mu.Lock()
			admitted = append(admitted, *req.Units.MaxOutputTokens)
			mu.Unlock()
		}
		return nil
	}
	up.callScript = func(send func(v any), _ int) {
		time.Sleep(100 * time.Millisecond)
		send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_big", "max_output_tokens": 3000}})
		send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_inf", "max_output_tokens": "inf"}})
		send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_small", "max_output_tokens": 10}})
	}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(admitted) == 4 })
	mu.Lock()
	defer mu.Unlock()
	// admitted[0] is the connect-time probe at core's cap (1000, + slack).
	require.EqualValues(t, 3000+outputSlack, admitted[1])
	require.EqualValues(t, realtimeOutputMax+outputSlack, admitted[2], `"inf" is the model's limit`)
	require.EqualValues(t, 1000+outputSlack, admitted[3], "a smaller figure is still admitted at the session cap")
}

// Callers without an organization each have their own cap rather than all
// sharing one.
func TestCap_CallersWithoutAnOrganizationDoNotShareOneBucket(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	h.cfg.maxPerOrg = 1
	org := uint(3)
	require.NotEqual(t, capKey(nil, 1), capKey(nil, 2))
	require.Equal(t, capKey(&org, 1), capKey(&org, 2))
	ctx := context.Background()
	_, ok, err := h.reserveCallSlot(ctx, capKey(nil, 1), time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, _ = h.reserveCallSlot(ctx, capKey(nil, 1), time.Minute)
	require.False(t, ok, "user 1 is at its cap")
	_, ok, _ = h.reserveCallSlot(ctx, capKey(nil, 2), time.Minute)
	require.True(t, ok, "user 2 is not")
	leave, ok := h.enter(capKey(nil, 2))
	require.True(t, ok)
	_, ok = h.enter(capKey(nil, 2))
	require.False(t, ok)
	_, ok = h.enter(capKey(nil, 3))
	require.True(t, ok)
	leave()
}

// Offers racing on any number of replicas cannot all pass the cap: each
// takes a slot with one SetNX.
func TestCallSlots_ConcurrentOffersCannotExceedTheCap(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	h.cfg.maxPerOrg = 5
	org := uint(9)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var slots []string
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if slot, ok, err := h.reserveCallSlot(context.Background(), capKey(&org, 1), time.Minute); err == nil && ok {
				mu.Lock()
				slots = append(slots, slot)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require.Len(t, slots, 5)
	h.freeSlot(context.Background(), slots[0])
	_, ok, _ := h.reserveCallSlot(context.Background(), capKey(&org, 1), time.Minute)
	require.True(t, ok, "a freed slot is taken again")
}

type failingStore struct{ realtimestore.Store }

func (failingStore) SetNX(context.Context, string, string, time.Duration) (bool, error) {
	return false, errors.New("store unavailable")
}

// A store that cannot say whether a slot is free places no call: it could
// not be recorded, so it could not be metered.
func TestCallSlots_AStoreErrorPlacesNoCall(t *testing.T) {
	up, url, _ := harness(t)
	up.h.store = failingStore{realtimestore.NewMemory()}
	resp := postCall(t, url, map[string]any{"type": "realtime", "model": "gpt-realtime-2.1"}) //nolint:bodyclose // the post helper closes the body in t.Cleanup
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	up.mu.Lock()
	defer up.mu.Unlock()
	require.Nil(t, up.callSession, "no offer went upstream")
}

// A VAD commit can leave audio after its end in the buffer: the next item is
// bounded from the VAD's audio_end_ms, not from the moment of the commit.
func TestSession_AudioLeftAfterAVADCommitCountsForTheNextItem(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	var admitted []int64
	h.refuse = func(req creditgate.Request) error {
		if req.Dialect == "openai.transcription" {
			admitted = append(admitted, req.Units.AudioInputSeconds)
		}
		return nil
	}
	model, _, _ := h.resolveModel(context.Background(), "gpt-realtime-2.1", "openai.realtime")
	tm, problem := h.resolveTranscriptionModel(context.Background(), "gpt-transcribe")
	require.Empty(t, problem)
	m := &meter{c: requestFor(callRecord{}), userID: 7, sessionID: "sess", turnKind: billingroute.ProducerRealtimeTurn, refuse: h.refuse}
	s := newSession(h, "sess", m, typeRealtime, model, 1000)
	s.transcription, s.wantAuto = &tm, false
	s.audioTotal = 10 // one long append holding several utterances
	ctx := context.Background()
	for i, end := range []float64{3000, 6000} {
		s.fromUpstream(ctx, mustJSON(map[string]any{"type": "input_audio_buffer.speech_stopped", "audio_end_ms": end}))
		s.fromUpstream(ctx, mustJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": fmt.Sprintf("item_%d", i)}))
	}
	// Each bound runs from the previous commit point to the end of the
	// audio appended: 0-10 s, then 3-10 s.
	require.Equal(t, []int64{11, 8}, admitted)
}

// A client secret that reaches core without the gateway's tkrt_ mark (from
// inside the network) is used up and refused, so it never opens a session
// without its single-use, model-bound record; an ordinary credential passes.
func TestEphemeral_ASecretWithoutTheGatewayMarkIsRefused(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	ctx := context.Background()
	call := func(token string) (*httptest.ResponseRecorder, bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime?model=gpt-realtime-2.1", nil)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{DelegatedToken: token})
		_, ok := h.consumeEphemeral(c, 7)
		return w, ok
	}
	require.NoError(t, h.store.Set(ctx, tokenKey("secret-jwt"), `{"user_id":7,"model":"gpt-realtime-2.1"}`, time.Minute))
	w, ok := call("secret-jwt")
	require.False(t, ok)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	_, found, _ := h.store.Get(ctx, tokenKey("secret-jwt"))
	require.False(t, found, "the secret is used up")

	_, ok = call("an-ordinary-delegation-jwt")
	require.True(t, ok)
}

// With the store unreachable, a channel handing its call over claims nothing
// (the other channel sees the same events), and a lone channel still meters.
func TestClaim_AStoreErrorClaimsOnlyOnTheChannelNotHandingOver(t *testing.T) {
	up, _, _ := harness(t)
	h := up.h
	h.store = failingStore{realtimestore.NewMemory()}
	s := newSession(h, "rtc", &meter{}, typeRealtime, pricedModel{}, 1000)
	claim := h.claimFor(s, func(kind, id string) string { return kind + id }, time.Minute)
	require.True(t, claim(context.Background(), "response", "r1"), "a lone channel meters it")
	s.closing.Store(true)
	require.False(t, claim(context.Background(), "response", "r2"), "a channel handing over leaves it")
}
