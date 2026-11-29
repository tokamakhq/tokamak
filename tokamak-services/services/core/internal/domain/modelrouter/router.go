package modelrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"tokamak/core/internal/domain/accesspolicy"
	domainmodel "tokamak/core/internal/domain/model"
)

// Classifier answers the tier question. The production implementation calls
// a `jev` provider's /systemone through the ordinary provider forward.
type Classifier interface {
	Classify(ctx context.Context, req ClassifyRequest) (*Classification, error)
}

// ClassifyRequest is one tier question about one state.
type ClassifyRequest struct {
	// Model is the classifier's catalog id (e.g. jev/jev-latest); the
	// implementation resolves it and sends the provider's own id.
	Model    string
	State    State
	Question ChoiceQuestion
	// Extra are further questions asked in the SAME call, by id (the kind of
	// work, TaskQuestionID). One call per request whatever it asks: the
	// classifier bills the state once and each question's own tokens.
	Extra   map[string]ChoiceQuestion
	Timeout time.Duration
}

// Classification is the classifier's answer to the tier question.
type Classification struct {
	Choice        string
	Confidence    float64
	Probabilities map[string]float64
	// Version is the model that answered, as the provider reports it
	// (jev-latest is an alias; the response names jev-1.13.0).
	Version     string
	InputTokens int
	Latency     time.Duration
	// Extra holds the answers to ClassifyRequest.Extra that came back, by id.
	Extra map[string]ChoiceAnswer
}

// Resolver finds the provider model that would serve a catalog id — the same
// resolution the dialect handlers run, so a candidate that passes here is one
// the handler can dispatch.
type Resolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// Subject is who the request is for, the attach points access policies use.
type Subject struct {
	OrganizationID uint
	TeamID         *uint
	UserID         uint
	APIKeyID       string
}

// AccessPolicies loads the enabled access policies that apply to a subject.
type AccessPolicies interface {
	Load(ctx context.Context, subject Subject) (accesspolicy.Set, error)
}

// Request is one auto-routed request.
type Request struct {
	Subject Subject
	Dialect Dialect
	Body    []byte
	// EstimatedInputTokens sizes the request against candidate context
	// windows (0 skips the check).
	EstimatedInputTokens int
	// CacheOnly answers from an earlier classification of the same turns or
	// else takes the fallback tier, never calling the classifier: for calls
	// that generate nothing (count_tokens), where a classifier call would be
	// cost with no generation to justify it.
	CacheOnly bool
	// Continuation is set when the request continues state a provider holds
	// (a Responses previous_response_id).
	Continuation *Continuation
	// Session is the conversation id the client attached (a session header,
	// Claude Code's metadata.user_id session, Codex's prompt_cache_key). Empty
	// when it sent none; the conversation's first human turn identifies it
	// then.
	Session string
	// PreviousModel stands in for the session memory: the model that served
	// the previous turn. The admin preview sets it to try a follow-up; live
	// requests leave it empty and the router remembers.
	PreviousModel string
}

// Continuation is what is known about the conversation a request continues.
// The provider holds that conversation, so the request stays on the model
// that produced it when that model is still one of the policy's candidates,
// and otherwise on that provider; its own text ("yes, do it") is not enough to
// judge the conversation by.
type Continuation struct {
	// Model is the catalog model that produced the previous response; empty
	// when unknown.
	Model string
	// ProviderID is the provider that holds the conversation; 0 when unknown.
	ProviderID uint
}

// Reason says how the tier was chosen.
type Reason string

const (
	// ReasonClassified: the classifier's tier, at or above the confidence floor.
	ReasonClassified Reason = "classified"
	// ReasonLowConfidence: the classifier's tier was below the floor, so the
	// next stronger tier was used — uncertainty escalates, it never
	// downgrades.
	ReasonLowConfidence Reason = "low_confidence_escalated"
	// ReasonClassifierFailed: no usable answer (error, timeout, unknown
	// option); the fallback tier was used.
	ReasonClassifierFailed Reason = "classifier_failed"
	// ReasonNoRequestText: the body held no human text to judge.
	ReasonNoRequestText Reason = "no_request_text"
	// ReasonClassifierSkipped: a CacheOnly request whose turns had not been
	// classified yet; the fallback tier was used.
	ReasonClassifierSkipped Reason = "classifier_skipped"
	// ReasonContinuation: the request continues a conversation, so it stays on
	// the model that produced the previous response.
	ReasonContinuation Reason = "continuation"
	// ReasonCorrectionEscalated: the request corrects the previous answer, so
	// it started one tier above the tier that answer came from (or on the
	// strongest, when it came from there) instead of the lower tier the
	// classifier chose (Policy.EscalateOnCorrection).
	ReasonCorrectionEscalated Reason = "correction_escalated"
)

// Why a model other than the tier's first servable one served.
const (
	PickedByStrength  = "strength"
	PickedByNativeAPI = "native_api"
)

// Candidate rejection reasons.
const (
	RejectUnavailable   = "unavailable"
	RejectNotGenerative = "not_generative"
	RejectAccessPolicy  = "access_policy"
	RejectContextWindow = "context_window"
	// RejectOtherProvider: a continuation's conversation is held by another
	// provider.
	RejectOtherProvider = "other_provider"
)

// maxRecordedRejections bounds the routing record; a policy has at most
// MaxTiers*MaxModelsPerTier candidates.
const maxRecordedRejections = 16

// Rejection is a candidate the router passed over, and why.
type Rejection struct {
	Model  string `json:"model"`
	Tier   string `json:"tier"`
	Reason string `json:"reason"`
}

// Decision is what the router chose and why. It is recorded as
// token_usage.routing_decision.model_route and returned by the admin preview.
type Decision struct {
	Requested string `json:"requested"`
	Model     string `json:"model"`
	Tier      string `json:"tier"`
	// TierRank is Tier's position in the policy, 0 = the cheapest. Tier names
	// are the administrator's; the rank is what orders them in a report.
	TierRank              int                `json:"tier_rank"`
	ClassifiedTier        string             `json:"classified_tier,omitempty"`
	Reason                Reason             `json:"reason"`
	Confidence            *float64           `json:"confidence,omitempty"`
	Probabilities         map[string]float64 `json:"probabilities,omitempty"`
	Classifier            string             `json:"classifier"`
	ClassifierVersion     string             `json:"classifier_version,omitempty"`
	ClassifierLatencyMS   int64              `json:"classifier_latency_ms,omitempty"`
	ClassifierInputTokens int                `json:"classifier_input_tokens,omitempty"`
	ClassifierError       string             `json:"classifier_error,omitempty"`
	// Task is the kind of work the classifier named (Policy.Tasks), and its
	// confidence; absent when the policy names none or the call failed.
	// TaskApplied: the confidence reached the policy's floor, so the tier's
	// strengths ordered its candidates.
	Task           string   `json:"task,omitempty"`
	TaskConfidence *float64 `json:"task_confidence,omitempty"`
	TaskApplied    bool     `json:"task_applied,omitempty"`
	// PickedBy says why this model served rather than the tier's first
	// servable candidate: PickedByStrength or PickedByNativeAPI; empty when the
	// tier's own order decided.
	PickedBy string `json:"picked_by,omitempty"`
	// Correction: the classifier judged this follow-up a complaint, correction
	// or retry of an earlier answer; CorrectionProbability is its answer. The
	// question is asked only when the request has earlier turns, so both are
	// absent on a conversation's first turn.
	Correction            bool     `json:"correction,omitempty"`
	CorrectionProbability *float64 `json:"correction_probability,omitempty"`
	// PreviousModel, PreviousTier and PreviousTierRank are how the session's
	// previous human turn was routed, when this replica remembers it. A
	// correction is evidence against that route, not this one.
	PreviousModel    string `json:"previous_model,omitempty"`
	PreviousTier     string `json:"previous_tier,omitempty"`
	PreviousTierRank *int   `json:"previous_tier_rank,omitempty"`
	// Sticky: the previous turn's model served instead of the other model, of
	// the same or a cheaper tier, the walk chose — the request reached the
	// policy's StickyMinContextTokens, and switching would forfeit its prompt
	// cache. Absent when the walk chose the previous model by itself.
	Sticky bool `json:"sticky,omitempty"`
	// Cached: the classification was reused from an earlier request with the
	// same human turns — every tool-loop turn after the first — or, with
	// Coalesced, shared with a concurrent request that was already asking.
	// Either way this request carries no classifier usage. Of the requests
	// sharing one call, exactly one is not Cached and carries its tokens and
	// latency: the first to receive the answer, even when the request that
	// started the call has gone away.
	Cached bool `json:"cached,omitempty"`
	// Coalesced: the classification was the answer to an identical concurrent
	// request's call, which this one waited for instead of calling again.
	Coalesced     bool   `json:"coalesced,omitempty"`
	PolicyScope   string `json:"policy_scope"`
	PolicyVersion int    `json:"policy_version"`
	// AccessPolicyObserved: an observe-mode access policy would have refused
	// the chosen model. It was dispatched, as observe mode means.
	AccessPolicyObserved bool `json:"access_policy_observed,omitempty"`
	// ContextWindowIgnored: no candidate's declared context window fit the
	// request estimate, so the window check was waived rather than refusing a
	// request whose estimate (bytes/4) may overstate it.
	ContextWindowIgnored bool `json:"context_window_ignored,omitempty"`
	// ContinuationUnpinned: the request continues a conversation, but no
	// candidate is served by the provider that holds it, so it was routed
	// without the pin — the upstream answers as it would a direct request.
	ContinuationUnpinned bool        `json:"continuation_unpinned,omitempty"`
	Rejected             []Rejection `json:"rejected,omitempty"`
	// BaselineModel is what the request would have run on had every request
	// gone to the strongest tier: the model itself when it did, otherwise that
	// tier's first candidate this request did not find unservable. The usage
	// writer prices the request's tokens at it (baseline_cost_usd), which is
	// how a report shows what routing saved. Empty when there is no such
	// candidate.
	BaselineModel string `json:"baseline_model,omitempty"`
}

// JSON renders the decision for the routing record.
func (d *Decision) JSON() json.RawMessage {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil
	}
	return raw
}

// NoCandidateError means the policy is enabled but no candidate could serve
// the request. Denied is true when every candidate was refused by an access
// policy, so the caller can answer 403 rather than 503.
type NoCandidateError struct {
	Denied   bool
	Rejected []Rejection
}

func (e *NoCandidateError) Error() string {
	if e.Denied {
		return fmt.Sprintf("%s: no candidate model is permitted by the organization's access policies", VirtualModelID)
	}
	return fmt.Sprintf("%s: no candidate model is available", VirtualModelID)
}

const (
	classificationCacheSize = 8192
	// classificationCacheTTL is how long a classification outlives its last
	// use: every tool-loop request of one human message reuses the first
	// classification, which keeps the turn on one model (the classifier is
	// stable but not bit-identical). Each reuse extends it, so an agent turn
	// that runs longer than the TTL is not reclassified halfway through.
	classificationCacheTTL = 15 * time.Minute
	// classificationCacheMaxAge caps that extension, so an answer from a
	// classifier version an alias (jev-latest) has since moved past is not
	// kept alive forever by a busy key.
	classificationCacheMaxAge = time.Hour
	maxClassifierErrorLen     = 200
	// classifierBackoff is how long a failed classifier is skipped. Without it
	// an outage would make every request wait out the full timeout before
	// taking the fallback tier; with it the first failure pays and the rest go
	// straight to the fallback until the classifier is tried again.
	classifierBackoff = 30 * time.Second
	// accessPolicyCacheTTL bounds how long a subject's access policies are
	// reused. Nothing writes access policies through the API yet; the bound
	// is for the SQL edits operators make.
	accessPolicyCacheTTL = 15 * time.Second
)

// errClassifierSkipped is a CacheOnly request's cache miss.
var errClassifierSkipped = errors.New("not classified: this call generates nothing, and its turns had not been classified yet")

// Router chooses the model for `tokamak/auto` requests.
type Router struct {
	policies   *Service
	classifier Classifier
	resolver   Resolver
	access     AccessPolicies
	cache      *ttlCache[string, cachedClassification]
	accessSets *ttlCache[string, accesspolicy.Set]
	sessions   *sessionMemory
	now        func() time.Time

	flightMu sync.Mutex
	// flights are the classifier calls in progress, by classification cache
	// key: an identical concurrent miss waits for the call already asking
	// instead of making its own (classifyShared).
	flights map[string]*classifyFlight

	backoffMu sync.Mutex
	// backoff maps a policy's classifier (backoffKey) to the time it may be
	// tried again.
	backoff map[string]time.Time
}

// NewRouter wires the router. access may be nil (no access policies apply).
func NewRouter(policies *Service, classifier Classifier, resolver Resolver, access AccessPolicies) *Router {
	return &Router{
		policies:   policies,
		classifier: classifier,
		resolver:   resolver,
		access:     access,
		cache:      newSlidingTTLCache[string, cachedClassification](classificationCacheSize, classificationCacheTTL, classificationCacheMaxAge, nil),
		accessSets: newTTLCache[string, accesspolicy.Set](classificationCacheSize, accessPolicyCacheTTL, nil),
		sessions:   newSessionMemory(nil),
		now:        time.Now,
		backoff:    map[string]time.Time{},
		flights:    map[string]*classifyFlight{},
	}
}

// Enabled reports whether the organization can use the virtual model; the
// model listing asks it before advertising `tokamak/auto`.
func (r *Router) Enabled(ctx context.Context, organizationID uint) (*Policy, bool) {
	if r == nil || r.policies == nil {
		return nil, false
	}
	p, err := r.policies.Effective(ctx, organizationID)
	if err != nil || p == nil || !p.Enabled {
		return nil, false
	}
	return p, true
}

// Route chooses a model for a request that named VirtualModelID. It returns
// (nil, nil) when the subject's organization has no enabled policy — the
// caller then resolves the id as it would any other, which is the same 404 a
// deployment without the router gives.
func (r *Router) Route(ctx context.Context, req Request) (*Decision, error) {
	if r == nil || r.policies == nil {
		return nil, nil
	}
	policy, err := r.policies.Effective(ctx, req.Subject.OrganizationID)
	if err != nil {
		return nil, err
	}
	if policy == nil || !policy.Enabled {
		return nil, nil
	}
	d, err := r.route(ctx, policy, req, true)
	observeDecision(d, err)
	return d, err
}

// Preview runs a policy — saved or a draft — against a request without
// forwarding it or touching the classification cache or the session memory.
func (r *Router) Preview(ctx context.Context, policy *Policy, req Request) (*Decision, error) {
	return r.route(ctx, policy, req, false)
}

// route decides one request. live is false for a preview, which reads and
// writes no cache, backoff or session memory.
func (r *Router) route(ctx context.Context, policy *Policy, req Request, live bool) (*Decision, error) {
	d := &Decision{
		Requested:     VirtualModelID,
		Classifier:    policy.ClassifierModel,
		PolicyScope:   policy.Scope(),
		PolicyVersion: policy.Version,
	}
	set, err := r.accessPolicies(ctx, req.Subject)
	if err != nil {
		// Fail closed: without the policies, the router cannot show the
		// model it would dispatch is permitted.
		return nil, fmt.Errorf("load access policies: %w", err)
	}
	turns := humanTurnsOf(req.Dialect, req.Body)
	var session sessionRef
	if live {
		session = refOf(req.Subject, req.Session, turns)
	}
	prevRank := r.previousTurn(policy, req, session, d)

	var pin uint
	if c := req.Continuation; c != nil {
		pin = c.ProviderID
		if r.keepConversationModel(ctx, policy, c, set, req.EstimatedInputTokens, d) {
			return r.decided(ctx, policy, req, set, session, d), nil
		}
	}

	start := policy.FallbackIndex()
	prefs := preference{dialect: req.Dialect, native: policy.PreferNativeAPI}
	state := stateOf(turns)
	if state.Empty() {
		d.Reason = ReasonNoRequestText
	} else if cls, src, err := r.classify(ctx, policy, req.Subject, state, live, req.CacheOnly); errors.Is(err, errClassifierSkipped) {
		d.Reason = ReasonClassifierSkipped
	} else if err != nil {
		d.Reason = ReasonClassifierFailed
		d.ClassifierError = truncate(err.Error(), maxClassifierErrorLen)
	} else if i := policy.TierIndex(strings.ToLower(strings.TrimSpace(cls.Choice))); i < 0 {
		d.Reason = ReasonClassifierFailed
		d.ClassifierError = truncate(fmt.Sprintf("classifier chose %q, which is not a tier", cls.Choice), maxClassifierErrorLen)
	} else {
		confidence := cls.Confidence
		d.ClassifiedTier = policy.Tiers[i].Name
		d.Confidence = &confidence
		d.Probabilities = cls.Probabilities
		d.ClassifierVersion = cls.Version
		d.Cached = src != sourceCalled
		d.Coalesced = src == sourceCoalesced
		// A cached or shared answer cost nothing this time; only the call that
		// made it carries its tokens and latency, so summing them counts each
		// once.
		if !d.Cached {
			d.ClassifierInputTokens = cls.InputTokens
			d.ClassifierLatencyMS = cls.Latency.Milliseconds()
		}
		d.Reason = ReasonClassified
		start = i
		if confidence < policy.MinConfidence && i < len(policy.Tiers)-1 {
			start = i + 1
			d.Reason = ReasonLowConfidence
		}
		if ans, ok := cls.Extra[TaskQuestionID]; ok {
			if task := strings.ToLower(strings.TrimSpace(ans.Choice)); policy.TaskIndex(task) >= 0 {
				taskConfidence := ans.Confidence
				d.Task, d.TaskConfidence = task, &taskConfidence
				if taskConfidence >= policy.TaskMinConfidence {
					d.TaskApplied = true
					prefs.task = task
				}
			}
		}
		if ans, ok := cls.Extra[CorrectionQuestionID]; ok && ans.Noul != nil {
			p := *ans.Noul
			d.CorrectionProbability = &p
			d.Correction = p >= correctionThreshold
		}
	}

	// A correction says the previous answer was not good enough: start above
	// the tier that gave it — or on the strongest, when that gave it — unless
	// the classifier already chose higher.
	if d.Correction && policy.EscalateOnCorrection && prevRank >= 0 {
		if floor := min(prevRank+1, len(policy.Tiers)-1); start < floor {
			start = floor
			d.Reason = ReasonCorrectionEscalated
		}
	}
	err = r.pick(ctx, policy, start, set, req.EstimatedInputTokens, pin, prefs, d)
	var nc *NoCandidateError
	if pin != 0 && errors.As(err, &nc) {
		// Nothing on the provider that holds the conversation: route as a
		// fresh request rather than refuse; the upstream answers as it would
		// for a request naming that model.
		d.ContinuationUnpinned = true
		pin = 0
		err = r.pick(ctx, policy, start, set, req.EstimatedInputTokens, pin, prefs, d)
	}
	if err != nil {
		return d, err
	}
	r.stick(ctx, policy, req, set, pin, prevRank, d)
	return r.decided(ctx, policy, req, set, session, d), nil
}

// stick keeps a long conversation on the previous turn's model when the pick
// moved it to another model of the same tier or a cheaper one: that model
// holds the conversation's prompt cache, which the move would forfeit. A
// stronger tier still wins, and so does a correction — the person just said
// that model's answer was wrong. Sticky marks only the decisions it changed.
func (r *Router) stick(ctx context.Context, policy *Policy, req Request, set accesspolicy.Set, pin uint, prevRank int, d *Decision) {
	if d.Correction || prevRank < 0 || d.Model == d.PreviousModel || d.TierRank > prevRank ||
		policy.StickyMinContextTokens <= 0 || req.EstimatedInputTokens < policy.StickyMinContextTokens {
		return
	}
	reason, observed := r.check(ctx, d.PreviousModel, set, req.EstimatedInputTokens, pin)
	if reason != "" {
		return
	}
	d.Model, d.Tier, d.TierRank = d.PreviousModel, policy.Tiers[prevRank].Name, prevRank
	d.AccessPolicyObserved = observed
	d.ContextWindowIgnored = false
	d.PickedBy = ""
	d.Sticky = true
}

// previousTurn fills the decision's previous route — the preview's stated
// one, else the session memory's — and returns its tier in the policy, or -1
// when there is none or the policy no longer lists that model.
func (r *Router) previousTurn(policy *Policy, req Request, session sessionRef, d *Decision) int {
	prev := r.sessions.previous(session)
	if m := strings.ToLower(strings.TrimSpace(req.PreviousModel)); m != "" {
		prev = &sessionTurn{model: m, rank: -1}
	}
	if prev == nil {
		return -1
	}
	d.PreviousModel = prev.model
	hint := -1
	if prev.policyScope == policy.Scope() && prev.policyVersion == policy.Version {
		hint = prev.rank
	}
	rank := policy.modelTier(prev.model, hint)
	switch {
	case rank >= 0:
		d.PreviousTier, d.PreviousTierRank = policy.Tiers[rank].Name, &rank
	case prev.tier != "":
		// Recorded as it was routed; a policy edit has since dropped it.
		recorded := prev.rank
		d.PreviousTier, d.PreviousTierRank = prev.tier, &recorded
	}
	return rank
}

// decided completes a routed decision: the baseline for the report, and the
// route remembered for the session's next turn. A CacheOnly call generates no
// answer, so it is no turn to remember.
func (r *Router) decided(ctx context.Context, policy *Policy, req Request, set accesspolicy.Set, session sessionRef, d *Decision) *Decision {
	d.BaselineModel = r.baselineModel(ctx, policy, set, req.EstimatedInputTokens, d)
	if !req.CacheOnly {
		r.sessions.record(session, sessionTurn{
			model: d.Model, tier: d.Tier, rank: d.TierRank,
			policyScope: policy.Scope(), policyVersion: policy.Version,
		})
	}
	return d
}

// baselineModel names the always-strongest counterfactual for the routing
// record (Decision.BaselineModel): the model the request would have run on had
// every request gone to the strongest tier. A request served from that tier is
// its own baseline. Otherwise the strongest tier's candidates are taken in
// order and the first that passes the checks a pick applies wins — a candidate
// this request already refused is skipped without a second lookup, and one it
// never reached is checked now. An inactive or access-denied model could not
// have answered, and a saving priced against it is not one; it also has no
// catalog price, so every request below the strongest tier would go unpriced.
// Empty when no strongest candidate can serve.
func (r *Router) baselineModel(ctx context.Context, policy *Policy, set accesspolicy.Set, estimated int, d *Decision) string {
	strongest := len(policy.Tiers) - 1
	if strongest < 0 {
		return ""
	}
	if d.TierRank == strongest {
		return d.Model
	}
	refused := make(map[string]bool, len(d.Rejected))
	for _, rj := range d.Rejected {
		// A continuation's other-provider refusal says nothing about a fresh
		// request, which is what the baseline is.
		if rj.Reason != RejectOtherProvider {
			refused[rj.Model] = true
		}
	}
	for _, m := range policy.Tiers[strongest].Models {
		if refused[m] {
			continue
		}
		if reason, _ := r.check(ctx, m, set, estimated, 0); reason == "" {
			return m
		}
	}
	return ""
}

// keepConversationModel serves a continuation from the model that produced
// the previous response, when the policy still lists it and it still passes
// every check.
func (r *Router) keepConversationModel(ctx context.Context, policy *Policy, c *Continuation, set accesspolicy.Set, estimated int, d *Decision) bool {
	model := strings.ToLower(strings.TrimSpace(c.Model))
	if model == "" {
		return false
	}
	for ti, t := range policy.Tiers {
		for _, m := range t.Models {
			if m != model {
				continue
			}
			reason, observed := r.check(ctx, m, set, estimated, c.ProviderID)
			if reason != "" {
				return false
			}
			d.Model, d.Tier, d.TierRank, d.Reason = m, t.Name, ti, ReasonContinuation
			d.AccessPolicyObserved = observed
			return true
		}
	}
	return false
}

// accessPolicies loads a subject's policies, reusing a recent load.
func (r *Router) accessPolicies(ctx context.Context, s Subject) (accesspolicy.Set, error) {
	if r.access == nil {
		return accesspolicy.NewSet(), nil
	}
	team := uint(0)
	if s.TeamID != nil {
		team = *s.TeamID
	}
	key := fmt.Sprintf("%d|%d|%d|%s", s.OrganizationID, team, s.UserID, s.APIKeyID)
	if set, ok := r.accessSets.get(key); ok {
		return set, nil
	}
	set, err := r.access.Load(ctx, s)
	if err != nil {
		return accesspolicy.Set{}, err
	}
	r.accessSets.put(key, set)
	return set, nil
}

// pick walks the candidates from the start tier upward (stronger), then
// downward, and takes the first one every check passes. A candidate refused
// only for its context window is kept as a last resort: the request estimate
// is bytes/4 of the JSON body and overstates real tokens, so refusing every
// candidate on it alone would turn a servable request into an error.
func (r *Router) pick(ctx context.Context, policy *Policy, start int, set accesspolicy.Set, estimated int, pin uint, prefs preference, d *Decision) error {
	order := make([]int, 0, len(policy.Tiers))
	for i := start; i < len(policy.Tiers); i++ {
		order = append(order, i)
	}
	for i := start - 1; i >= 0; i-- {
		order = append(order, i)
	}

	var rejected []Rejection
	denied, considered := 0, 0
	var lastResort *Rejection
	var lastResortRank int
	var lastResortObserved bool
	for _, ti := range order {
		tier := policy.Tiers[ti]
		for _, m := range prefs.order(tier) {
			considered++
			reason, observed := r.check(ctx, m, set, estimated, pin)
			if reason == "" {
				d.Model, d.Tier, d.TierRank = m, tier.Name, ti
				d.AccessPolicyObserved = observed
				d.Rejected = capRejections(rejected)
				d.PickedBy = prefs.pickedBy(tier, m, d.Rejected)
				return nil
			}
			if reason == RejectAccessPolicy {
				denied++
			}
			if reason == RejectContextWindow && lastResort == nil {
				lastResort = &Rejection{Model: m, Tier: tier.Name}
				lastResortRank = ti
				lastResortObserved = observed
			}
			rejected = append(rejected, Rejection{Model: m, Tier: tier.Name, Reason: reason})
		}
	}
	if lastResort != nil {
		d.Model, d.Tier, d.TierRank = lastResort.Model, lastResort.Tier, lastResortRank
		d.AccessPolicyObserved = lastResortObserved
		d.ContextWindowIgnored = true
		d.Rejected = capRejections(rejected)
		return nil
	}
	d.Rejected = capRejections(rejected)
	return &NoCandidateError{Denied: considered > 0 && denied == considered, Rejected: d.Rejected}
}

// preference orders a tier's candidates for one request: those strong at the
// classified kind of work first, then — when the policy prefers the request's
// native API — that API's model family, then the tier's own order. The sort
// is stable, so within each group the administrator's order stands.
type preference struct {
	task    string
	dialect Dialect
	native  bool
}

func (p preference) order(tier Tier) []string {
	if p.task == "" && !p.native {
		return tier.Models
	}
	out := append([]string(nil), tier.Models...)
	sort.SliceStable(out, func(i, j int) bool { return p.rank(tier, out[i]) < p.rank(tier, out[j]) })
	return out
}

func (p preference) rank(tier Tier, model string) int {
	rank := 0
	if !tier.StrongAt(model, p.task) {
		rank += 2
	}
	if p.native && !nativeAPI(model, p.dialect) {
		rank++
	}
	return rank
}

// pickedBy says why model served rather than the tier's own first choice: the
// first of its candidates in listed order this request did not reject. Equal
// means the order decided (""), whatever the preferences were.
func (p preference) pickedBy(tier Tier, model string, rejected []Rejection) string {
	refused := make(map[string]bool, len(rejected))
	for _, rj := range rejected {
		if rj.Tier == tier.Name {
			refused[rj.Model] = true
		}
	}
	for _, m := range tier.Models {
		if refused[m] {
			continue
		}
		if m == model {
			return ""
		}
		break
	}
	if tier.StrongAt(model, p.task) {
		return PickedByStrength
	}
	if p.native && nativeAPI(model, p.dialect) {
		return PickedByNativeAPI
	}
	return ""
}

// nativeAPI reports whether model belongs to the family whose API the
// dialect is: Anthropic's for Messages, OpenAI's for Responses. Chat
// Completions is the second API of nearly every family, so nothing is native
// to it. The catalog id's vendor prefix is the signal — providers are no help,
// since one router provider commonly serves every family on every API.
func nativeAPI(model string, dialect Dialect) bool {
	switch dialect {
	case DialectMessages:
		return strings.HasPrefix(model, "anthropic/")
	case DialectResponses:
		return strings.HasPrefix(model, "openai/")
	default:
		// values not listed above need no handling here
	}
	return false
}

// check returns the rejection reason for one candidate ("" when it passes)
// and whether an observe-mode access policy flagged it. pin, when not 0, is
// the provider a continuation's conversation lives on.
func (r *Router) check(ctx context.Context, modelID string, set accesspolicy.Set, estimated int, pin uint) (string, bool) {
	if r.resolver == nil {
		return RejectUnavailable, false
	}
	pm, provider, err := r.resolver.SelectProviderModelForModelPublicID(ctx, modelID)
	if err != nil || pm == nil || provider == nil {
		return RejectUnavailable, false
	}
	if provider.Kind == domainmodel.ProviderJev {
		return RejectNotGenerative, false
	}
	if pin != 0 && provider.ID != pin {
		return RejectOtherProvider, false
	}
	decision := set.AllowsModel(pm.ModelPublicID, provider.PublicID)
	if !decision.Allowed && decision.Enforced {
		return RejectAccessPolicy, false
	}
	observed := !decision.Allowed
	if estimated > 0 && pm.TokenLimits != nil && pm.TokenLimits.ContextLength > 0 && estimated > pm.TokenLimits.ContextLength {
		return RejectContextWindow, observed
	}
	return "", observed
}

func capRejections(r []Rejection) []Rejection {
	if len(r) > maxRecordedRejections {
		return r[:maxRecordedRejections]
	}
	return r
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
