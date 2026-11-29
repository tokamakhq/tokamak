package realtime

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/domain/routingcost"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/handlers/usagemeta"
)

// Usage row sources. A realtime turn and a transcribed item are distinct from
// a text forward ("passthrough") so analytics can tell them apart.
const (
	sourceTurn          = "realtime"
	sourceTranscription = "realtime_transcribe"
	sourceSpeech        = "speech"
)

// outputSlack is added to the session's output cap when a turn is priced:
// OpenAI stops a response a few tokens past max_output_tokens (a cap of 25
// produced 28, verified live 2026-11-02), and a settlement above its ceiling
// trips the AZ-29 breaker for every caller of the model.
const outputSlack = 64

// fallbackInputBound bounds a turn's input when the catalog declares no
// context length: realtime models truncate their context to the window, so
// a declared window is the true bound, and without one this is.
const fallbackInputBound = 128000

// pricedModel is a catalog model resolved for one session: the catalog id
// usage is recorded under, the provider's own id, and the rows.
type pricedModel struct {
	key           string
	upstream      string
	providerModel *domainmodel.ProviderModel
	provider      *domainmodel.Provider
}

func (m pricedModel) providerName() string {
	if m.provider == nil {
		return ""
	}
	return m.provider.DisplayName
}

// contextBound is the most input tokens one turn can carry.
func (m pricedModel) contextBound() int64 {
	if pm := m.providerModel; pm != nil && pm.TokenLimits != nil && pm.TokenLimits.ContextLength > 0 {
		return int64(pm.TokenLimits.ContextLength)
	}
	return fallbackInputBound
}

// outputCap is the max_output_tokens core puts on every response: the
// configured cap, lowered so that cap plus slack stays within the catalog's
// own output limit when it declares one.
func (m pricedModel) outputCap(configured int) int {
	limit := configured
	if pm := m.providerModel; pm != nil && pm.TokenLimits != nil && pm.TokenLimits.MaxCompletionTokens > outputSlack {
		if max := pm.TokenLimits.MaxCompletionTokens - outputSlack; limit > max {
			limit = max
		}
	}
	if limit < 1 {
		limit = 1
	}
	return limit
}

// meter admits and settles the generations of one session. c is the request
// the session was opened by (or, for a re-attached WebRTC call, one rebuilt
// from the stored identity): the credit gate reads the verified principal
// from it.
type meter struct {
	c         *gin.Context
	gate      *creditgate.Gate
	limits    *usagelimits.Service
	userID    uint
	orgID     *uint
	sessionID string
	turnKind  billingroute.Producer
	// observe, when set, sees every settlement (tests).
	observe func(*ticket, settledUsage)
	refuse  func(creditgate.Request) error
	// meta, when set, is the attribution the usage rows carry (API key,
	// agent, client, tags) as collected from the request that opened the
	// session; a re-attached WebRTC call has no such request of its own.
	meta *usagemeta.Meta
}

// ticket is one admitted generation.
type ticket struct {
	m        *meter
	model    pricedModel
	source   string
	t        creditgate.Ticket
	estimate int64
	opened   time.Time

	mu   sync.Mutex
	done bool
	// dispatching is closed when the gate's Dispatch returns; dispatched
	// is its result, written before the close. The upstream reader can see
	// the turn's response.done while Dispatch is still doing its bookkeeping
	// after the write, so a settlement waits for it rather than read a flag
	// that is not set yet and abandon a turn the provider served.
	dispatching chan struct{}
	dispatched  bool
}

// dispatchWait bounds how long a settlement waits for its Dispatch.
const dispatchWait = 30 * time.Second

// awaitDispatch answers whether the turn went out, waiting for a Dispatch
// in flight; false when none began.
func (tk *ticket) awaitDispatch() bool {
	tk.mu.Lock()
	ch := tk.dispatching
	tk.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case <-ch:
	case <-time.After(dispatchWait):
		log.Error().Str("session", tk.m.sessionID).Str("model", tk.model.key).
			Msg("[realtime] a dispatch did not return in time; settling the turn as dispatched")
		return true
	}
	return tk.dispatched
}

// openTurn admits one turn of model, bounded by its context window and
// outputCap (+ slack). A refusal is the gate's error, rendered by the caller.
func (m *meter) openTurn(ctx context.Context, model pricedModel, outputCap int) (*ticket, error) {
	return m.openBoundedTurn(ctx, model, model.contextBound(), outputCap, sourceTurn)
}

// openBoundedTurn is openTurn for a turn whose input is known to be at most
// input tokens (a speech sentence sent out of band), recorded as source.
func (m *meter) openBoundedTurn(ctx context.Context, model pricedModel, input int64, outputCap int, source string) (*ticket, error) {
	maxOut := int64(outputCap + outputSlack)
	req := creditgate.Request{
		Classification: billingroute.MustLookupProducer(m.turnKind),
		Dialect:        billingceiling.DialectRealtime,
		ModelKey:       model.key,
		Catalog:        creditgate.CatalogOf(model.providerModel, nil),
		ProviderKey:    model.providerName(),
		Units: billingceiling.Units{
			InputTokens:     input,
			MaxOutputTokens: &maxOut,
			Requests:        1,
		},
		Limit: m.limitRequest(model, source, input),
	}
	return m.open(ctx, model, source, req, input)
}

// openTranscription admits one transcribed input item of at most seconds
// seconds on the transcription model.
func (m *meter) openTranscription(ctx context.Context, model pricedModel, seconds int64) (*ticket, error) {
	if seconds < 1 {
		seconds = 1
	}
	req := creditgate.Request{
		Classification: billingroute.MustLookupProducer(billingroute.ProducerRealtimeTranscription),
		Dialect:        billingceiling.DialectTranscription,
		ModelKey:       model.key,
		Catalog:        creditgate.CatalogOf(model.providerModel, nil),
		ProviderKey:    model.providerName(),
		Units:          billingceiling.Units{AudioInputSeconds: seconds, Requests: 1},
		Limit:          m.limitRequest(model, sourceTranscription, 0),
	}
	return m.open(ctx, model, sourceTranscription, req, 0)
}

// observeRealtimeLegacy counts a realtime admission under
// PRICE_SOURCE=shadow as realtime_legacy (stage hold): realtime is priced
// from provider_models.pricing in every mode until its own cutover
// (decision D-6a2), so shadow compares nothing for it and never counts it
// a match. Outside shadow it counts nothing.
func observeRealtimeLegacy() {
	if pricesource.Current().Mode() == pricesource.Shadow {
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultRealtimeLegacy)
	}
}

func (m *meter) limitRequest(model pricedModel, source string, input int64) billingadmission.LimitReserveRequest {
	return billingadmission.LimitReserveRequest{
		UserID:             m.userID,
		OrganizationID:     m.orgID,
		Provider:           model.providerName(),
		Model:              strings.ToLower(model.key),
		Source:             source,
		EstimatedInputToks: input,
	}
}

func (m *meter) open(ctx context.Context, model pricedModel, source string, req creditgate.Request, estimate int64) (*ticket, error) {
	observeRealtimeLegacy()
	if m.refuse != nil {
		if err := m.refuse(req); err != nil {
			return nil, err
		}
	}
	t, err := m.gate.Admit(ctx, m.c, req)
	if err != nil {
		return nil, err
	}
	return &ticket{m: m, model: model, source: source, t: t, estimate: estimate, opened: time.Now()}, nil
}

// dispatch runs send as the turn's provider call (saga S5-S7). For a turn
// core starts, send writes response.create upstream; for one the browser
// started over WebRTC it does nothing, the call already went out.
func (tk *ticket) dispatch(ctx context.Context, send func() error) error {
	ch := make(chan struct{})
	tk.mu.Lock()
	tk.dispatching = ch
	tk.mu.Unlock()
	err := tk.m.gate.Dispatch(ctx, tk.t, func(context.Context, uuid.UUID) error { return send() })
	tk.dispatched = err == nil
	close(ch)
	return err
}

// settledUsage is what one generation reported.
type settledUsage struct {
	known   bool
	turn    turnUsage
	seconds int64
	outcome billingsettle.Outcome
	status  string
	reason  string
}

// settle writes the generation's usage row and resolves its attempt. Called
// once per ticket; a second call does nothing.
func (tk *ticket) settle(ctx context.Context, u settledUsage) {
	if tk == nil || !tk.claimDone() {
		return
	}
	if tk.m.observe != nil {
		tk.m.observe(tk, u)
	}
	if !tk.awaitDispatch() {
		tk.abandonLocked(ctx, "the generation was never started upstream")
		return
	}
	event := tk.event(u)
	obs := creditgate.SettleOutcome{
		Outcome:         u.outcome,
		ServingProvider: tk.model.providerName(),
		UsageKnown:      u.known,
		Usage:           event,
	}
	if u.known {
		obs.PromptTokens = int(u.turn.TextInput)
		obs.CompletionTokens = int(u.turn.TextOutput)
		obs.CacheReadTokens = int(u.turn.TextCached)
		obs.AudioInputTokens = u.turn.AudioInput
		obs.AudioCacheReadTokens = u.turn.AudioCached
		obs.AudioOutputTokens = u.turn.AudioOutput
		obs.ImageInputTokens = u.turn.ImageInput
		obs.ImageCacheReadTokens = u.turn.ImageCached
		obs.AudioInputSeconds = u.seconds
	}
	report, err := tk.m.gate.Settle(ctx, tk.t, obs)
	if err != nil {
		log.Error().Err(err).Str("session", tk.m.sessionID).Str("model", tk.model.key).
			Msg("[realtime] could not settle the generation synchronously; the finalizer will resolve it")
	}
	if report.LimitSettled {
		return
	}
	// A bypassed ticket whose row was not written: this is the only place
	// left to discharge its usage-limit reservation.
	group := tk.t.ReservationGroupID()
	if u.known {
		usagelimitguard.FinalizeActualGroup(context.WithoutCancel(ctx), tk.m.limits, group, event.TotalTokens, event.CostUSD)
		return
	}
	usagelimitguard.FinalizeGroup(context.WithoutCancel(ctx), tk.m.limits, group,
		usagelimits.Amount{Requests: 1, TotalTokens: tk.estimate})
}

// abandon hands back a generation that never started.
func (tk *ticket) abandon(ctx context.Context, reason string) {
	if tk == nil || !tk.claimDone() {
		return
	}
	tk.abandonLocked(ctx, reason)
}

// claimDone marks the ticket resolved; false when it already was.
func (tk *ticket) claimDone() bool {
	tk.mu.Lock()
	defer tk.mu.Unlock()
	if tk.done {
		return false
	}
	tk.done = true
	return true
}

func (tk *ticket) abandonLocked(ctx context.Context, reason string) {
	bg := context.WithoutCancel(ctx)
	usagelimitguard.CancelGroup(bg, tk.m.limits, tk.t.ReservationGroupID())
	tk.m.gate.AbandonBeforeDispatch(bg, tk.t, reason)
}

// event is the usage row the settlement writes. The token columns carry the
// whole turn (text plus audio plus image); the money is rated per class.
func (tk *ticket) event(u settledUsage) usagetracking.UsageEvent {
	status := 200
	reported := u.known
	e := usagetracking.UsageEvent{
		UserID:           tk.m.userID,
		OrganizationID:   tk.m.orgID,
		Model:            tk.model.key,
		Provider:         tk.model.providerName(),
		RoutingTarget:    tk.model.upstream,
		Source:           tk.source,
		Stream:           true,
		ExecutionID:      tk.t.UsageExecutionID(),
		RecordTokenUsage: true,
		Status:           &status,
		UsageReported:    &reported,
		FinishReason:     u.status,
		TeamID:           usagetracking.PrincipalTeamID(tk.m.c.Request.Context()),
	}
	if u.reason != "" {
		e.FinishReason = u.reason
	}
	if !u.known && e.FinishReason == "" {
		e.FinishReason = "usage_not_reported"
	}
	if u.outcome == billingsettle.OutcomeProviderErrorAfterWork {
		e.ErrorClass = "upstream_error"
	}
	if u.outcome == billingsettle.OutcomeClientDisconnect {
		e.ErrorClass = "client_cancelled"
	}
	d := int(time.Since(tk.opened).Milliseconds())
	e.DurationMS = &d
	if u.known {
		e.InputTokens = int(u.turn.TextInput + u.turn.AudioInput + u.turn.ImageInput)
		e.CacheReadTokens = int(u.turn.TextCached + u.turn.AudioCached + u.turn.ImageCached)
		e.OutputTokens = int(u.turn.TextOutput + u.turn.AudioOutput)
		e.TotalTokens = e.InputTokens + e.CacheReadTokens + e.OutputTokens
		// The catalog estimate prices text tokens only, so an unbilled row
		// carries its own rated cost; a billed one is overwritten by the
		// settlement's charge.
		// The cost to serve is the same legacy lines in every PRICE_SOURCE
		// mode: realtime stays on legacy pricing (D-6a2).
		if cost, ok := rateLines(tk.model.providerModel, u); ok {
			e.CostUSD = cost
			e.HasExplicitCost = true
			e.ProviderCostUSD = &cost
		}
	}
	// Every turn of a session, call or speech request runs under one HTTP
	// request id, and an unpartitioned token_usage keeps request_id unique
	// (the schema widens it only when it partitions the table), so a second turn
	// under the shared id was dropped as a replay. Each row is keyed by its
	// own turn instead; the session id below still groups them, and the
	// HTTP request id the client saw is kept as the upstream request id, as
	// passthrough keeps it, so a row still joins the gateway's logs.
	turnID := uuid.NewString()
	if e.ExecutionID != nil {
		turnID = e.ExecutionID.String()
	}
	e.RequestID = &turnID
	var meta usagemeta.Meta
	if tk.m.meta != nil {
		meta = *tk.m.meta
	} else if tk.m.c != nil {
		meta = usagemeta.Collect(tk.m.c)
	}
	meta.Apply(&e)
	if meta.RequestID != nil {
		e.UpstreamRequestID = usagemeta.UpstreamRequestID(nil, *meta.RequestID)
	}
	// The attribution carries the session id a client put in its own body; a
	// realtime session's id groups its turns instead.
	e.ClientSessionID = &tk.m.sessionID
	return e
}

// rateLines prices reported usage at the provider model's lines.
func rateLines(pm *domainmodel.ProviderModel, u settledUsage) (decimal.Decimal, bool) {
	if pm == nil || len(pm.Pricing.Lines) == 0 {
		return decimal.Zero, false
	}
	units := routingcost.Units{
		domainmodel.Per1KPromptTokens:      u.turn.TextInput,
		domainmodel.Per1KCacheReadTokens:   u.turn.TextCached,
		domainmodel.Per1KCompletionTokens:  u.turn.TextOutput,
		domainmodel.Per1KAudioInputTokens:  u.turn.AudioInput,
		domainmodel.Per1KAudioOutputTokens: u.turn.AudioOutput,
		domainmodel.Per1KImageInputTokens:  u.turn.ImageInput,
		domainmodel.Per1KAudioInputSeconds: u.seconds,
	}
	// The cached classes fall back to their uncached rate, as rating does.
	addOr := func(primary, fallback domainmodel.PriceUnit, n int64) {
		if n <= 0 {
			return
		}
		for _, l := range pm.Pricing.Lines {
			if l.Unit == primary {
				units[primary] += n
				return
			}
		}
		units[fallback] += n
	}
	addOr(domainmodel.Per1KAudioCacheReadTokens, domainmodel.Per1KAudioInputTokens, u.turn.AudioCached)
	addOr(domainmodel.Per1KImageCacheReadTokens, domainmodel.Per1KImageInputTokens, u.turn.ImageCached)
	q := routingcost.Calculate(pm.Pricing, units)
	if q.Completeness == "unknown" {
		return decimal.Zero, false
	}
	return q.Amount, true
}

// outcomeOf classifies a response.done status.
func outcomeOf(status string) billingsettle.Outcome {
	switch status {
	case "failed":
		return billingsettle.OutcomeProviderErrorAfterWork
	case "cancelled":
		return billingsettle.OutcomeClientDisconnect
	default:
		return billingsettle.OutcomeProviderSuccess
	}
}
