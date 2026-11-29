// Package realtime serves the OpenAI Realtime API: sessions over WebSocket
// (GET /v1/realtime), ephemeral client secrets for browsers
// (POST /v1/realtime/client_secrets) and WebRTC calls
// (POST /v1/realtime/calls, …/hangup).
//
// Core terminates every session. A WebSocket session is relayed frame by
// frame between the client and the provider; a WebRTC call's media flows
// between the browser and the provider while core holds the call's control
// channel. Either way core reads every turn's response.done and every
// transcribed item's usage, and each is its own billing attempt: admitted
// before it starts (core turns automatic responses off upstream and creates
// them itself), settled from its own usage, never re-settled at session end.
//
// Frames are OpenAI's GA events, relayed as sent, with the controls core
// must apply: the session keeps the model it was opened for, every response
// is capped at the configured output bound, automatic responses are core's
// to start, and a transcription model must be a priced catalog model.
package realtime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/guardrail"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/creditgate"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	"tokamak/core/internal/infra/realtimestore"
)

// EphemeralHeader is set by the gateway, and only by the gateway, on a
// request it authenticated with a Tokamak ephemeral token (tkrt_…) rather
// than a credential auth resolved. The gateway strips any client-supplied
// copy. Core then requires the token's record: single use, bound to a model.
const EphemeralHeader = "X-Tokamak-Realtime-Ephemeral"

// TokenPrefix marks a Tokamak ephemeral realtime token.
const TokenPrefix = "tkrt_"

const (
	tokenKeyPrefix = "realtime:token:"
	// handshakeTimeout bounds the upstream dial and its first event.
	handshakeTimeout = 15 * time.Second
	maxFrameBytes    = 16 << 20
)

type resolver interface {
	// SelectProviderModelAtLegacyPrices selects as PRICE_SOURCE=legacy
	// does, at provider_models.pricing, in every mode: realtime stays on
	// legacy pricing until its own cutover (decision D-6a2).
	SelectProviderModelAtLegacyPrices(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
	// CallProviderForModelKey finds the provider of a call recorded before
	// the offering ids were kept, its model perhaps no longer served, with
	// no price read in any PRICE_SOURCE mode, so the call can still be hung
	// up.
	CallProviderForModelKey(ctx context.Context, modelPublicID string) (*domainmodel.Provider, error)
	// ProviderModelByID reads the offering a call was created on, and its
	// provider, whatever their state, with no selection and no price read.
	ProviderModelByID(ctx context.Context, id uint) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

type upstreamResolver interface {
	ResolveRealtimeUpstream(ctx context.Context, provider *domainmodel.Provider) (inference.RealtimeUpstream, error)
}

// Handler serves the realtime routes.
type Handler struct {
	cfg       settings
	live      func() settings
	resolver  resolver
	upstreams upstreamResolver
	gate      *creditgate.Gate
	limits    *usagelimits.Service
	guardrail *guardrail.Service
	store     realtimestore.Store
	http      *http.Client

	mu       sync.Mutex
	perOrg   map[string]int // capKey -> this replica's open sessions
	sessions map[*session]struct{}
	drain    chan struct{}
	drained  sync.Once
	owner    string
	// observe, when set, sees every settlement (tests).
	observe func(*ticket, settledUsage)
	// refuse, when set, is asked before every admission and may refuse it
	// (tests).
	refuse func(creditgate.Request) error
}

type settings struct {
	enabled            bool
	maxSession         time.Duration
	idle               time.Duration
	maxOutput          int
	maxPerOrg          int
	transcriptionModel string

	speechEnabled       bool
	speechModel         string
	speechFallbackModel string
	speechVoice         string
	speechFormat        string
	speechRetries       int
	speechMaxInputChars int
}

// unlimitedAtFloor are the audio settings whose floor (0) means no limit, and
// unlimitedFallback what a value below that floor runs with.
var (
	unlimitedAtFloor  = map[string]bool{adminconfig.KeyRealtimeMaxSessionsPerOrg: true}
	unlimitedFallback = map[string]int{adminconfig.KeyRealtimeMaxSessionsPerOrg: defaultSettings.maxPerOrg}
)

// clampWarned remembers the out-of-range values already logged: settings are
// read per request, and one warning per value is enough.
var clampWarned sync.Map

// defaultSettings are what an unconfigured handler (tests) runs with.
var defaultSettings = settings{enabled: true, maxSession: 15 * time.Minute, idle: 5 * time.Minute, maxOutput: 4096, maxPerOrg: 20,
	speechEnabled: true, speechModel: "openai/gpt-realtime-2.1-mini", speechVoice: "marin", speechFormat: "wav",
	speechRetries: 2, speechMaxInputChars: 4096}

// settingsFrom reads the audio settings out of cfg, each kept inside the
// range the platform console accepts (adminconfig.AudioIntBounds), so a value
// edited out of band never runs unbounded: it is held at the nearer bound,
// which keeps the operator's intent (a large per-org cap stays large), and
// logged once.
func settingsFrom(cfg *config.Config) settings {
	clamp := func(key string, v int) int {
		b, ok := adminconfig.AudioIntBounds[key]
		if !ok {
			return v
		}
		held := min(max(v, b.Min), b.Max)
		// Where the floor means "no limit" (a per-org cap of 0), a value
		// below it is a mistake, and must not lift the limit: it takes the
		// default instead.
		if v < b.Min && unlimitedAtFloor[key] {
			held = unlimitedFallback[key]
		}
		if held != v {
			if _, seen := clampWarned.LoadOrStore(fmt.Sprintf("%s=%d", key, v), true); !seen {
				log.Warn().Str("key", key).Int("value", v).Int("used", held).Int("min", b.Min).Int("max", b.Max).
					Msg("[realtime] audio setting outside its range; using the nearer bound")
			}
		}
		return held
	}
	s := settings{
		enabled:            cfg.RealtimeEnabled,
		maxSession:         time.Duration(clamp(adminconfig.KeyRealtimeMaxSessionSeconds, cfg.RealtimeMaxSessionSeconds)) * time.Second,
		idle:               time.Duration(clamp(adminconfig.KeyRealtimeIdleTimeoutSeconds, cfg.RealtimeIdleTimeoutSeconds)) * time.Second,
		maxOutput:          clamp(adminconfig.KeyRealtimeOutputCap, cfg.RealtimeMaxOutputTokens),
		maxPerOrg:          clamp(adminconfig.KeyRealtimeMaxSessionsPerOrg, cfg.RealtimeMaxSessionsPerOrg),
		transcriptionModel: strings.TrimSpace(cfg.RealtimeTranscriptionModel),

		speechEnabled:       cfg.SpeechEnabled,
		speechModel:         strings.TrimSpace(cfg.SpeechModel),
		speechFallbackModel: strings.TrimSpace(cfg.SpeechFallbackModel),
		speechVoice:         strings.TrimSpace(cfg.SpeechVoice),
		speechFormat:        strings.TrimSpace(cfg.SpeechFormat),
		speechRetries:       clamp(adminconfig.KeySpeechRetries, cfg.SpeechRetries),
		speechMaxInputChars: clamp(adminconfig.KeySpeechMaxInputChars, cfg.SpeechMaxInputChars),
	}
	if s.speechModel == "" {
		s.speechModel = defaultSettings.speechModel
	}
	if !slices.Contains(adminconfig.SpeechVoices, s.speechVoice) {
		s.speechVoice = defaultSettings.speechVoice
	}
	if !slices.Contains(adminconfig.SpeechFormats, s.speechFormat) {
		s.speechFormat = defaultSettings.speechFormat
	}
	return s
}

// conf is the handler's settings now: the runtime snapshot, so a change in
// the platform console applies without a restart (a session keeps the
// limits it opened with). Tests set h.cfg and leave live nil.
func (h *Handler) conf() settings {
	if h.live != nil {
		return h.live()
	}
	return h.cfg
}

// NewHandler is the DI constructor.
func NewHandler(
	cfg *config.Config,
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	usageLimitSvc *usagelimits.Service,
	creditGate *creditgate.Gate,
	guardrailSvc *guardrail.Service,
) *Handler {
	h := &Handler{
		resolver:  providerHandler,
		upstreams: inferenceProvider,
		gate:      creditGate,
		limits:    usageLimitSvc,
		guardrail: guardrailSvc,
		store:     realtimestore.New(cfg),
		http:      &http.Client{Timeout: 30 * time.Second},
		perOrg:    map[string]int{},
		sessions:  map[*session]struct{}{},
		drain:     make(chan struct{}),
		owner:     uuid.NewString(),
	}
	h.cfg = defaultSettings
	if cfg != nil {
		h.cfg = settingsFrom(cfg)
		boot := h.cfg
		h.live = func() settings {
			if rt := config.Runtime(); rt != nil {
				return settingsFrom(rt)
			}
			return boot
		}
	}
	return h
}

// Drain closes every WebSocket session and stops settling this replica's
// WebRTC calls (another replica re-attaches them). Called once at shutdown.
func (h *Handler) Drain() {
	h.drained.Do(func() { close(h.drain) })
}

// ── Resolution ──────────────────────────────────────────────────────────────

// resolveModel resolves a catalog model a realtime session or call may be
// opened for: active, priced for realtime turns, on an OpenAI-shaped
// provider. problem is the client-facing reason it is not. It is selected
// and priced as PRICE_SOURCE=legacy does, in every mode (D-6a2): the row
// carries provider_models.pricing and no offering prices.
func (h *Handler) resolveModel(ctx context.Context, name string, dialect billingceiling.Dialect) (pricedModel, int, string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return pricedModel{}, http.StatusBadRequest, "model is required"
	}
	pm, p, err := h.resolver.SelectProviderModelAtLegacyPrices(ctx, name)
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", name).Msg("[realtime] model resolution failed")
		return pricedModel{}, http.StatusInternalServerError, "could not resolve the model"
	}
	if err != nil || pm == nil || p == nil {
		return pricedModel{}, http.StatusNotFound, fmt.Sprintf("model not found: %s", name)
	}
	switch p.Kind {
	case domainmodel.ProviderOpenAI, domainmodel.ProviderCustom:
	default:
		return pricedModel{}, http.StatusBadRequest, fmt.Sprintf("model %s is not served by an OpenAI Realtime provider", name)
	}
	upstream := strings.TrimSpace(pm.ProviderOriginalModelID)
	if upstream == "" {
		upstream = name
	}
	m := pricedModel{key: passthrough.CanonicalModelKey(name, pm), upstream: upstream, providerModel: pm, provider: p}
	if !pricedFor(pm, dialect) {
		return pricedModel{}, http.StatusBadRequest, fmt.Sprintf("model %s is not priced for %s", name, dialect)
	}
	return m, 0, ""
}

// pricedFor reports whether the catalog row carries the lines dialect needs.
func pricedFor(pm *domainmodel.ProviderModel, dialect billingceiling.Dialect) bool {
	has := map[domainmodel.PriceUnit]bool{}
	for _, l := range pm.Pricing.Lines {
		has[l.Unit] = true
	}
	switch dialect {
	case billingceiling.DialectTranscription:
		return has[domainmodel.Per1KAudioInputSeconds]
	default:
		return has[domainmodel.Per1KAudioInputTokens] && has[domainmodel.Per1KAudioOutputTokens]
	}
}

// sameModel reports whether name (as a caller spells it, perhaps an alias)
// is the catalog model key a token was bound to.
func (h *Handler) sameModel(ctx context.Context, name, key string) bool {
	if name == key {
		return true
	}
	pm, _, err := h.resolver.SelectProviderModelAtLegacyPrices(ctx, name)
	return err == nil && pm != nil && passthrough.CanonicalModelKey(name, pm) == key
}

func (h *Handler) resolveTranscriptionModel(ctx context.Context, name string) (pricedModel, string) {
	m, _, problem := h.resolveModel(ctx, name, billingceiling.DialectTranscription)
	return m, problem
}

// guardrailRefusal answers whether a guardrail policy applies to the caller's
// key and does not allow unscreened voice. Audio cannot be screened before it
// is sent, so a voice session would bypass the policy entirely; it is refused
// unless the policy's admin turned on allow_unscreened_voice.
func (h *Handler) guardrailRefusal(c *gin.Context, orgID uint) bool {
	if h.guardrail == nil || orgID == 0 {
		return false
	}
	ar, _ := contract.AuthorizedRequestFromContext(c)
	rt, err := h.guardrail.Resolve(c.Request.Context(), orgID, ar.Principal.APIKeyID)
	if err != nil {
		writeError(c, http.StatusServiceUnavailable, "guardrail policy could not be resolved; realtime is refused rather than served unscreened", "guardrail_unavailable")
		return true
	}
	if !rt.AllowsUnscreenedVoice() {
		writeError(c, http.StatusForbidden, "this organization's guardrail policy cannot screen realtime audio, so realtime is not available to it; an organization admin can allow unscreened voice on the policy", "guardrail_policy_unsupported")
		return true
	}
	return false
}

// newMeter binds the session's billing to the request that opened it.
func (h *Handler) newMeter(c *gin.Context, userID uint, kind billingroute.Producer, sessionID string) *meter {
	subject := usagelimitguard.ResolveSubject(c.Request.Context(), c, h.limits, userID)
	return &meter{c: c, gate: h.gate, limits: h.limits, userID: userID, orgID: subject.OrganizationID,
		sessionID: sessionID, turnKind: kind, observe: h.observe, refuse: h.refuse}
}

// probe admits one turn and hands it straight back: the connect-time answer
// to "can this organization afford a turn at all", without holding credit
// for a turn that may never come.
func (h *Handler) probe(c *gin.Context, m *meter, model pricedModel) bool {
	tk, err := m.openTurn(c.Request.Context(), model, model.outputCap(h.conf().maxOutput))
	if err != nil {
		if !creditgate.WriteAdmissionRefusal(c, err) {
			writeError(c, http.StatusServiceUnavailable, "billing could not admit the session; retry shortly", "billing_unavailable")
		}
		return false
	}
	tk.abandon(c.Request.Context(), "connect-time affordability probe")
	return true
}

// probeSeconds is the item a transcription session's probe admits: about
// one spoken turn.
const probeSeconds = 30

// probeTranscription is probe for a transcription-only session: one item of
// probeSeconds on model, admitted and abandoned, so an organization that
// cannot afford it is refused before the upgrade.
func (h *Handler) probeTranscription(c *gin.Context, m *meter, model pricedModel) bool {
	tk, err := m.openTranscription(c.Request.Context(), model, probeSeconds)
	if err != nil {
		if !creditgate.WriteAdmissionRefusal(c, err) {
			writeError(c, http.StatusServiceUnavailable, "billing could not admit the session; retry shortly", "billing_unavailable")
		}
		return false
	}
	tk.abandon(c.Request.Context(), "connect-time affordability probe")
	return true
}

// enter counts a session against its cap (capKey).
func (h *Handler) enter(org string) (func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conf().maxPerOrg > 0 && h.perOrg[org] >= h.conf().maxPerOrg {
		return nil, false
	}
	h.perOrg[org]++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.perOrg[org]--; h.perOrg[org] <= 0 {
			delete(h.perOrg, org)
		}
	}, true
}

// ── Ephemeral tokens ────────────────────────────────────────────────────────

// tokenBinding is what a Tokamak ephemeral token is bound to.
type tokenBinding struct {
	UserID  uint            `json:"user_id"`
	Model   string          `json:"model"`
	Session json.RawMessage `json:"session,omitempty"`
}

func tokenKey(delegated string) string {
	sum := sha256.Sum256([]byte(delegated))
	return tokenKeyPrefix + hex.EncodeToString(sum[:])
}

// consumeEphemeral redeems the token the gateway authenticated this request
// with, once. ok is false (and the response written) when the request carried
// the gateway's ephemeral marker and no live record.
func (h *Handler) consumeEphemeral(c *gin.Context, userID uint) (*tokenBinding, bool) {
	if c.GetHeader(EphemeralHeader) == "" {
		// Not marked by the gateway's tkrt_ path. A client secret is a
		// delegation token, so one that reached core any other way (from
		// inside the network) would otherwise open a session with no
		// single-use or model binding: if this credential is a registered
		// client secret, it is used up and refused.
		if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.DelegatedToken != "" {
			if _, found, err := h.store.GetDel(c.Request.Context(), tokenKey(ar.DelegatedToken)); err == nil && found {
				writeError(c, http.StatusUnauthorized, "a realtime client secret is accepted only as a tkrt_ token through the gateway", "invalid_api_key")
				return nil, false
			}
		}
		return nil, true
	}
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.DelegatedToken == "" {
		writeError(c, http.StatusUnauthorized, "ephemeral token is not valid", "invalid_api_key")
		return nil, false
	}
	raw, found, err := h.store.GetDel(c.Request.Context(), tokenKey(ar.DelegatedToken))
	if err != nil {
		writeError(c, http.StatusServiceUnavailable, "ephemeral tokens are unavailable; retry shortly", "service_unavailable")
		return nil, false
	}
	if !found {
		writeError(c, http.StatusUnauthorized, "Ephemeral token already used or expired. Create a new realtime client secret and retry.", "ephemeral_token_already_used")
		return nil, false
	}
	var b tokenBinding
	if err := json.Unmarshal([]byte(raw), &b); err != nil || b.UserID != userID {
		writeError(c, http.StatusUnauthorized, "ephemeral token is not valid", "invalid_api_key")
		return nil, false
	}
	return &b, true
}

// jwtExpiry reads a JWT's exp without verifying it (the gateway already did).
func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

// ── Upstream ────────────────────────────────────────────────────────────────

// wsURL turns the provider's HTTP base into the realtime WebSocket URL.
func wsURL(base string, query url.Values, path string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + path)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// upstreamRefusal is OpenAI's first event when it is an error: OpenAI
// completes the upgrade even for a bad key or model and reports the refusal
// as an event (verified live), so core reads it before upgrading its client.
type upstreamRefusal struct {
	Code    string
	Message string
}

func (e *upstreamRefusal) Error() string {
	return "realtime upstream refused: " + e.Code + ": " + e.Message
}

// dial opens the upstream socket, without compression (frames must stay
// readable) and without OpenAI-Beta (OpenAI refuses the GA socket that
// carries it), and returns it with its first event, which must be
// session.created.
func (h *Handler) dial(ctx context.Context, provider *domainmodel.Provider, query url.Values) (*websocket.Conn, []byte, error) {
	conn, err := h.open(ctx, provider, query)
	if err != nil {
		return nil, nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	_, first, err := conn.Read(dctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, nil, err
	}
	ev, _ := eventType(first)
	if ev.Type == "error" {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(first, &e)
		_ = conn.CloseNow()
		return nil, nil, &upstreamRefusal{Code: e.Error.Code, Message: e.Error.Message}
	}
	return conn, first, nil
}

// open dials the upstream socket without reading anything from it. A WebRTC
// call's control channel (?call_id=) sends no session.created on attach: its
// first event is whatever the call does next, which may be minutes away, and
// it must reach the session, not be read as a handshake.
func (h *Handler) open(ctx context.Context, provider *domainmodel.Provider, query url.Values) (*websocket.Conn, error) {
	up, err := h.upstreams.ResolveRealtimeUpstream(ctx, provider)
	if err != nil {
		return nil, err
	}
	target, err := wsURL(up.BaseURL, query, "/realtime")
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(dctx, target, &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the handshake response body
		HTTPHeader: up.Header, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, &upstreamRefusal{Code: "call_id_not_found", Message: "the upstream has no such session"}
		}
		return nil, err
	}
	conn.SetReadLimit(maxFrameBytes)
	return conn, nil
}

// handshake sends core's initial session.update and waits for its
// session.updated, which answers the session object to show the client.
func (s *session) handshake(ctx context.Context) ([]byte, error) {
	if err := s.writeUpstream(ctx, s.initialUpdate()); err != nil {
		return nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	for {
		_, raw, err := s.upstream.Read(hctx)
		if err != nil {
			return nil, err
		}
		ev, _ := eventType(raw)
		switch ev.Type {
		case "session.updated":
			s.observeSession(ctx, raw)
			return raw, nil
		case "error":
			var e struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(raw, &e)
			return nil, &upstreamRefusal{Code: e.Error.Code, Message: e.Error.Message}
		}
	}
}

func writeUpstreamRefusal(c *gin.Context, err error) {
	var refusal *upstreamRefusal
	if errors.As(err, &refusal) {
		status := http.StatusBadGateway
		switch refusal.Code {
		case "invalid_model", "model_not_found", "invalid_request_error", "invalid_value":
			status = http.StatusBadRequest
		case "insufficient_quota", "rate_limit_exceeded":
			status = http.StatusTooManyRequests
		}
		writeError(c, status, "the realtime provider refused the session: "+refusal.Message, refusal.Code)
		return
	}
	log.Warn().Err(err).Msg("[realtime] upstream session could not be opened")
	writeError(c, http.StatusBadGateway, "the realtime provider could not be reached", "upstream_error")
}

// ── Errors ──────────────────────────────────────────────────────────────────

// ErrorResponse is the OpenAI error envelope this handler writes for its own
// errors. Upstream errors inside a session are relayed as upstream sent them.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the OpenAI error object.
type ErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	Param   *string `json:"param"`
}

func writeError(c *gin.Context, status int, message, code string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusNotFound:
		typ = "not_found_error"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "server_error"
	}
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	c.JSON(status, ErrorResponse{Error: ErrorBody{Message: message, Type: typ, Code: codePtr}})
}

// noteUnknown records an unknown-model miss the way the other dialects do.
func noteUnknown(c *gin.Context, status int, model string) {
	if status == http.StatusNotFound {
		unknownmodel.Note(c, model)
	}
}
