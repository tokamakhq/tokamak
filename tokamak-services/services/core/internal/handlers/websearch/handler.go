// Package websearch serves POST /v1/web_search and POST /v1/web_fetch.
//
// The request and response are Tokamak's own format, the same whichever
// provider answers: the three providers share no field names, limits, filter
// syntax or response layout, so a raw forward would give callers three APIs
// behind one URL. This is a documented exception to the forwarding rule,
// which governs the model dialects; these routes are not model calls and
// touch no model request (docs/plans/web-search-fetch.md §2).
//
// Each call is admitted, dispatched and settled through the credit gate like
// any billed route, priced from the provider's own settings: per_web_search
// for a search, per_request for a fetch. A call that returns nothing or fails
// is released uncharged.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	domain "tokamak/core/internal/domain/websearch"
	"tokamak/core/internal/handlers/capturehook"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/guardrailhook"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/handlers/usagemeta"
)

const (
	executionIDHeader = "X-Tokamak-Execution-Id"
	maxBody           = 64 << 10
	sourceSearch      = "web_search"
	sourceFetch       = "web_fetch"
)

// selector picks the provider for a call (domain.Service).
type selector interface {
	Select(ctx context.Context, capability domainmodel.WebCapability, name string) (*domain.Selected, error)
}

// Handler serves the two routes.
type Handler struct {
	service selector
	hosts   domain.HostGuard
	gate    *creditgate.Gate
	limits  *usagelimits.Service
	// now is the clock (tests).
	now func() time.Time
	// observe, when set, sees every settlement (tests).
	observe func(creditgate.SettleOutcome)
}

// NewHandler is the DI constructor.
func NewHandler(service *domain.Service, hosts domain.HostGuard, gate *creditgate.Gate, limits *usagelimits.Service) *Handler {
	return &Handler{service: service, hosts: hosts, gate: gate, limits: limits, now: time.Now}
}

// SearchRequest is the body of POST /v1/web_search.
type SearchRequest struct {
	// Query is what to search for.
	Query string `json:"query" example:"open source llm router"`
	// MaxResults is how many results to return, 1 to the provider's
	// configured maximum. Default: 10, or the maximum if lower.
	MaxResults *int `json:"max_results,omitempty" example:"5"`
	// IncludeDomains restricts results to these domains (at most 20).
	IncludeDomains []string `json:"include_domains,omitempty"`
	// ExcludeDomains removes results from these domains (at most 20).
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	// PublishedAfter and PublishedBefore filter by publication date
	// (YYYY-MM-DD or RFC 3339).
	PublishedAfter  *string `json:"published_after,omitempty" example:"2026-01-01"`
	PublishedBefore *string `json:"published_before,omitempty"`
	// IncludeContent asks for each result's page text, where the provider
	// can return it with the search.
	IncludeContent bool `json:"include_content,omitempty"`
	// Provider names a configured provider by id, or by engine (serper, exa,
	// deepseek) when exactly one such provider exists. Default: the provider
	// the console marks as the default for search.
	Provider string `json:"provider,omitempty"`
	// ProviderOptions are passed to the answering provider only; each
	// provider refuses keys it does not accept.
	ProviderOptions map[string]any `json:"provider_options,omitempty" swaggertype:"object"`
}

// FetchRequest is the body of POST /v1/web_fetch.
type FetchRequest struct {
	// URL is the page to fetch: http or https, a public host, no credentials.
	URL string `json:"url" example:"https://example.com"`
	// MaxCharacters cuts the page's content, 1 to the provider's configured
	// maximum. Default: that maximum.
	MaxCharacters *int `json:"max_characters,omitempty" example:"20000"`
	// Provider is as for /v1/web_search, with the default for fetch.
	Provider string `json:"provider,omitempty"`
}

// Usage is the units a call consumed.
type Usage struct {
	Requests int `json:"requests" example:"1"`
}

// SearchResponse is the answer of POST /v1/web_search.
type SearchResponse struct {
	ID       string          `json:"id" example:"ws_0f9c…"`
	Object   string          `json:"object" example:"web_search"`
	Provider string          `json:"provider" example:"prov_abc123"`
	Results  []domain.Result `json:"results"`
	Usage    Usage           `json:"usage"`
}

// FetchResponse is the answer of POST /v1/web_fetch.
type FetchResponse struct {
	ID        string `json:"id" example:"wf_0f9c…"`
	Object    string `json:"object" example:"web_fetch"`
	Provider  string `json:"provider" example:"prov_abc123"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	Usage     Usage  `json:"usage"`
}

// ErrorResponse is the error shape of both routes.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the OpenAI-style error object.
type ErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Code    *string `json:"code"`
}

// Search handles POST /v1/web_search.
// @Summary Search the web
// @Description Searches the web through a web search provider configured in the admin console (Serper, Exa or DeepSeek). The request and response are the same whichever provider answers; `provider` picks one, otherwise the console's default for search answers. One successful search is billed at the provider's per-search price; a search with no results, or one that fails, is not charged. The settled generation id is in the `X-Tokamak-Execution-Id` header.
// @Tags Web API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body SearchRequest true "Search request"
// @Success 200 {object} SearchResponse
// @Failure 400 {object} ErrorResponse "Invalid request, unknown provider, or a filter the provider does not support"
// @Failure 402 {object} ErrorResponse "The organization cannot afford the call"
// @Failure 422 {object} ErrorResponse "max_results is above the provider's limit"
// @Failure 429 {object} ErrorResponse "Rate limited by Tokamak or by the provider"
// @Failure 502 {object} ErrorResponse "The provider failed"
// @Failure 503 {object} ErrorResponse "No web search provider is configured"
// @Router /v1/web_search [post]
func (h *Handler) Search(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	var body SearchRequest
	if !readBody(c, &body) {
		return
	}
	query := strings.TrimSpace(body.Query)
	if query == "" {
		writeError(c, http.StatusBadRequest, "query is required", "invalid_request")
		return
	}
	if utf8.RuneCountInString(query) > domain.MaxQueryChars {
		writeError(c, http.StatusBadRequest, fmt.Sprintf("query must be at most %d characters", domain.MaxQueryChars), "invalid_request")
		return
	}
	req := domain.SearchRequest{Query: query, IncludeContent: body.IncludeContent, ProviderOptions: body.ProviderOptions}
	var problem string
	if req.IncludeDomains, problem = domains("include_domains", body.IncludeDomains); problem != "" {
		writeError(c, http.StatusBadRequest, problem, "invalid_request")
		return
	}
	if req.ExcludeDomains, problem = domains("exclude_domains", body.ExcludeDomains); problem != "" {
		writeError(c, http.StatusBadRequest, problem, "invalid_request")
		return
	}
	if req.PublishedAfter, problem = date("published_after", body.PublishedAfter); problem != "" {
		writeError(c, http.StatusBadRequest, problem, "invalid_request")
		return
	}
	if req.PublishedBefore, problem = date("published_before", body.PublishedBefore); problem != "" {
		writeError(c, http.StatusBadRequest, problem, "invalid_request")
		return
	}
	if req.PublishedAfter != nil && req.PublishedBefore != nil && req.PublishedBefore.Before(*req.PublishedAfter) {
		writeError(c, http.StatusBadRequest, "published_before must not be earlier than published_after", "invalid_request")
		return
	}
	if body.MaxResults != nil && *body.MaxResults < 1 {
		writeError(c, http.StatusBadRequest, "max_results must be at least 1", "invalid_request")
		return
	}

	sel, ok := h.selectProvider(c, domainmodel.WebCapabilitySearch, body.Provider)
	if !ok {
		return
	}
	req.Mode = sel.Settings.Mode
	req.MaxResults = min(domainmodel.WebSearchDefaultMaxResults, sel.Settings.MaxResults)
	if body.MaxResults != nil {
		if *body.MaxResults > sel.Settings.MaxResults {
			writeError(c, http.StatusUnprocessableEntity, fmt.Sprintf(
				"max_results must be at most %d for provider %s", sel.Settings.MaxResults, sel.PublicName()), "max_results_exceeded")
			return
		}
		req.MaxResults = *body.MaxResults
	}

	call := h.open(c, user.ID, sel, domainmodel.WebCapabilitySearch)
	if !call.screen(map[string]any{"query": req.Query}, "/web_search", func(screened map[string]any) {
		if q, ok := screened["query"].(string); ok {
			req.Query = q
		}
	}) {
		return
	}
	if !call.admit() {
		return
	}
	var answer *domain.SearchResponse
	err := call.dispatch(func(ctx context.Context) error {
		var err error
		answer, err = sel.Client.Search(ctx, sel.Endpoint, req)
		return err
	})
	if err == nil && len(answer.Results) > req.MaxResults {
		answer.Results = answer.Results[:req.MaxResults]
	}
	found := err == nil && len(answer.Results) > 0
	call.settle(err, found)
	if err != nil {
		call.fail(err)
		return
	}
	results := answer.Results
	if results == nil {
		// An empty search is `"results": []`, never null.
		results = []domain.Result{}
	}
	resp := SearchResponse{
		ID:       "ws_" + call.id(),
		Object:   "web_search",
		Provider: sel.PublicName(),
		Results:  results,
		Usage:    Usage{Requests: 1},
	}
	call.respond(resp)
}

// Fetch handles POST /v1/web_fetch.
// @Summary Fetch a web page
// @Description Fetches one page through a web search provider configured in the admin console and returns its content as Markdown or plain text. The URL must be http or https on a public host. `provider` picks the provider, otherwise the console's default for fetch answers. One successful fetch is billed at the provider's per-fetch price; a page that cannot be fetched is not charged. The settled generation id is in the `X-Tokamak-Execution-Id` header.
// @Tags Web API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body FetchRequest true "Fetch request"
// @Success 200 {object} FetchResponse
// @Failure 400 {object} ErrorResponse "Invalid request, a URL that is not allowed, or an unknown provider"
// @Failure 402 {object} ErrorResponse "The organization cannot afford the call"
// @Failure 422 {object} ErrorResponse "The page could not be fetched, or max_characters is above the provider's limit"
// @Failure 429 {object} ErrorResponse "Rate limited by Tokamak or by the provider"
// @Failure 502 {object} ErrorResponse "The provider failed"
// @Failure 503 {object} ErrorResponse "No web fetch provider is configured"
// @Router /v1/web_fetch [post]
func (h *Handler) Fetch(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	var body FetchRequest
	if !readBody(c, &body) {
		return
	}
	target, err := domain.ValidateFetchURL(body.URL)
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error(), "url_not_allowed")
		return
	}
	if body.MaxCharacters != nil && *body.MaxCharacters < 1 {
		writeError(c, http.StatusBadRequest, "max_characters must be at least 1", "invalid_request")
		return
	}
	sel, ok := h.selectProvider(c, domainmodel.WebCapabilityFetch, body.Provider)
	if !ok {
		return
	}
	req := domain.FetchRequest{URL: target.String(), MaxCharacters: sel.Settings.MaxFetchChars}
	if body.MaxCharacters != nil {
		if *body.MaxCharacters > sel.Settings.MaxFetchChars {
			writeError(c, http.StatusUnprocessableEntity, fmt.Sprintf(
				"max_characters must be at most %d for provider %s", sel.Settings.MaxFetchChars, sel.PublicName()), "max_characters_exceeded")
			return
		}
		req.MaxCharacters = *body.MaxCharacters
	}
	if h.hosts != nil {
		if err := h.hosts.CheckHost(c.Request.Context(), target.Hostname()); err != nil {
			writeError(c, http.StatusBadRequest, err.Error(), "url_not_allowed")
			return
		}
	}

	call := h.open(c, user.ID, sel, domainmodel.WebCapabilityFetch)
	if !call.screen(map[string]any{"url": req.URL}, "/web_fetch", func(map[string]any) {}) {
		return
	}
	if !call.admit() {
		return
	}
	var page *domain.FetchResponse
	err = call.dispatch(func(ctx context.Context) error {
		var err error
		page, err = sel.Client.Fetch(ctx, sel.Endpoint, req)
		return err
	})
	call.settle(err, err == nil)
	if err != nil {
		call.fail(err)
		return
	}
	call.respond(FetchResponse{
		ID:        "wf_" + call.id(),
		Object:    "web_fetch",
		Provider:  sel.PublicName(),
		URL:       page.URL,
		Title:     page.Title,
		Content:   page.Content,
		Truncated: page.Truncated,
		Usage:     Usage{Requests: 1},
	})
}

// selectProvider resolves the caller's `provider` and writes the refusal
// when nothing can serve the call.
func (h *Handler) selectProvider(c *gin.Context, capability domainmodel.WebCapability, name string) (*domain.Selected, bool) {
	sel, err := h.service.Select(c.Request.Context(), capability, name)
	if err == nil {
		return sel, true
	}
	var named *domain.ProviderError
	switch {
	case errors.As(err, &named):
		writeError(c, http.StatusBadRequest, named.Message, "invalid_provider")
	case errors.Is(err, domain.ErrUnavailable):
		writeError(c, http.StatusServiceUnavailable, fmt.Sprintf(
			"no web %s provider is configured; an administrator sets one in the admin console", capability), "web_"+string(capability)+"_unavailable")
	default:
		log.Error().Err(err).Str("capability", string(capability)).Msg("[websearch] provider selection failed")
		writeError(c, http.StatusServiceUnavailable, "the web search provider could not be prepared", "web_"+string(capability)+"_unavailable")
	}
	return nil, false
}

// call is one admitted provider call, from the guardrail screen to the
// response.
type call struct {
	h          *Handler
	c          *gin.Context
	userID     uint
	orgID      *uint
	sel        *domain.Selected
	capability domainmodel.WebCapability
	model      string
	source     string
	request    []byte
	ticket     creditgate.Ticket
	admitted   bool
	opened     time.Time
	executed   uuid.UUID
}

func (h *Handler) open(c *gin.Context, userID uint, sel *domain.Selected, capability domainmodel.WebCapability) *call {
	subject := usagelimitguard.ResolveSubject(c.Request.Context(), c, h.limits, userID)
	source := sourceSearch
	if capability == domainmodel.WebCapabilityFetch {
		source = sourceFetch
	}
	return &call{h: h, c: c, userID: userID, orgID: subject.OrganizationID, sel: sel, capability: capability,
		model: sel.ModelKey(capability), source: source, opened: h.now()}
}

// screen runs the organization's guardrail policy on the call's text (the
// query, or the URL). A block answers here; a mask or cloak edits the text
// through apply.
func (k *call) screen(fields map[string]any, path string, apply func(map[string]any)) bool {
	raw, _ := json.Marshal(fields)
	k.request = raw
	guard := guardrailhook.Screen(k.c, capturehook.OrgOf(k.c, k.orgID), raw, path, k.model)
	if guard.Handled {
		return false
	}
	if !bytes.Equal(guard.Body, raw) {
		var screened map[string]any
		if err := json.Unmarshal(guard.Body, &screened); err != nil {
			writeError(k.c, http.StatusInternalServerError, "the screened request could not be read", "server_error")
			return false
		}
		apply(screened)
		k.request = guard.Body
	}
	return true
}

// admit asks the credit gate for the call, priced from the provider's
// settings.
func (k *call) admit() bool {
	units := billingceiling.Units{Requests: 1}
	producer := billingroute.ProducerWebFetch
	if k.capability == domainmodel.WebCapabilitySearch {
		units.WebSearches = 1
		producer = billingroute.ProducerWebSearch
	}
	req := creditgate.Request{
		Classification: billingroute.MustLookupProducer(producer),
		Dialect:        billingceiling.DialectWebTools,
		ModelKey:       k.model,
		Catalog:        &pricing.Catalog{Lines: k.sel.Settings.PriceLines(k.capability)},
		ProviderKey:    k.sel.Provider.DisplayName,
		Units:          units,
		Limit: billingadmission.LimitReserveRequest{
			UserID:         k.userID,
			OrganizationID: k.orgID,
			Provider:       k.sel.Provider.DisplayName,
			Model:          strings.ToLower(k.model),
			Source:         k.source,
		},
	}
	t, err := k.h.gate.Admit(k.c.Request.Context(), k.c, req)
	if err != nil {
		if !creditgate.WriteAdmissionRefusal(k.c, err) && !usagelimitguard.WriteLimitExceeded(k.c, err) {
			log.Error().Err(err).Str("model", k.model).Msg("[websearch] billing could not admit the call")
			writeError(k.c, http.StatusServiceUnavailable, "billing could not admit the call; retry shortly", "billing_unavailable")
		}
		return false
	}
	k.ticket = t
	k.admitted = true
	if id := t.UsageExecutionID(); id != nil {
		k.executed = *id
	} else {
		k.executed = t.ExecutionID
	}
	return true
}

// dispatch runs the provider call inside the gate's dispatch saga.
func (k *call) dispatch(fn func(ctx context.Context) error) error {
	var callErr error
	err := k.h.gate.Dispatch(k.c.Request.Context(), k.ticket, func(ctx context.Context, _ uuid.UUID) error {
		callErr = fn(ctx)
		return callErr
	})
	if callErr != nil {
		return callErr
	}
	if err != nil {
		// The gate could not record the dispatch; the provider was not called.
		log.Error().Err(err).Str("model", k.model).Msg("[websearch] the dispatch could not be recorded")
		return domain.Errorf(domain.KindUpstream, 0, "billing could not record the call; retry shortly")
	}
	return nil
}

// settle writes the usage row and resolves the attempt. charge is true only
// for a call that produced something (results, or a page): everything else
// is released uncharged.
func (k *call) settle(callErr error, charge bool) {
	ctx := context.WithoutCancel(k.c.Request.Context())
	status := http.StatusOK
	outcome := billingsettle.OutcomeProviderSuccess
	finish := "stop"
	if !charge {
		outcome = billingsettle.OutcomeProviderRejectedBeforeWork
		finish = "no_results"
	}
	var errorClass string
	if callErr != nil {
		e := domain.AsError(callErr)
		status = statusFor(e)
		finish = string(e.Kind)
		errorClass = string(e.Kind)
	}
	event := k.event(status, finish, errorClass, charge)
	obs := creditgate.SettleOutcome{
		Outcome:         outcome,
		ServingProvider: k.sel.Provider.DisplayName,
		UsageKnown:      charge,
		Usage:           event,
	}
	if charge && k.capability == domainmodel.WebCapabilitySearch {
		obs.WebSearches = 1
	}
	if k.h.observe != nil {
		k.h.observe(obs)
	}
	report, err := k.h.gate.Settle(ctx, k.ticket, obs)
	if err != nil {
		log.Error().Err(err).Str("model", k.model).
			Msg("[websearch] could not settle the call synchronously; the finalizer will resolve it")
	}
	if report.LimitSettled {
		return
	}
	group := k.ticket.ReservationGroupID()
	if charge {
		usagelimitguard.FinalizeActualGroup(ctx, k.h.limits, group, 0, event.CostUSD)
		return
	}
	usagelimitguard.CancelGroup(ctx, k.h.limits, group)
}

func (k *call) event(status int, finish, errorClass string, reported bool) usagetracking.UsageEvent {
	execID := k.executed
	requestID := execID.String()
	duration := int(k.h.now().Sub(k.opened).Milliseconds())
	e := usagetracking.UsageEvent{
		UserID:           k.userID,
		OrganizationID:   k.orgID,
		Model:            k.model,
		Provider:         k.sel.Provider.DisplayName,
		RoutingTarget:    k.sel.Provider.PublicID,
		Source:           k.source,
		ExecutionID:      &execID,
		RequestID:        &requestID,
		RecordTokenUsage: true,
		Status:           &status,
		UsageReported:    &reported,
		FinishReason:     finish,
		ErrorClass:       errorClass,
		DurationMS:       &duration,
		TeamID:           usagetracking.PrincipalTeamID(k.c.Request.Context()),
	}
	// The call's own price, so an unbilled deployment's analytics still shows
	// what it would cost; a billed row is overwritten by the settlement's
	// charge.
	if reported {
		cost := decimal.Zero
		for _, l := range k.sel.Settings.PriceLines(k.capability) {
			cost = cost.Add(decimal.New(int64(l.Amount), -6))
		}
		e.CostUSD = cost
		e.HasExplicitCost = true
		e.ProviderCostUSD = &cost
	}
	meta := usagemeta.Collect(k.c)
	meta.Apply(&e)
	if meta.RequestID != nil {
		e.UpstreamRequestID = usagemeta.UpstreamRequestID(nil, *meta.RequestID)
	}
	return e
}

func (k *call) id() string { return strings.ReplaceAll(k.executed.String(), "-", "") }

// fail writes the provider error and records the call for data capture.
func (k *call) fail(err error) {
	e := domain.AsError(err)
	status := statusFor(e)
	k.c.Header(executionIDHeader, k.executed.String())
	body := ErrorResponse{Error: errorBody(status, e.Message, string(e.Kind))}
	raw, _ := json.Marshal(body)
	k.capture(raw, status)
	k.c.JSON(status, body)
}

// respond writes a successful answer.
func (k *call) respond(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		writeError(k.c, http.StatusInternalServerError, "the answer could not be encoded", "server_error")
		return
	}
	k.c.Header(executionIDHeader, k.executed.String())
	k.capture(raw, http.StatusOK)
	k.c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
}

func (k *call) capture(response []byte, status int) {
	id := k.executed
	capturehook.Image(k.c, capturehook.OrgOf(k.c, k.orgID), "/v1/"+k.source, k.request, response, status,
		k.model, k.sel.Provider.DisplayName, &id)
}

// statusFor maps a provider error to the caller's status.
func statusFor(e *domain.Error) int {
	switch e.Kind {
	case domain.KindInvalidRequest:
		return http.StatusBadRequest
	case domain.KindRateLimited:
		return http.StatusTooManyRequests
	case domain.KindFetchFailed:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusBadGateway
	}
}

// readBody decodes a JSON body strictly: an unknown field is refused, so a
// misspelt option is not silently ignored.
func readBody(c *gin.Context, out any) bool {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBody+1))
	if err != nil {
		writeError(c, http.StatusBadRequest, "the request body could not be read", "invalid_request")
		return false
	}
	if len(raw) > maxBody {
		writeError(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("the request body must be at most %d bytes", maxBody), "request_too_large")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeError(c, http.StatusBadRequest, "the request body must be a JSON object with known fields: "+err.Error(), "invalid_request")
		return false
	}
	if dec.More() {
		writeError(c, http.StatusBadRequest, "the request body must be a single JSON object", "invalid_request")
		return false
	}
	return true
}

func domains(field string, in []string) ([]string, string) {
	if len(in) > domain.MaxDomains {
		return nil, fmt.Sprintf("%s may list at most %d domains", field, domain.MaxDomains)
	}
	out := make([]string, 0, len(in))
	for _, d := range in {
		n, err := domain.NormalizeDomain(d)
		if err != nil {
			return nil, fmt.Sprintf("%s: %s", field, err.Error())
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, ""
	}
	return out, ""
}

func date(field string, v *string) (*time.Time, string) {
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil, ""
	}
	t, err := domain.ParseDate(*v)
	if err != nil {
		return nil, fmt.Sprintf("%s: %s", field, err.Error())
	}
	return &t, ""
}

func errorBody(status int, message, code string) ErrorBody {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "server_error"
	}
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	return ErrorBody{Message: message, Type: typ, Code: codePtr}
}

func writeError(c *gin.Context, status int, message, code string) {
	c.JSON(status, ErrorResponse{Error: errorBody(status, message, code)})
}
