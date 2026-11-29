package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/usagemeta"
)

// WebRTC: the browser's media goes to OpenAI directly; core creates the call
// with the provider's key and holds its control channel
// (wss://…/realtime?call_id=), where every turn's response.done arrives
// whoever started the turn (verified live, 2026-11-02).
//
// One replica settles a call at a time. Two control channels on one call both
// receive every response.done (verified live), so settling from both would
// charge each turn twice; the owner holds a lease in the shared store and
// renews it while its channel is open. The call survives a lost control
// channel and a new one can attach (verified live), so when an owner dies
// its lease lapses and another replica's sweeper re-attaches. A call nobody
// can re-attach is hung up, so no call runs unmetered.

const (
	callKeyPrefix  = "realtime:call:"
	leaseKeyPrefix = "realtime:lease:"
	claimKeyPrefix = "realtime:claim:"
	slotKeyPrefix  = "realtime:slot:"
	// releasedClaim marks a claimed generation settled unreported.
	releasedClaim = "released"
	leaseTTL      = 15 * time.Second
	leaseRenew    = 5 * time.Second
	sweepEvery    = 10 * time.Second
	reattachPause = time.Second
	maxSDPBytes   = 256 << 10
)

// callRecord is what any replica needs to settle a call it did not create.
type callRecord struct {
	CallID    string                     `json:"call_id"`
	UserID    uint                       `json:"user_id"`
	OrgID     *uint                      `json:"org_id,omitempty"`
	Model     string                     `json:"model"`
	Started   time.Time                  `json:"started"`
	Expires   time.Time                  `json:"expires"`
	Auth      contract.AuthorizedRequest `json:"auth"`
	Header    http.Header                `json:"header"`
	SessionID string                     `json:"session_id"`
	// Meta is the usage attribution collected from the creating request.
	Meta usagemeta.Meta `json:"meta"`
	// Transcription is the catalog key of the input transcription model the
	// call was created with, if any.
	Transcription string `json:"transcription,omitempty"`
	// Slot is the cap slot the call holds (reserveCallSlot), freed when the
	// call is forgotten.
	Slot string `json:"slot,omitempty"`
	// ProviderModelID and ProviderID are the offering and provider the call
	// was created on. Hangup and re-attachment use them, never a fresh
	// selection: the call lives on that provider whatever routing would pick
	// now, and ending it never depends on a price lookup. Zero
	// on a record written before they existed, which keeps the old
	// resolution by model key.
	ProviderModelID uint `json:"provider_model_id,omitempty"`
	ProviderID      uint `json:"provider_id,omitempty"`
}

// Calls handles POST /v1/realtime/calls.
// @Summary Create a realtime WebRTC call
// @Description Takes the browser's SDP offer (`application/sdp`, with `?model=`, or multipart `sdp` + `session`) and answers with the SDP answer and the call id in `Location`, as OpenAI does. Core creates the call with the provider's key and holds its control channel, where every turn is metered. From a browser, authenticate with a `tkrt_` token from /v1/realtime/client_secrets.
// @Tags Realtime API
// @Security BearerAuth
// @Accept plain
// @Produce plain
// @Param model query string false "Catalog realtime model (required with application/sdp unless the token names one)"
// @Success 201 {string} string "SDP answer"
// @Failure 400 {object} ErrorResponse "Missing SDP or model"
// @Failure 402 {object} ErrorResponse "The organization cannot afford a turn"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Router /v1/realtime/calls [post]
func (h *Handler) Calls(c *gin.Context) {
	if !h.conf().enabled {
		writeError(c, http.StatusNotFound, "realtime is not enabled on this deployment", "not_found")
		return
	}
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	binding, ok := h.consumeEphemeral(c, user.ID)
	if !ok {
		return
	}
	sdp, sessionJSON, err := readOffer(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error(), "invalid_request")
		return
	}
	modelName := strings.TrimSpace(c.Query("model"))
	if modelName == "" && len(sessionJSON) > 0 {
		var s struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(sessionJSON, &s)
		modelName = s.Model
	}
	if binding != nil {
		if modelName != "" && !h.sameModel(c.Request.Context(), modelName, binding.Model) {
			writeError(c, http.StatusBadRequest, "Model \""+modelName+"\" does not match the realtime token model.", "invalid_model")
			return
		}
		modelName = binding.Model
		if len(sessionJSON) == 0 {
			sessionJSON = binding.Session
		}
	}
	model, status, problem := h.resolveModel(c.Request.Context(), modelName, billingceiling.DialectRealtime)
	if problem != "" {
		noteUnknown(c, status, modelName)
		writeError(c, status, problem, "model_not_found")
		return
	}
	m := h.newMeter(c, user.ID, billingroute.ProducerRealtimeCallTurn, "")
	if m.orgID != nil && h.guardrailRefusal(c, *m.orgID) {
		return
	}
	if !h.probe(c, m, model) {
		return
	}
	slot, reserved, err := h.reserveCallSlot(c.Request.Context(), capKey(m.orgID, user.ID), h.conf().maxSession+time.Minute)
	if err != nil {
		writeError(c, http.StatusServiceUnavailable, "the call could not be registered for metering; retry", "service_unavailable")
		return
	}
	if !reserved {
		writeError(c, http.StatusTooManyRequests, "the organization has reached its concurrent realtime call limit", "session_limit_reached")
		return
	}
	answer, callID, upstreamStatus, transcription, err := h.createCall(c.Request.Context(), model, sdp, sessionJSON)
	if err != nil || upstreamStatus >= 300 {
		h.freeSlot(context.WithoutCancel(c.Request.Context()), slot)
		if err != nil {
			writeUpstreamRefusal(c, err)
		} else {
			c.Data(upstreamStatus, "application/json", answer)
		}
		return
	}
	ar, _ := contract.AuthorizedRequestFromContext(c)
	ar.DelegatedToken = ""
	rec := callRecord{CallID: callID, UserID: user.ID, OrgID: m.orgID, Model: model.key, Started: time.Now(),
		Expires: time.Now().Add(h.conf().maxSession), Auth: ar, Header: replayHeader(c.Request.Header), SessionID: callID,
		Meta: usagemeta.Collect(c), Transcription: transcription, Slot: slot}
	if model.providerModel != nil {
		rec.ProviderModelID = model.providerModel.ID
	}
	if model.provider != nil {
		rec.ProviderID = model.provider.ID
	}
	if err := h.saveCall(c.Request.Context(), rec); err != nil {
		// A call core cannot record is a call core cannot meter.
		_ = h.hangup(context.WithoutCancel(c.Request.Context()), model, callID)
		h.freeSlot(context.WithoutCancel(c.Request.Context()), slot)
		writeError(c, http.StatusServiceUnavailable, "the call could not be registered for metering; retry", "service_unavailable")
		return
	}
	holder := h.leaseHolder()
	if acquired, _ := h.store.SetNX(c.Request.Context(), leaseKeyPrefix+callID, holder, leaseTTL); acquired {
		go h.runCall(rec, model, holder)
	}
	c.Header("Location", "/v1/realtime/calls/"+callID)
	c.Data(http.StatusCreated, "application/sdp", answer)
}

// Hangup handles POST /v1/realtime/calls/:callId/hangup.
// @Summary Hang up a realtime WebRTC call
// @Description Ends a call this caller created. The control channel then closes, and every turn still in flight is settled.
// @Tags Realtime API
// @Security BearerAuth
// @Param callId path string true "Call id from the Location header"
// @Success 200 {string} string "Hung up"
// @Failure 404 {object} ErrorResponse "No such call"
// @Router /v1/realtime/calls/{callId}/hangup [post]
func (h *Handler) Hangup(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	callID := c.Param("callId")
	rec, found := h.loadCall(c.Request.Context(), callID)
	if !found || rec.UserID != user.ID {
		writeError(c, http.StatusNotFound, "No session found for the provided call_id", "call_id_not_found")
		return
	}
	// The call's own provider, even when its model is no longer served: the
	// caller can always end their call.
	provider, err := h.callProvider(c.Request.Context(), rec)
	if err != nil || provider == nil {
		writeError(c, http.StatusServiceUnavailable, "the call's provider can no longer be resolved", "service_unavailable")
		return
	}
	if err := h.hangup(c.Request.Context(), pricedModel{provider: provider}, callID); err != nil {
		writeUpstreamRefusal(c, err)
		return
	}
	c.Status(http.StatusOK)
}

// readOffer reads the SDP offer, and the session config when the offer came
// as OpenAI's multipart form.
func readOffer(c *gin.Context) (string, json.RawMessage, error) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxSDPBytes+1))
	if err != nil || len(body) > maxSDPBytes {
		return "", nil, fmt.Errorf("the SDP offer must be at most %d bytes", maxSDPBytes)
	}
	mediaType, params, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	switch mediaType {
	case "application/sdp", "text/plain", "":
		if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("v=")) {
			return "", nil, fmt.Errorf("the request body must be an SDP offer")
		}
		return string(body), nil, nil
	case "multipart/form-data":
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var sdp string
		var session json.RawMessage
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", nil, fmt.Errorf("the multipart offer could not be read")
			}
			value, _ := io.ReadAll(io.LimitReader(part, maxSDPBytes))
			switch part.FormName() {
			case "sdp":
				sdp = string(value)
			case "session":
				session = json.RawMessage(value)
			}
		}
		if sdp == "" {
			return "", nil, fmt.Errorf("the multipart offer has no sdp part")
		}
		return sdp, session, nil
	default:
		return "", nil, fmt.Errorf("the offer must be application/sdp or multipart/form-data")
	}
}

// createCall posts the offer upstream with the provider's key. The session
// sent upstream carries core's controls (output cap, no automatic
// responses). It answers the catalog key of the call's input transcription
// model too, "" for none.
func (h *Handler) createCall(ctx context.Context, model pricedModel, sdp string, session json.RawMessage) ([]byte, string, int, string, error) {
	up, err := h.upstreams.ResolveRealtimeUpstream(ctx, model.provider)
	if err != nil {
		return nil, "", 0, "", err
	}
	sess := object{}
	if len(session) > 0 {
		if o, err := decodeObject(session); err == nil {
			sess = o
		}
	}
	sess["type"] = typeRealtime
	sess["model"] = model.upstream
	sess["max_output_tokens"] = capTokens(sess["max_output_tokens"], model.outputCap(h.conf().maxOutput))
	input := sess.ensureChild("audio").ensureChild("input")
	td := input.child("turn_detection")
	if v, present := input["turn_detection"]; !present || v != nil {
		if td == nil {
			td = object{"type": "server_vad"}
			input["turn_detection"] = map[string]any(td)
		}
		td["create_response"] = false
	}
	transcription := ""
	if tr := input.child("transcription"); tr != nil {
		name, _ := tr["model"].(string)
		tm, problem := h.resolveTranscriptionModel(ctx, name)
		if problem != "" {
			return mustJSON(map[string]any{"error": map[string]any{"message": problem, "type": "invalid_request_error",
				"code": "model_not_found", "param": "session.audio.input.transcription.model"}}), "", http.StatusBadRequest, "", nil
		}
		tr["model"] = tm.upstream
		transcription = tm.key
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("sdp", sdp)
	_ = w.WriteField("session", string(mustJSON(sess)))
	_ = w.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.BaseURL+"/realtime/calls", &buf)
	if err != nil {
		return nil, "", 0, "", err
	}
	for k, v := range up.Header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := h.http.Do(req)
	if err != nil {
		return nil, "", 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxSDPBytes))
	if resp.StatusCode >= 300 {
		return body, "", resp.StatusCode, "", nil
	}
	loc := resp.Header.Get("Location")
	callID := loc[strings.LastIndex(loc, "/")+1:]
	if callID == "" {
		return nil, "", 0, "", fmt.Errorf("realtime: the provider answered the call without a call id")
	}
	return body, callID, resp.StatusCode, transcription, nil
}

func (h *Handler) hangup(ctx context.Context, model pricedModel, callID string) error {
	up, err := h.upstreams.ResolveRealtimeUpstream(ctx, model.provider)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.BaseURL+"/realtime/calls/"+url.PathEscape(callID)+"/hangup", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	for k, v := range up.Header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.http.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return &upstreamRefusal{Code: "hangup_failed", Message: fmt.Sprintf("the provider answered %d", resp.StatusCode)}
	}
	return nil
}

// hangupUnservable hangs up a call whose model no longer resolves for
// serving (disabled, unpriced, provider gone), through the provider it was
// created on if that still exists.
func (h *Handler) hangupUnservable(ctx context.Context, rec callRecord) bool {
	p, err := h.callProvider(ctx, rec)
	if err != nil || p == nil {
		log.Error().Err(err).Str("call", rec.CallID).Str("model", rec.Model).
			Msg("[realtime] an unowned call's model and provider are gone; it cannot be hung up and runs unmetered until it expires")
		return time.Now().After(rec.Expires)
	}
	if err := h.hangup(ctx, pricedModel{provider: p}, rec.CallID); err != nil {
		log.Warn().Err(err).Str("call", rec.CallID).Msg("[realtime] could not hang up an unowned call whose model is no longer served; retrying")
		return false
	}
	log.Info().Str("call", rec.CallID).Str("model", rec.Model).Msg("[realtime] hung up an unowned call whose model is no longer served")
	return true
}

// callProvider is the provider a call was created on: the one its record
// names, read by id with no selection and no price lookup, so ending a call
// never depends on what routing or the price source would pick now. A record from before the ids were kept resolves its model key's
// provider by the legacy selection, again with no price read, in every
// PRICE_SOURCE mode (CallProviderForModelKey).
func (h *Handler) callProvider(ctx context.Context, rec callRecord) (*domainmodel.Provider, error) {
	if rec.ProviderModelID == 0 {
		return h.resolver.CallProviderForModelKey(ctx, rec.Model)
	}
	_, p, err := h.resolver.ProviderModelByID(ctx, rec.ProviderModelID)
	if err != nil || p == nil {
		return nil, err
	}
	if rec.ProviderID != 0 && p.ID != rec.ProviderID {
		// The offering moved to another provider (it cannot: provider_id is
		// fixed); refuse rather than hang up on the wrong one.
		return nil, fmt.Errorf("realtime: call %s's offering %d is on provider %d, not %d", rec.CallID, rec.ProviderModelID, p.ID, rec.ProviderID)
	}
	return p, nil
}

// resolveCallModel is the model a call re-attaches with: the offering it
// was created on, read by id at its own provider_models.pricing (realtime
// is legacy-priced in every PRICE_SOURCE mode, D-6a2; no price source is
// read), or, for a record from before the ids were kept, the model key
// resolved as it always was (resolveModel). status and problem are
// resolveModel's: a status below 500 means the offering no longer serves
// (the caller hangs the call up), 500 a failed read to retry.
func (h *Handler) resolveCallModel(ctx context.Context, rec callRecord) (pricedModel, int, string) {
	if rec.ProviderModelID == 0 {
		return h.resolveModel(ctx, rec.Model, billingceiling.DialectRealtime)
	}
	pm, p, err := h.resolver.ProviderModelByID(ctx, rec.ProviderModelID)
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		return pricedModel{}, http.StatusInternalServerError, "could not read the call's offering"
	}
	if err != nil || pm == nil || p == nil || !pm.Eligible() || !p.Active {
		return pricedModel{}, http.StatusNotFound, fmt.Sprintf("the offering call %s was created on no longer serves", rec.CallID)
	}
	upstream := strings.TrimSpace(pm.ProviderOriginalModelID)
	if upstream == "" {
		upstream = rec.Model
	}
	m := pricedModel{key: rec.Model, upstream: upstream, providerModel: pm, provider: p}
	if !pricedFor(pm, billingceiling.DialectRealtime) {
		return pricedModel{}, http.StatusBadRequest, fmt.Sprintf("the offering call %s was created on is not priced for %s", rec.CallID, billingceiling.DialectRealtime)
	}
	return m, 0, ""
}

func (h *Handler) saveCall(ctx context.Context, rec callRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return h.store.Set(ctx, callKeyPrefix+rec.CallID, string(raw), time.Until(rec.Expires)+time.Minute)
}

func (h *Handler) loadCall(ctx context.Context, callID string) (callRecord, bool) {
	raw, found, err := h.store.Get(ctx, callKeyPrefix+callID)
	if err != nil || !found {
		return callRecord{}, false
	}
	var rec callRecord
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return callRecord{}, false
	}
	return rec, true
}

// reserveCallSlot takes one of the cap's slots for a new call — one SetNX
// per slot key, so offers racing on any number of replicas cannot all pass.
// It answers the slot's key ("" with no cap), whether one was free, and an
// error when the store cannot say: then no call is placed, since one core
// cannot record is one it cannot meter.
func (h *Handler) reserveCallSlot(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if h.conf().maxPerOrg <= 0 {
		return "", true, nil
	}
	for i := 0; i < h.conf().maxPerOrg; i++ {
		slot := fmt.Sprintf("%s%s:%d", slotKeyPrefix, key, i)
		won, err := h.store.SetNX(ctx, slot, h.owner, ttl)
		if err != nil {
			return "", false, err
		}
		if won {
			return slot, true, nil
		}
	}
	return "", false, nil
}

func (h *Handler) freeSlot(ctx context.Context, slot string) {
	if slot != "" {
		_ = h.store.Del(ctx, slot)
	}
}

// capKey is whose cap a caller counts against: its organization's, or, for
// a caller with none, its own — callers without an organization do not share
// one bucket.
func capKey(orgID *uint, userID uint) string {
	if orgID != nil {
		return fmt.Sprintf("org:%d", *orgID)
	}
	return fmt.Sprintf("user:%d", userID)
}

// replayHeader keeps the request headers the usage row is attributed from,
// for a replica that settles the call without the original request.
func replayHeader(in http.Header) http.Header {
	out := http.Header{}
	for k, v := range in {
		switch http.CanonicalHeaderKey(k) {
		case "Authorization", "Cookie", "X-Api-Key", EphemeralHeader:
			continue
		}
		out[k] = append([]string(nil), v...)
	}
	return out
}

// requestFor rebuilds the request context a call's billing reads (the
// verified principal and the attribution headers) from its record.
func requestFor(rec callRecord) *gin.Context {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/realtime/calls", nil)
	req.Header = rec.Header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	c := &gin.Context{Request: req}
	contract.SetAuthorizedRequest(c, rec.Auth)
	return c
}

// runCall holds a call's control channel while this replica owns its lease.
// holder is this attach's lease token: unique per attach, so a channel that
// has ended cannot release (or renew) the lease of the one that followed it,
// on this replica or another.
//
// runCall holds the call's control channel while it holds the lease. A
// channel that drops is attached again here, with the same session, so the
// turns in flight keep their tickets and settle from the response.done the
// new channel delivers; the call itself outlives its sideband.
func (h *Handler) runCall(rec callRecord, model pricedModel, holder string) {
	ctx := context.Background()
	key := leaseKeyPrefix + rec.CallID
	defer func() { _ = h.store.Release(ctx, key, holder) }()

	c := requestFor(rec)
	meta := rec.Meta
	m := &meter{c: c, gate: h.gate, limits: h.limits, userID: rec.UserID, orgID: rec.OrgID,
		sessionID: rec.SessionID, turnKind: billingroute.ProducerRealtimeCallTurn, observe: h.observe, refuse: h.refuse, meta: &meta}
	s := newSession(h, rec.SessionID, m, typeRealtime, model, model.outputCap(h.conf().maxOutput))
	s.browserDriven = true
	// Audio buffered before this replica attached is bounded by the call's
	// age, not by the attach time.
	s.start = rec.Started
	claimTTL := time.Until(rec.Expires) + time.Minute
	claimKey := func(kind, id string) string { return claimKeyPrefix + rec.CallID + ":" + kind + ":" + id }
	s.claim = h.claimFor(s, claimKey, claimTTL)
	s.release = func(ctx context.Context, kind, id string) {
		_ = h.store.Set(ctx, claimKey(kind, id), releasedClaim, claimTTL)
	}
	s.reclaim = func(ctx context.Context, kind, id string) bool {
		// One atomic swap from the release mark: a live claim is never
		// touched, and two replicas seeing the same late report cannot both
		// take it.
		won, err := h.store.Swap(ctx, claimKey(kind, id), releasedClaim, h.owner, claimTTL)
		return err == nil && won
	}
	transcriptionOff := false
	if rec.Transcription != "" {
		if tm, problem := h.resolveTranscriptionModel(ctx, rec.Transcription); problem == "" {
			s.transcription = &tm
		} else {
			log.Warn().Str("call", rec.CallID).Str("model", rec.Transcription).
				Msg("[realtime] the call's transcription model is no longer priced; turning input transcription off")
			transcriptionOff = true
		}
	}

	renew := time.NewTicker(leaseRenew)
	defer renew.Stop()
	expiry := time.NewTimer(time.Until(rec.Expires))
	defer expiry.Stop()
	query := url.Values{"call_id": {rec.CallID}}
	// attempt counts the attaches since the last one that succeeded, so
	// maxReattach bounds failures in a row, not the drops of a long call.
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			time.Sleep(reattachPause) // a channel that keeps dropping must not spin
			if ok, err := h.store.Renew(ctx, key, holder, leaseTTL); err == nil && !ok {
				s.drain(ctx, false, false)
				return
			}
		}
		upstream, err := h.open(ctx, model.provider, query)
		if err != nil {
			if refusal := (*upstreamRefusal)(nil); errors.As(err, &refusal) && refusal.Code == "call_id_not_found" {
				// The provider has no such call: it ended. Nothing more will
				// report; forget it.
				s.drain(ctx, false, false)
				h.endCall(ctx, model, rec)
				return
			}
			// A blip, a 5xx, a timeout: not an answer. Retry here a few
			// times, then leave the call to a sweep; it is never hung up
			// for a failure of ours.
			log.Warn().Err(err).Str("call", rec.CallID).Int("attempt", attempt).Msg("[realtime] control channel could not attach; retrying")
			if attempt < maxReattach {
				continue
			}
			s.drain(ctx, false, false)
			return
		}
		attempt = 0
		s.rearm(upstream)
		if transcriptionOff {
			_ = s.writeUpstream(ctx, mustJSON(map[string]any{"type": "session.update", "event_id": "tkrt_transcription",
				"session": map[string]any{"type": typeRealtime, "audio": map[string]any{"input": map[string]any{"transcription": nil}}}}))
		}
		switch h.attached(ctx, s, upstream, renew, expiry, key, holder) {
		case callDropped:
			continue // attempt becomes 1: pause, then attach again
		case callHandedOver:
			// Replica drain or lost lease: let another replica attach now,
			// and let the answer the user is hearing finish — the responses
			// in flight are this replica's to settle, not to cancel.
			_ = h.store.Release(ctx, key, holder)
			s.drain(ctx, true, false)
			_ = upstream.Close(websocket.StatusNormalClosure, "")
			return
		default: // callEnded
			s.drain(ctx, false, false)
			_ = upstream.Close(websocket.StatusNormalClosure, "")
			h.endCall(ctx, model, rec)
			return
		}
	}
}

// maxReattach is how many times a dropped control channel is attached
// again in a row before the call is left to a sweep.
const maxReattach = 5

type callOutcome int

const (
	callEnded callOutcome = iota
	callDropped
	callHandedOver
)

// attached relays one control channel until the call ends, the channel
// drops, or the call is handed over.
func (h *Handler) attached(ctx context.Context, s *session, upstream *websocket.Conn, renew *time.Ticker, expiry *time.Timer, key, holder string) callOutcome {
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			_, raw, err := upstream.Read(ctx)
			if err != nil {
				s.end(websocket.StatusNormalClosure, "control channel closed")
				return
			}
			s.touch()
			ev, _ := eventType(raw)
			// The browser's session.update can turn automatic responses
			// back on or lift the output cap; core puts its controls back
			// whenever upstream shows they are gone.
			if ev.Type == "session.updated" {
				if restore := restoreControls(raw, s.cap); restore != nil {
					_ = s.writeUpstream(ctx, restore)
				}
			}
			s.fromUpstream(ctx, raw)
		}
	}()
	outcome := callHandedOver
loop:
	for {
		select {
		case <-s.done:
			s.mu.Lock()
			refused := s.refused != nil
			s.mu.Unlock()
			if refused {
				// Billing will not admit another turn: the call ends, or the
				// browser would go on being served unmetered.
				outcome = callEnded
			} else {
				outcome = callDropped
			}
			break loop
		case <-h.drain:
			break loop
		case <-expiry.C:
			outcome = callEnded
			break loop
		case <-renew.C:
			if ok, err := h.store.Renew(ctx, key, holder, leaseTTL); err == nil && !ok {
				log.Warn().Str("call", s.id).Msg("[realtime] call lease lost; another replica settles it")
				break loop
			}
		}
	}
	if outcome != callHandedOver {
		s.closing.Store(true)
		_ = upstream.Close(websocket.StatusNormalClosure, "")
		<-readDone
		return outcome
	}
	// Handed over: the reader keeps settling while the session drains, and
	// ends when runCall closes the channel.
	s.closing.Store(true)
	return outcome
}

// claimFor is a call session's claim: SetNX on the generation's key. When
// the store cannot say who holds it, two channels see the same events only
// while one of them is handing the call over; that one (closing) leaves it to
// the other, so a turn is not billed twice, and a lone channel still meters
// it rather than leave it unmetered.
func (h *Handler) claimFor(s *session, key func(kind, id string) string, ttl time.Duration) func(context.Context, string, string) bool {
	return func(ctx context.Context, kind, id string) bool {
		won, err := h.store.SetNX(ctx, key(kind, id), h.owner, ttl)
		if err != nil {
			return !s.closing.Load()
		}
		return won
	}
}

// endCall hangs a call up and forgets it. The record goes only once the
// hangup succeeded (the provider answering 404 for a call already gone
// counts); otherwise it stays for a sweep to retry, and expires with the
// call.
func (h *Handler) endCall(ctx context.Context, model pricedModel, rec callRecord) {
	if err := h.hangup(ctx, model, rec.CallID); err != nil {
		log.Warn().Err(err).Str("call", rec.CallID).Msg("[realtime] could not hang up the call; a sweep retries")
		return
	}
	_ = h.store.Del(ctx, callKeyPrefix+rec.CallID)
	h.freeSlot(ctx, rec.Slot)
}

// restoreControls answers the session.update that puts core's controls back
// on a session a browser changed (automatic responses on, or an output cap
// above core's), keeping the browser's own VAD settings; nil when the
// session already carries them.
func restoreControls(raw []byte, cap int) []byte {
	o, err := decodeObject(raw)
	if err != nil {
		return nil
	}
	sess := o.child("session")
	fix := map[string]any{"type": typeRealtime}
	if got := capTokens(sess["max_output_tokens"], cap); got == cap {
		if n, ok := sess["max_output_tokens"].(float64); !ok || int(n) != cap {
			fix["max_output_tokens"] = cap
		}
	}
	if td := sess.child("audio").child("input").child("turn_detection"); td != nil {
		if v, ok := td["create_response"].(bool); !ok || v {
			td["create_response"] = false
			fix["audio"] = map[string]any{"input": map[string]any{"turn_detection": map[string]any(td)}}
		}
	}
	if len(fix) == 1 {
		return nil
	}
	return mustJSON(map[string]any{"type": "session.update", "event_id": "tkrt_restore", "session": fix})
}

// Sweep re-attaches calls whose owner's lease lapsed. It runs on every
// replica until ctx ends.
func (h *Handler) Sweep(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			h.Drain()
			return
		case <-h.drain:
			return
		case <-t.C:
			h.sweepOnce(ctx)
		}
	}
}

func (h *Handler) sweepOnce(ctx context.Context) {
	keys, err := h.store.Keys(ctx, callKeyPrefix)
	if err != nil {
		return
	}
	for _, k := range keys {
		h.adopt(ctx, strings.TrimPrefix(k, callKeyPrefix))
	}
}

// adopt takes a call no replica holds and runs its control channel here.
func (h *Handler) adopt(ctx context.Context, callID string) {
	lease := leaseKeyPrefix + callID
	holder := h.leaseHolder()
	acquired, err := h.store.SetNX(ctx, lease, holder, leaseTTL)
	if err != nil || !acquired {
		return
	}
	rec, ok := h.loadCall(ctx, callID)
	if !ok {
		_ = h.store.Release(ctx, lease, holder)
		return
	}
	model, status, problem := h.resolveCallModel(ctx, rec)
	if problem != "" {
		// A failed lookup is not an answer: a later sweep retries.
		if status < http.StatusInternalServerError {
			// The model is no longer served, and the call is still live at
			// the provider with no replica able to meter it: hang it up. Its
			// record stays until that succeeds, and expires with the call.
			if h.hangupUnservable(ctx, rec) {
				_ = h.store.Del(ctx, callKeyPrefix+callID)
				h.freeSlot(ctx, rec.Slot)
			}
		}
		_ = h.store.Release(ctx, lease, holder)
		return
	}
	log.Info().Str("call", callID).Msg("[realtime] attaching to a call no replica holds")
	go h.runCall(rec, model, holder) //nolint:gosec // G118: the call outlives the sweep; runCall owns its own background context and lease
}

func (h *Handler) leaseHolder() string { return h.owner + "/" + uuid.NewString() }
