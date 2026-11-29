package insightsummarizer

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/insightsummary"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/infra/inference"
)

// ModelResolver picks the provider row that serves a catalog model id — the
// same selection /v1/chat/completions makes (active provider models, live
// providers, routing cost). handlers/models.ProviderHandler is the one
// production implementation.
type ModelResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// OrganizationModels answers the internal model a platform administrator
// chose for an organization in the console ("" when none). The organization
// service is the one production implementation.
type OrganizationModels interface {
	ResolveInternalModel(ctx context.Context, orgID *uint) string
}

// Forwarder is the one upstream call, the same one every /v1 dialect handler
// makes: it selects the endpoint, applies the credential in the provider's
// scheme, reserves capacity, parks a 429 and rotates credentials through
// RetryCredential. inference.InferenceProvider is the production
// implementation; the generator never builds an upstream client of its own.
type Forwarder interface {
	ForwardPassthrough(ctx context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error)
}

// PoolSession is one request's walk through the Claude Pool credential order:
// the surface of *claudepool.Session the generator drives, exactly as the
// /v1/messages handler does.
type PoolSession interface {
	Credential() *credentialsource.Credential
	Observe(ctx context.Context, obs claudepool.Observation)
	Next(ctx context.Context, obs claudepool.Observation) (*credentialsource.Credential, bool)
}

// PoolSessions opens a PoolSession for a native Anthropic provider, or nil when
// the pool does not apply — off, not an anthropic provider, endpoint not on
// the allowlist, organization not opted in, or a request shape a pooled
// subscription token would reject. nil is the provider-key path.
type PoolSessions interface {
	Begin(ctx context.Context, req claudepool.BeginRequest) PoolSession
}

// ClaudePoolSessions adapts the Claude Pool service. A nil service is a pool
// that never applies.
func ClaudePoolSessions(svc *claudepool.Service) PoolSessions { return claudePoolSessions{svc: svc} }

type claudePoolSessions struct{ svc *claudepool.Service }

func (p claudePoolSessions) Begin(ctx context.Context, req claudepool.BeginRequest) PoolSession {
	sess := p.svc.Begin(ctx, req)
	if sess == nil {
		return nil
	}
	return sess
}

const (
	// summaryMaxTokens bounds one answer. A session summary carries one line
	// per prompt, so a long session needs room: at 1500 a 60-prompt session
	// was cut mid-JSON and failed to parse on every sweep.
	summaryMaxTokens   = 4096
	summaryTemperature = 0.2
	// maxAnswerBytes bounds how much of an upstream answer is kept; a summary
	// is a few kilobytes of JSON.
	maxAnswerBytes = 1 << 20
)

// Routed is the Generator Insights runs in production. For each organization it
// answers with, in order:
//
//  1. the organization's internal model (organizations.internal_model), called
//     through the catalog → provider routing on the provider's credential;
//  2. the legacy external endpoint, when TOKAMAK_INSIGHTS_SUMMARY_BASE_URL,
//     _API_KEY and _MODEL are all set — unchanged from before organizations
//     could choose;
//  3. TOKAMAK_INSIGHTS_SUMMARY_MODEL alone, as a deployment-wide default routed
//     like (1);
//
// and insightsummary.ErrNoModel when none applies, so that organization is left
// unsummarised until an administrator picks a model for it.
//
// A routed call is the same forward the public routes make. The provider's
// kind picks the wire shape (dialect.go): Anthropic Messages for `anthropic`
// providers, whose native route may serve from the organization's Claude Pool
// — the session is opened with this request's real shape, so the pool applies
// exactly when it would for a caller posting the same body to /v1/messages —
// and OpenAI chat completions for everything else, which is how the Jan
// Router serves Claude, GPT/Codex and Gemini models alike.
type Routed struct {
	orgs         OrganizationModels
	resolver     ModelResolver
	forwarder    Forwarder
	pool         PoolSessions
	defaultModel string
	external     *Client
	timeout      time.Duration
}

var _ insightsummary.Generator = (*Routed)(nil)

// NewRouted wires the production generator. pool and external may be nil;
// defaultModel may be empty.
func NewRouted(orgs OrganizationModels, resolver ModelResolver, forwarder Forwarder, pool PoolSessions, defaultModel string, external *Client, timeout time.Duration) *Routed {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &Routed{orgs: orgs, resolver: resolver, forwarder: forwarder, pool: pool, defaultModel: strings.TrimSpace(defaultModel), external: external, timeout: timeout}
}

// RequiresOrganizationModel is true when nothing deployment-wide can answer,
// so only organizations with a chosen model are worth sweeping.
func (r *Routed) RequiresOrganizationModel() bool {
	return r.external == nil && r.defaultModel == ""
}

// Available reports whether Complete has something to call for the
// organization. A deployment-wide fallback answers without a lookup; only a
// deployment with none reads the organization's choice.
func (r *Routed) Available(ctx context.Context, organizationID uint) bool {
	if !r.RequiresOrganizationModel() {
		return true
	}
	return r.organizationModel(ctx, organizationID) != ""
}

func (r *Routed) organizationModel(ctx context.Context, organizationID uint) string {
	if r.orgs == nil || organizationID == 0 {
		return ""
	}
	id := organizationID
	return strings.TrimSpace(r.orgs.ResolveInternalModel(ctx, &id))
}

// Complete runs one exchange for the organization and returns the text and
// the catalog id of the model that answered.
func (r *Routed) Complete(ctx context.Context, organizationID uint, system, user string) (string, string, error) {
	if model := r.organizationModel(ctx, organizationID); model != "" {
		return r.routed(ctx, organizationID, model, system, user)
	}
	if r.external != nil {
		text, err := r.external.Complete(ctx, system, user)
		return text, r.external.Model(), err
	}
	if r.defaultModel != "" {
		return r.routed(ctx, organizationID, r.defaultModel, system, user)
	}
	return "", "", insightsummary.ErrNoModel
}

func (r *Routed) routed(ctx context.Context, organizationID uint, model, system, user string) (string, string, error) {
	if r.resolver == nil || r.forwarder == nil {
		return "", "", fmt.Errorf("summary model %q: provider routing is not available", model)
	}
	providerModel, provider, err := r.resolver.SelectProviderModelForModelPublicID(ctx, model)
	if err != nil {
		return "", "", fmt.Errorf("summary model %q: %w", model, err)
	}
	if providerModel == nil || provider == nil {
		return "", "", fmt.Errorf("summary model %q has no active provider", model)
	}
	// The provider's own id goes upstream, exactly as the chat handler's body
	// rewrite does; the catalog id is what the summary is stamped with.
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)
	if upstream == "" {
		upstream = model
	}
	d := dialectFor(provider)
	body, err := d.request(upstream, system, user)
	if err != nil {
		return "", "", err
	}

	// Native Anthropic providers may serve from the organization's Claude Pool.
	// The session is opened with this request's real shape (its first system
	// block is the summary instruction), so the pool takes part exactly when
	// it would for a caller posting the same body; nil is the provider key.
	var sess PoolSession
	if r.pool != nil && d.kind == dialectAnthropic.kind {
		orgID := organizationID
		sess = r.pool.Begin(ctx, claudepool.BeginRequest{
			OrgID:             &orgID,
			ProviderKind:      string(provider.Kind),
			ProviderEndpoints: providerEndpointURLs(provider),
			Shape:             claudepool.RequestShape{Model: model, UpstreamModel: upstream, FirstSystemBlock: system},
		})
	}
	req := inference.PassthroughRequest{
		Provider:       provider,
		Path:           d.path,
		Method:         http.MethodPost,
		Body:           body,
		Header:         http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}},
		Model:          upstream,
		CapacityTokens: trafficlimit.TokenReservation(body),
	}
	// Every upstream answer is observed exactly once, the /v1/messages rule: a
	// rejection the pool rotates past is observed in RetryCredential; one it
	// declines to rotate past is the final answer and is observed there too,
	// so the post-forward observation below must skip it.
	observedFinal := false
	if sess != nil {
		req.Credential = sess.Credential()
		req.RetryCredential = func(status int, header http.Header, errorBody string) (*credentialsource.Credential, bool) {
			obs := claudepool.ObservationFromResponse(status, header, errorBody)
			sess.Observe(ctx, obs)
			next, ok := sess.Next(ctx, obs)
			if !ok {
				observedFinal = true
			}
			return next, ok
		}
	}

	status, usage, raw, err := r.forward(ctx, req)
	if err != nil {
		return "", "", fmt.Errorf("summary model %q via %s: %w", model, provider.DisplayName, err)
	}
	if sess != nil && !observedFinal {
		sess.Observe(ctx, claudepool.ObservationFromResponse(status, usage.ResponseHeader, usage.ErrorBody))
	}
	text, err := d.parse(raw, status)
	if err != nil {
		return "", "", fmt.Errorf("summary model %q via %s: %w", model, provider.DisplayName, err)
	}
	log.Debug().Str("model", model).Str("provider", provider.DisplayName).Str("dialect", d.kind).
		Str("credential", string(credentialsource.SourceOf(usage.Credential))).
		Int("prompt_tokens", usage.PromptTokens).Int("completion_tokens", usage.CompletionTokens).
		Msg("[insights-summary] model answered")
	return text, model, nil
}

type forwardResult struct {
	status int
	usage  *inference.PassthroughUsage
	err    error
}

// forward runs the shared passthrough into memory and bounds how long the
// summariser waits for it. The forward's upstream context is detached from the
// caller's (it outlives a disconnected client so usage can be scraped), so the
// bound has to be enforced here: past it the answer is abandoned — the
// forward finishes on its own, bounded by the inference stream timeout, and
// the captures stay for a later sweep.
func (r *Routed) forward(ctx context.Context, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, []byte, error) {
	w := newMemoryWriter()
	done := make(chan forwardResult, 1)
	go func() {
		status, usage, err := r.forwarder.ForwardPassthrough(ctx, w, req)
		done <- forwardResult{status: status, usage: usage, err: err}
	}()
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return 0, nil, nil, res.err
		}
		if res.usage == nil {
			res.usage = &inference.PassthroughUsage{}
		}
		return res.status, res.usage, w.bytes(), nil
	case <-timer.C:
		return 0, nil, nil, fmt.Errorf("no answer within %s", r.timeout)
	case <-ctx.Done():
		return 0, nil, nil, ctx.Err()
	}
}

// providerEndpointURLs lists EVERY URL the provider row could route to — the
// endpoints list and base_url — because the forward falls back to base_url
// when the endpoint list is unhealthy, and the pool releases a secret only
// when all of them pass its host allowlist. Mirrors handlers/messages.
func providerEndpointURLs(p *domainmodel.Provider) []string {
	out := []string{}
	for _, ep := range p.GetEndpoints() {
		if ep.URL != "" {
			out = append(out, ep.URL)
		}
	}
	if p.BaseURL != "" {
		out = append(out, p.BaseURL)
	}
	return out
}

// memoryWriter is the http.ResponseWriter the forward streams into: a
// non-streaming answer collected in memory, capped at maxAnswerBytes. Writes
// past the cap report success so the copy runs to completion and usage is
// still scraped; the surplus is dropped.
type memoryWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newMemoryWriter() *memoryWriter { return &memoryWriter{header: http.Header{}} }

func (m *memoryWriter) Header() http.Header    { return m.header }
func (m *memoryWriter) WriteHeader(status int) { m.status = status }
func (m *memoryWriter) bytes() []byte          { return m.buf.Bytes() }
func (m *memoryWriter) Write(p []byte) (int, error) {
	if m.buf.Len() >= maxAnswerBytes {
		return len(p), nil
	}
	if room := maxAnswerBytes - m.buf.Len(); len(p) > room {
		m.buf.Write(p[:room])
		return len(p), nil
	}
	return m.buf.Write(p)
}
