// Package modelrouteradmin is the platform console's surface for the
// `tokamak/auto` routing policies (domain/modelrouter): the platform default,
// per-organization overrides, and a dry-run preview that classifies a sample
// prompt without forwarding anything.
//
// Platform scope, admin.models.manage — the same authority as the rest of
// /v1/admin/models, because a policy is catalog configuration: it names
// catalog models and a classifier model. An override is keyed by an explicit
// organization id in the path, like the other platform-side per-organization
// settings (internal model, Claude Pool); it reads or writes nothing inside
// the organization.
package modelrouteradmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/responses"
)

// OrganizationLookup names organizations and confirms they exist.
type OrganizationLookup interface {
	GetOrganizationByID(ctx context.Context, id uint) (*organization.Organization, error)
}

// Handler serves /v1/admin/models/router.
type Handler struct {
	policies *modelrouter.Service
	router   *modelrouter.Router
	orgs     OrganizationLookup
}

// NewHandler wires the handler.
func NewHandler(policies *modelrouter.Service, router *modelrouter.Router, orgs *organization.Service) *Handler {
	h := &Handler{policies: policies, router: router}
	if orgs != nil {
		h.orgs = orgs
	}
	return h
}

// RegisterRouter mounts the routes on the admin registrar under the given
// policy and middlewares.
func (h *Handler) RegisterRouter(reg *contract.Registrar, policy contract.RoutePolicy, mw ...gin.HandlerFunc) {
	g := reg.Group("models/router")
	g.Register(http.MethodGet, "", policy, h.List, mw...)
	g.Register(http.MethodPut, "/platform", policy, h.SavePlatform, mw...)
	g.Register(http.MethodPut, "/organizations/:organizationId", policy, h.SaveOrganization, mw...)
	g.Register(http.MethodDelete, "/organizations/:organizationId", policy, h.DeleteOrganization, mw...)
	g.Register(http.MethodPost, "/preview", policy, h.Preview, mw...)
}

// ── DTOs ────────────────────────────────────────────────────────────────────

// TierDTO is one tier: what the classifier judges against, and its models.
type TierDTO struct {
	Name        string   `json:"name" example:"fast"`
	Description string   `json:"description" example:"A small, fast model is enough: greetings, short lookups, trivial edits."`
	Models      []string `json:"models" example:"anthropic/claude-haiku-4-5"`
	// Strengths maps a candidate model to the kinds of work (tasks) it goes
	// first for within this tier.
	Strengths map[string][]string `json:"strengths,omitempty"`
}

// TaskDTO is one kind of work the classifier names.
type TaskDTO struct {
	Name        string `json:"name" example:"coding"`
	Description string `json:"description" example:"Writing, editing, explaining or testing ordinary code."`
}

// PolicyRequest is a policy to save or to preview as a draft. Omitted numeric
// fields take the defaults.
type PolicyRequest struct {
	Enabled             bool      `json:"enabled"`
	ClassifierModel     string    `json:"classifier_model" example:"jev/jev-latest"`
	MinConfidence       *float64  `json:"min_confidence,omitempty" example:"0.5"`
	ClassifierTimeoutMS *int      `json:"classifier_timeout_ms,omitempty" example:"1500"`
	FallbackTier        string    `json:"fallback_tier,omitempty"`
	Tiers               []TierDTO `json:"tiers"`
	// Tasks are the kinds of work asked alongside the tier; empty asks none.
	Tasks             []TaskDTO `json:"tasks,omitempty"`
	TaskMinConfidence *float64  `json:"task_min_confidence,omitempty" example:"0.5"`
	PreferNativeAPI   bool      `json:"prefer_native_api"`
	// EscalateOnCorrection starts a follow-up that corrects the previous answer
	// one tier above that answer's.
	EscalateOnCorrection bool `json:"escalate_on_correction"`
	// StickyMinContextTokens keeps a session on its model from this request
	// size on, rather than moving to the same or a cheaper tier; 0 is off.
	StickyMinContextTokens int `json:"sticky_min_context_tokens" example:"20000"`
}

// PolicyResponse is a stored policy.
type PolicyResponse struct {
	Scope                  string    `json:"scope" example:"platform"`
	OrganizationID         *uint     `json:"organization_id,omitempty"`
	OrganizationName       string    `json:"organization_name,omitempty"`
	Enabled                bool      `json:"enabled"`
	ClassifierModel        string    `json:"classifier_model"`
	MinConfidence          float64   `json:"min_confidence"`
	ClassifierTimeoutMS    int64     `json:"classifier_timeout_ms"`
	FallbackTier           string    `json:"fallback_tier,omitempty"`
	Tiers                  []TierDTO `json:"tiers"`
	Tasks                  []TaskDTO `json:"tasks"`
	TaskMinConfidence      float64   `json:"task_min_confidence"`
	PreferNativeAPI        bool      `json:"prefer_native_api"`
	EscalateOnCorrection   bool      `json:"escalate_on_correction"`
	StickyMinContextTokens int       `json:"sticky_min_context_tokens"`
	Version                int       `json:"version"`
	UpdatedBy              *uint     `json:"updated_by,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// PolicyDefaults are the values a new policy starts from.
type PolicyDefaults struct {
	VirtualModel        string    `json:"virtual_model" example:"tokamak/auto"`
	ClassifierModel     string    `json:"classifier_model"`
	MinConfidence       float64   `json:"min_confidence"`
	ClassifierTimeoutMS int64     `json:"classifier_timeout_ms"`
	Tiers               []TierDTO `json:"tiers"`
	Tasks               []TaskDTO `json:"tasks"`
	TaskMinConfidence   float64   `json:"task_min_confidence"`
	// EscalateOnCorrection and StickyMinContextTokens are what a new policy is
	// offered; a stored policy without them has both off.
	EscalateOnCorrection   bool `json:"escalate_on_correction"`
	StickyMinContextTokens int  `json:"sticky_min_context_tokens"`
}

// PolicyListResponse is every stored policy plus the defaults.
type PolicyListResponse struct {
	Defaults      PolicyDefaults   `json:"defaults"`
	Platform      *PolicyResponse  `json:"platform"`
	Organizations []PolicyResponse `json:"organizations"`
}

// PreviewRequest classifies a sample conversation. Without Policy it runs the
// policy that governs OrganizationID (the platform default when omitted);
// with Policy it runs that draft instead, after the same checks a save makes.
type PreviewRequest struct {
	OrganizationID *uint          `json:"organization_id,omitempty"`
	Prompt         string         `json:"prompt" example:"Design a multi-region rate limiter"`
	EarlierPrompts []string       `json:"earlier_prompts,omitempty"`
	Policy         *PolicyRequest `json:"policy,omitempty"`
	// Dialect is the API the sample arrives on — chat (default), messages
	// (Claude Code) or responses — which is what a policy's native-API
	// preference orders by.
	Dialect string `json:"dialect,omitempty" enums:"chat,messages,responses"`
	// PreviousModel is the model that answered the earlier prompts, as the
	// session memory would remember it: with it the preview shows a
	// correction's escalation and a long conversation's stickiness.
	PreviousModel string `json:"previous_model,omitempty" example:"anthropic/claude-haiku-4-5"`
	// ContextTokens is the request size to assume (the stickiness threshold
	// and the context-window check); 0 checks neither.
	ContextTokens int `json:"context_tokens,omitempty" example:"48000"`
}

// PreviewResponse is the decision the router would make. Error is set, with
// the decision so far, when no candidate could be chosen.
type PreviewResponse struct {
	Decision *modelrouter.Decision `json:"decision"`
	Error    string                `json:"error,omitempty"`
}

const (
	maxPreviewPromptRunes = 20000
	maxEarlierPrompts     = 5
	maxPreviewContext     = 10000000
)

// ── handlers ────────────────────────────────────────────────────────────────

// List
// @Summary List auto-routing policies
// @Description The platform default and every per-organization override for the `tokamak/auto` virtual model, plus the defaults a new policy starts from.
// @Tags Admin Model API
// @Security BearerAuth
// @Produce json
// @Success 200 {object} modelrouteradmin.PolicyListResponse "Policies"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/router [get]
func (h *Handler) List(c *gin.Context) {
	ctx := c.Request.Context()
	stored, err := h.policies.List(ctx)
	if err != nil {
		responses.HandleError(c, err, "Failed to list model router policies")
		return
	}
	out := PolicyListResponse{Defaults: defaults(), Organizations: []PolicyResponse{}}
	for _, p := range stored {
		dto := toResponse(p)
		if p.OrganizationID == nil {
			out.Platform = &dto
			continue
		}
		if h.orgs != nil {
			if org, err := h.orgs.GetOrganizationByID(ctx, *p.OrganizationID); err == nil && org != nil {
				dto.OrganizationName = org.Name
			}
		}
		out.Organizations = append(out.Organizations, dto)
	}
	c.JSON(http.StatusOK, out)
}

// SavePlatform
// @Summary Save the platform auto-routing policy
// @Description Creates or replaces the default policy for `tokamak/auto`: it governs every organization without an override. The classifier must be a Jev (TypeSafe) model and every candidate a catalog model; tiers are ordered cheapest first.
// @Tags Admin Model API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body modelrouteradmin.PolicyRequest true "Policy"
// @Success 200 {object} modelrouteradmin.PolicyResponse "Saved policy"
// @Failure 400 {object} responses.ErrorResponse "Invalid policy"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/router/platform [put]
func (h *Handler) SavePlatform(c *gin.Context) {
	h.save(c, nil)
}

// SaveOrganization
// @Summary Save an organization's auto-routing policy
// @Description Creates or replaces one organization's override of the platform policy. It replaces the default entirely for that organization; `enabled: false` switches `tokamak/auto` off for it alone.
// @Tags Admin Model API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param organizationId path int true "Organization ID"
// @Param payload body modelrouteradmin.PolicyRequest true "Policy"
// @Success 200 {object} modelrouteradmin.PolicyResponse "Saved policy"
// @Failure 400 {object} responses.ErrorResponse "Invalid policy"
// @Failure 404 {object} responses.ErrorResponse "Organization not found"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/router/organizations/{organizationId} [put]
func (h *Handler) SaveOrganization(c *gin.Context) {
	orgID, ok := h.organizationParam(c)
	if !ok {
		return
	}
	h.save(c, &orgID)
}

func (h *Handler) save(c *gin.Context, orgID *uint) {
	var req PolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleErrorWithStatus(c, http.StatusBadRequest, err, "Invalid request body")
		return
	}
	p := fromRequest(req)
	p.OrganizationID = orgID
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		actor := uint(ar.Principal.ID)
		p.UpdatedBy = &actor
	}
	saved, err := h.policies.Save(c.Request.Context(), p)
	if err != nil {
		responses.HandleError(c, err, "Failed to save model router policy")
		return
	}
	c.JSON(http.StatusOK, toResponse(saved))
}

// DeleteOrganization
// @Summary Remove an organization's auto-routing policy
// @Description Deletes the override so the platform policy governs the organization again.
// @Tags Admin Model API
// @Security BearerAuth
// @Param organizationId path int true "Organization ID"
// @Success 204 "Override removed"
// @Failure 404 {object} responses.ErrorResponse "The organization has no override"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/router/organizations/{organizationId} [delete]
func (h *Handler) DeleteOrganization(c *gin.Context) {
	orgID, ok := parseOrganizationID(c)
	if !ok {
		return
	}
	if err := h.policies.Delete(c.Request.Context(), orgID); err != nil {
		responses.HandleError(c, err, "Failed to remove model router policy")
		return
	}
	c.Status(http.StatusNoContent)
}

// Preview
// @Summary Preview an auto-routing decision
// @Description Classifies a sample prompt (with optional earlier prompts of the same conversation) and returns the model `tokamak/auto` would route it to, the tier, the classifier's confidence and every candidate passed over. Nothing is forwarded, and neither the classification cache nor the session memory is used; `previous_model` and `context_tokens` stand in for a session's previous turn and size. Send `policy` to preview a draft before saving it.
// @Tags Admin Model API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body modelrouteradmin.PreviewRequest true "Sample conversation"
// @Success 200 {object} modelrouteradmin.PreviewResponse "Decision"
// @Failure 400 {object} responses.ErrorResponse "Invalid prompt or draft policy"
// @Failure 404 {object} responses.ErrorResponse "No policy governs the organization"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/router/preview [post]
func (h *Handler) Preview(c *gin.Context) {
	ctx := c.Request.Context()
	var req PreviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleErrorWithStatus(c, http.StatusBadRequest, err, "Invalid request body")
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" || len([]rune(req.Prompt)) > maxPreviewPromptRunes || len(req.EarlierPrompts) > maxEarlierPrompts {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"prompt is required (at most 20000 characters) with at most 5 earlier_prompts", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f01")
		return
	}
	if req.ContextTokens < 0 || req.ContextTokens > maxPreviewContext {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"context_tokens must be between 0 and 10000000", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f06")
		return
	}
	dialect, ok := previewDialect(req.Dialect)
	if !ok {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"dialect must be chat, messages or responses", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f05")
		return
	}
	var policy *modelrouter.Policy
	if req.Policy != nil {
		policy = fromRequest(*req.Policy)
		policy.OrganizationID = req.OrganizationID
		if err := h.policies.Check(ctx, policy); err != nil {
			responses.HandleError(c, err, "Invalid draft policy")
			return
		}
	} else {
		var orgID uint
		if req.OrganizationID != nil {
			orgID = *req.OrganizationID
		}
		effective, err := h.policies.Effective(ctx, orgID)
		if err != nil {
			responses.HandleError(c, err, "Failed to load model router policy")
			return
		}
		if effective == nil {
			responses.HandleNewError(c, platformerrors.ErrorTypeNotFound,
				"no auto-routing policy governs this organization", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f02")
			return
		}
		policy = effective
	}
	subject := modelrouter.Subject{}
	if req.OrganizationID != nil {
		subject.OrganizationID = *req.OrganizationID
	}
	decision, err := h.router.Preview(ctx, policy, modelrouter.Request{
		Subject: subject,
		Dialect: dialect,
		Body:    previewBody(dialect, req.EarlierPrompts, req.Prompt),

		EstimatedInputTokens: req.ContextTokens,
		PreviousModel:        req.PreviousModel,
	})
	out := PreviewResponse{Decision: decision}
	if err != nil {
		var nc *modelrouter.NoCandidateError
		if !errors.As(err, &nc) {
			responses.HandleError(c, err, "Failed to preview the routing decision")
			return
		}
		out.Error = nc.Error()
	}
	c.JSON(http.StatusOK, out)
}

func previewDialect(name string) (modelrouter.Dialect, bool) {
	switch strings.TrimSpace(name) {
	case "", string(modelrouter.DialectChat):
		return modelrouter.DialectChat, true
	case string(modelrouter.DialectMessages):
		return modelrouter.DialectMessages, true
	case string(modelrouter.DialectResponses):
		return modelrouter.DialectResponses, true
	}
	return "", false
}

// previewBody is a request body of the dialect with one user turn per prompt:
// a messages array for Chat Completions and Messages, an input array for
// Responses.
func previewBody(dialect modelrouter.Dialect, earlier []string, prompt string) []byte {
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	msgs := make([]message, 0, len(earlier)+1)
	for _, e := range earlier {
		if e = strings.TrimSpace(e); e != "" {
			msgs = append(msgs, message{Role: "user", Content: e})
		}
	}
	msgs = append(msgs, message{Role: "user", Content: prompt})
	field := "messages"
	if dialect == modelrouter.DialectResponses {
		field = "input"
	}
	raw, _ := json.Marshal(map[string]any{"model": modelrouter.VirtualModelID, field: msgs})
	return raw
}

// organizationParam parses :organizationId and confirms the organization
// exists, so an override is never stored for an id nobody has.
func (h *Handler) organizationParam(c *gin.Context) (uint, bool) {
	orgID, ok := parseOrganizationID(c)
	if !ok {
		return 0, false
	}
	if h.orgs != nil {
		if org, err := h.orgs.GetOrganizationByID(c.Request.Context(), orgID); err != nil || org == nil {
			responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "organization not found", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f03")
			return 0, false
		}
	}
	return orgID, true
}

func parseOrganizationID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("organizationId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "organizationId must be a positive integer", "8f3d2b61-4a7e-4c19-9b05-6e1a0c7d3f04")
		return 0, false
	}
	return uint(id), true
}

func fromRequest(req PolicyRequest) *modelrouter.Policy {
	p := &modelrouter.Policy{
		Enabled:           req.Enabled,
		ClassifierModel:   req.ClassifierModel,
		MinConfidence:     modelrouter.DefaultMinConfidence,
		ClassifierTimeout: modelrouter.DefaultClassifierTimeout,
		FallbackTier:      req.FallbackTier,
		TaskMinConfidence: modelrouter.DefaultTaskMinConfidence,
		PreferNativeAPI:   req.PreferNativeAPI,

		EscalateOnCorrection:   req.EscalateOnCorrection,
		StickyMinContextTokens: req.StickyMinContextTokens,
	}
	if req.TaskMinConfidence != nil {
		p.TaskMinConfidence = *req.TaskMinConfidence
	}
	for _, t := range req.Tasks {
		p.Tasks = append(p.Tasks, modelrouter.Task{Name: t.Name, Description: t.Description})
	}
	if strings.TrimSpace(p.ClassifierModel) == "" {
		p.ClassifierModel = modelrouter.DefaultClassifierModel
	}
	if req.MinConfidence != nil {
		p.MinConfidence = *req.MinConfidence
	}
	if req.ClassifierTimeoutMS != nil {
		p.ClassifierTimeout = time.Duration(*req.ClassifierTimeoutMS) * time.Millisecond
	}
	for _, t := range req.Tiers {
		tier := modelrouter.Tier{Name: t.Name, Description: t.Description, Models: append([]string(nil), t.Models...)}
		if len(t.Strengths) > 0 {
			tier.Strengths = make(map[string][]string, len(t.Strengths))
			for m, tasks := range t.Strengths {
				tier.Strengths[m] = append([]string(nil), tasks...)
			}
		}
		p.Tiers = append(p.Tiers, tier)
	}
	return p
}

func toResponse(p *modelrouter.Policy) PolicyResponse {
	out := PolicyResponse{
		Scope:                  p.Scope(),
		OrganizationID:         p.OrganizationID,
		Enabled:                p.Enabled,
		ClassifierModel:        p.ClassifierModel,
		MinConfidence:          p.MinConfidence,
		ClassifierTimeoutMS:    p.ClassifierTimeout.Milliseconds(),
		FallbackTier:           p.FallbackTier,
		Tiers:                  tierDTOs(p.Tiers),
		Tasks:                  taskDTOs(p.Tasks),
		TaskMinConfidence:      p.TaskMinConfidence,
		PreferNativeAPI:        p.PreferNativeAPI,
		EscalateOnCorrection:   p.EscalateOnCorrection,
		StickyMinContextTokens: p.StickyMinContextTokens,
		Version:                p.Version,
		UpdatedBy:              p.UpdatedBy,
		CreatedAt:              p.CreatedAt,
		UpdatedAt:              p.UpdatedAt,
	}
	return out
}

func tierDTOs(tiers []modelrouter.Tier) []TierDTO {
	out := make([]TierDTO, 0, len(tiers))
	for _, t := range tiers {
		models := t.Models
		if models == nil {
			models = []string{}
		}
		out = append(out, TierDTO{Name: t.Name, Description: t.Description, Models: models, Strengths: t.Strengths})
	}
	return out
}

func taskDTOs(tasks []modelrouter.Task) []TaskDTO {
	out := make([]TaskDTO, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, TaskDTO{Name: t.Name, Description: t.Description})
	}
	return out
}

func defaults() PolicyDefaults {
	return PolicyDefaults{
		VirtualModel:        modelrouter.VirtualModelID,
		ClassifierModel:     modelrouter.DefaultClassifierModel,
		MinConfidence:       modelrouter.DefaultMinConfidence,
		ClassifierTimeoutMS: modelrouter.DefaultClassifierTimeout.Milliseconds(),
		Tiers:               tierDTOs(modelrouter.DefaultTiers()),
		Tasks:               taskDTOs(modelrouter.DefaultTasks()),
		TaskMinConfidence:   modelrouter.DefaultTaskMinConfidence,

		EscalateOnCorrection:   true,
		StickyMinContextTokens: modelrouter.DefaultStickyMinContextTokens,
	}
}
