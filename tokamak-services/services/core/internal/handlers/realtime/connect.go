package realtime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
)

// Connect handles GET /v1/realtime: a realtime session over WebSocket.
// @Summary Open a realtime session (WebSocket)
// @Description Upgrades to a WebSocket that speaks the OpenAI Realtime GA protocol. `model` names a catalog realtime model; `intent=transcription` opens a transcription-only session instead. Authenticate with `Authorization: Bearer <api key>` or, from a browser, the subprotocols `realtime` and `openai-insecure-api-key.<tkrt_ token from /v1/realtime/client_secrets>`. Every turn is admitted and settled on its own; a turn billing refuses ends the session with an `error` event (`insufficient_quota`) and close code 1008. Sessions close after 15 minutes by default.
// @Tags Realtime API
// @Security BearerAuth
// @Param model query string false "Catalog realtime model, e.g. gpt-realtime-2.1"
// @Param intent query string false "transcription for a transcription-only session"
// @Success 101 {string} string "Switching Protocols"
// @Failure 400 {object} ErrorResponse "Missing or unsupported model"
// @Failure 402 {object} ErrorResponse "The organization cannot afford a turn"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Failure 426 {object} ErrorResponse "Not a WebSocket upgrade"
// @Router /v1/realtime [get]
func (h *Handler) Connect(c *gin.Context) {
	if !h.conf().enabled {
		writeError(c, http.StatusNotFound, "realtime is not enabled on this deployment", "not_found")
		return
	}
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	if !strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
		writeError(c, http.StatusUpgradeRequired, "GET /v1/realtime is a WebSocket endpoint; send an Upgrade: websocket request", "websocket_required")
		return
	}
	binding, ok := h.consumeEphemeral(c, user.ID)
	if !ok {
		return
	}
	intent := strings.TrimSpace(c.Query("intent"))
	kind := typeRealtime
	if intent == typeTranscription {
		kind = typeTranscription
	} else if intent != "" {
		writeError(c, http.StatusBadRequest, "intent must be transcription or absent", "invalid_value")
		return
	}
	modelName := strings.TrimSpace(c.Query("model"))
	if binding != nil {
		if modelName != "" && !h.sameModel(c.Request.Context(), modelName, binding.Model) {
			writeError(c, http.StatusBadRequest, "Model \""+modelName+"\" does not match the realtime token model.", "invalid_model")
			return
		}
		modelName = binding.Model
	}

	sessionID := "sess_tk_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	m := h.newMeter(c, user.ID, billingroute.ProducerRealtimeTurn, sessionID)
	if m.orgID != nil && h.guardrailRefusal(c, *m.orgID) {
		return
	}
	var model pricedModel
	var provider *domainmodel.Provider
	query := url.Values{}
	if kind == typeRealtime {
		var status int
		var problem string
		model, status, problem = h.resolveModel(c.Request.Context(), modelName, billingceiling.DialectRealtime)
		if problem != "" {
			noteUnknown(c, status, modelName)
			writeError(c, status, problem, "model_not_found")
			return
		}
		if !h.probe(c, m, model) {
			return
		}
		query.Set("model", model.upstream)
		provider = model.provider
	} else {
		// A transcription session bills only its transcribed items; it is
		// probed for one item on the model it would most likely use.
		tm, found := h.transcriptionDefault(c.Request.Context())
		if !found {
			writeError(c, http.StatusServiceUnavailable, "no realtime provider is configured", "service_unavailable")
			return
		}
		if !h.probeTranscription(c, m, tm) {
			return
		}
		provider = tm.provider
		query.Set("intent", typeTranscription)
	}
	leave, ok := h.enter(capKey(m.orgID, user.ID))
	if !ok {
		writeError(c, http.StatusTooManyRequests, "the organization has reached its concurrent realtime session limit", "session_limit_reached")
		return
	}
	defer leave()

	// The session outlives the HTTP request's own lifecycle once upgraded;
	// it is bound to the client socket, the drain signal and its limits.
	ctx := context.WithoutCancel(c.Request.Context())
	upstream, created, err := h.dial(ctx, provider, query)
	if err != nil {
		writeUpstreamRefusal(c, err)
		return
	}
	s := newSession(h, sessionID, m, kind, model, model.outputCap(h.conf().maxOutput))
	s.upstream = upstream
	updated, err := s.handshake(ctx)
	if err != nil {
		_ = upstream.CloseNow()
		writeUpstreamRefusal(c, err)
		return
	}
	if binding != nil && len(binding.Session) > 0 {
		// The session the client secret was minted with is applied as the
		// first client update, under the same controls.
		frame := mustJSON(map[string]any{"type": "session.update", "session": json.RawMessage(binding.Session)})
		if out, problem := s.controlSessionUpdate(ctx, frame); problem == nil {
			_ = s.writeUpstream(ctx, out)
		}
	}

	client, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
		Subprotocols:       []string{"realtime"},
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true, // token auth, no cookies: an Origin check protects nothing here
	})
	if err != nil {
		_ = upstream.CloseNow()
		log.Warn().Err(err).Msg("[realtime] client upgrade failed")
		return
	}
	client.SetReadLimit(maxFrameBytes)
	s.client = client
	h.track(s, true)
	defer h.track(s, false)

	// The client's first event is session.created with the session as it
	// stands after core's controls, shown with the client's own choices.
	_ = created
	s.writeClient(ctx, s.presented(updated, "session.created"))
	h.relay(ctx, s)
}

// transcriptionDefault is the first priced transcription model: a
// transcription-only session dials its provider (an OpenAI-shaped provider by
// construction) before the client names a model, and is probed on it.
func (h *Handler) transcriptionDefault(ctx context.Context) (pricedModel, bool) {
	names := transcriptionDefaults
	if configured := h.conf().transcriptionModel; configured != "" {
		names = append([]string{configured}, names...)
	}
	for _, name := range names {
		if m, _, problem := h.resolveModel(ctx, name, billingceiling.DialectTranscription); problem == "" {
			return m, true
		}
	}
	return pricedModel{}, false
}

// transcriptionDefaults are tried, in order, to find the provider of a
// transcription-only session.
var transcriptionDefaults = []string{"gpt-live-transcribe", "gpt-realtime-whisper", "gpt-transcribe"}

// relay runs both directions until either side ends the session, then drains.
func (h *Handler) relay(ctx context.Context, s *session) {
	upstreamClosed := make(chan struct{})
	go func() {
		defer close(upstreamClosed)
		for {
			_, raw, err := s.upstream.Read(ctx)
			if err != nil {
				code := websocket.CloseStatus(err)
				if code == -1 {
					code = websocket.StatusGoingAway
				}
				s.end(code, "upstream closed")
				return
			}
			s.touch()
			s.fromUpstream(ctx, raw)
		}
	}()
	go func() {
		for {
			typ, raw, err := s.client.Read(ctx)
			if err != nil {
				s.end(websocket.StatusNormalClosure, "client closed")
				return
			}
			s.touch()
			if typ != websocket.MessageText {
				s.writeClient(ctx, errorEvent("invalid_request_error", "invalid_event", "realtime events are JSON text frames", "", ""))
				continue
			}
			if s.closing.Load() {
				continue
			}
			if err := s.fromClient(ctx, raw); err != nil {
				s.end(websocket.StatusGoingAway, "upstream write failed")
				return
			}
		}
	}()
	go s.watch(ctx, h.conf().maxSession, h.conf().idle, h.drain)
	go h.keepalive(ctx, s)

	<-s.done
	s.closing.Store(true)
	upstreamOpen := true
	select {
	case <-upstreamClosed:
		upstreamOpen = false
	default:
	}
	s.drain(ctx, upstreamOpen, true)
	reason := s.closeReason()
	_ = s.upstream.Close(websocket.StatusNormalClosure, "")
	<-upstreamClosed
	_ = s.client.Close(reason.code, reason.text)
}

// keepalive pings the client so an idle edge does not cut a quiet session.
func (h *Handler) keepalive(ctx context.Context, s *session) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			err := s.client.Ping(pctx)
			cancel()
			if err != nil {
				s.end(websocket.StatusGoingAway, "client stopped answering pings")
				return
			}
		}
	}
}

func (h *Handler) track(s *session, open bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if open {
		h.sessions[s] = struct{}{}
	} else {
		delete(h.sessions, s)
	}
}

// clientSecretRequest is OpenAI's POST /v1/realtime/client_secrets body.
type clientSecretRequest struct {
	ExpiresAfter *struct {
		Anchor  string `json:"anchor"`
		Seconds int    `json:"seconds"`
	} `json:"expires_after"`
	Session json.RawMessage `json:"session"`
}

// ClientSecretResponse is OpenAI's client secret object.
type ClientSecretResponse struct {
	Value     string          `json:"value"`
	ExpiresAt int64           `json:"expires_at"`
	Session   json.RawMessage `json:"session"`
}

// ClientSecrets handles POST /v1/realtime/client_secrets.
// @Summary Create a realtime client secret
// @Description Mints a Tokamak ephemeral token (`tkrt_…`) for a browser to open one realtime session (WebSocket subprotocol `openai-insecure-api-key.<token>`) or one WebRTC call (`Authorization: Bearer <token>` on POST /v1/realtime/calls). The token is single use, bound to the caller and to `session.model`, and expires after at most 60 seconds. No upstream secret is minted or returned.
// @Tags Realtime API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body object true "OpenAI client secret request: {session: {type, model, …}, expires_after?}"
// @Success 200 {object} ClientSecretResponse
// @Failure 400 {object} ErrorResponse "Missing or unsupported model"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Router /v1/realtime/client_secrets [post]
func (h *Handler) ClientSecrets(c *gin.Context) {
	if !h.conf().enabled {
		writeError(c, http.StatusNotFound, "realtime is not enabled on this deployment", "not_found")
		return
	}
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	if c.GetHeader(EphemeralHeader) != "" {
		writeError(c, http.StatusForbidden, "an ephemeral token cannot mint another", "permission_error")
		return
	}
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.DelegatedToken == "" {
		writeError(c, http.StatusServiceUnavailable, "client secrets need the gateway's delegated credential", "service_unavailable")
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		writeError(c, http.StatusBadRequest, "request body could not be read", "invalid_request")
		return
	}
	var req clientSecretRequest
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(c, http.StatusBadRequest, "request body must be a JSON object", "invalid_json")
			return
		}
	}
	var sess struct {
		Type  string `json:"type"`
		Model string `json:"model"`
	}
	if len(req.Session) > 0 {
		_ = json.Unmarshal(req.Session, &sess)
	}
	if sess.Type != "" && sess.Type != typeRealtime {
		writeError(c, http.StatusBadRequest, "only realtime sessions can be minted a client secret", "invalid_value")
		return
	}
	model, status, problem := h.resolveModel(c.Request.Context(), sess.Model, billingceiling.DialectRealtime)
	if problem != "" {
		noteUnknown(c, status, sess.Model)
		writeError(c, status, problem, "model_not_found")
		return
	}
	expires, ok := jwtExpiry(ar.DelegatedToken)
	if !ok {
		writeError(c, http.StatusServiceUnavailable, "the delegated credential carries no expiry", "service_unavailable")
		return
	}
	if req.ExpiresAfter != nil && req.ExpiresAfter.Seconds > 0 {
		if asked := time.Now().Add(time.Duration(req.ExpiresAfter.Seconds) * time.Second); asked.Before(expires) {
			expires = asked
		}
	}
	ttl := time.Until(expires)
	if ttl <= time.Second {
		writeError(c, http.StatusServiceUnavailable, "the delegated credential is about to expire; retry", "service_unavailable")
		return
	}
	binding, _ := json.Marshal(tokenBinding{UserID: user.ID, Model: model.key, Session: req.Session})
	if err := h.store.Set(c.Request.Context(), tokenKey(ar.DelegatedToken), string(binding), ttl); err != nil {
		writeError(c, http.StatusServiceUnavailable, "client secrets are unavailable; retry shortly", "service_unavailable")
		return
	}
	shown := req.Session
	if len(shown) == 0 {
		shown = mustJSON(map[string]any{"type": typeRealtime, "model": model.key})
	}
	c.JSON(http.StatusOK, ClientSecretResponse{Value: TokenPrefix + ar.DelegatedToken, ExpiresAt: expires.Unix(), Session: shown})
}
