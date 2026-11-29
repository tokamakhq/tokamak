package modelrouteradmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/organization"
)

type memRepo struct {
	def   *modelrouter.Policy
	byOrg map[uint]*modelrouter.Policy
}

func (m *memRepo) Get(_ context.Context, org *uint) (*modelrouter.Policy, error) {
	if org == nil {
		return m.def, nil
	}
	return m.byOrg[*org], nil
}

func (m *memRepo) List(context.Context) ([]*modelrouter.Policy, error) {
	var out []*modelrouter.Policy
	if m.def != nil {
		out = append(out, m.def)
	}
	for _, p := range m.byOrg {
		out = append(out, p)
	}
	return out, nil
}

func (m *memRepo) Upsert(_ context.Context, p *modelrouter.Policy) (*modelrouter.Policy, error) {
	saved := *p
	var prev *modelrouter.Policy
	if p.OrganizationID == nil {
		prev = m.def
	} else {
		prev = m.byOrg[*p.OrganizationID]
	}
	saved.Version = 1
	if prev != nil {
		saved.Version = prev.Version + 1
	}
	if p.OrganizationID == nil {
		m.def = &saved
	} else {
		m.byOrg[*p.OrganizationID] = &saved
	}
	return &saved, nil
}

func (m *memRepo) Delete(_ context.Context, org uint) (bool, error) {
	_, ok := m.byOrg[org]
	delete(m.byOrg, org)
	return ok, nil
}

// catalog knows jev/jev-latest (a classifier) and three generative models.
type catalog struct{}

func (catalog) ProviderKind(_ context.Context, id string) (domainmodel.ProviderKind, bool, error) {
	switch id {
	case "jev/jev-latest":
		return domainmodel.ProviderJev, true, nil
	case "acme/small", "acme/medium", "acme/large", "openai/astra", "anthropic/fable":
		return domainmodel.ProviderOpenAI, true, nil
	}
	return "", false, nil
}

func (catalog) SelectProviderModelForModelPublicID(ctx context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	kind, ok, _ := catalog{}.ProviderKind(ctx, id)
	if !ok {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found", nil, "")
	}
	return &domainmodel.ProviderModel{ModelPublicID: id}, &domainmodel.Provider{PublicID: "prov_" + id, Kind: kind}, nil
}

type classifier struct {
	choice, task string
	correction   float64
}

func (c classifier) Classify(_ context.Context, req modelrouter.ClassifyRequest) (*modelrouter.Classification, error) {
	out := &modelrouter.Classification{Choice: c.choice, Confidence: 0.9, Version: "jev-1.13.0", Extra: map[string]modelrouter.ChoiceAnswer{}}
	if _, asked := req.Extra[modelrouter.TaskQuestionID]; asked && c.task != "" {
		out.Extra[modelrouter.TaskQuestionID] = modelrouter.ChoiceAnswer{Choice: c.task, Confidence: 0.95}
	}
	if _, asked := req.Extra[modelrouter.CorrectionQuestionID]; asked {
		p := c.correction
		out.Extra[modelrouter.CorrectionQuestionID] = modelrouter.ChoiceAnswer{Type: "noul", Noul: &p}
	}
	return out, nil
}

type orgs struct{}

func (orgs) GetOrganizationByID(ctx context.Context, id uint) (*organization.Organization, error) {
	if id == 42 {
		return &organization.Organization{ID: 42, Name: "Acme"}, nil
	}
	return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "organization not found", nil, "")
}

func newHandler(choice string) (*Handler, *memRepo) {
	return newHandlerWithTask(choice, "")
}

func newHandlerWithTask(choice, task string) (*Handler, *memRepo) {
	repo := &memRepo{byOrg: map[uint]*modelrouter.Policy{}}
	svc := modelrouter.NewService(repo, catalog{})
	return &Handler{policies: svc, router: modelrouter.NewRouter(svc, classifier{choice: choice, task: task}, catalog{}, nil), orgs: orgs{}}, repo
}

func call(t *testing.T, h *Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 5, Type: contract.PrincipalUser}})
	})
	reg := contract.NewRegistrar(engine.Group("/v1/admin"), nil, contract.ServiceCore, nil)
	h.RegisterRouter(reg, contract.RoutePolicy{
		AuthzKind: contract.AuthzPermission, TargetAuthzKind: contract.AuthzPermission,
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic, Permission: "admin.models.manage",
	})
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	return rec
}

func policyBody(enabled bool) PolicyRequest {
	return PolicyRequest{
		Enabled: enabled,
		Tiers: []TierDTO{
			{Name: "fast", Description: "easy", Models: []string{"acme/small"}},
			{Name: "balanced", Description: "ordinary", Models: []string{"acme/medium"}},
			{Name: "frontier", Description: "hard", Models: []string{"acme/large"}},
		},
	}
}

func TestSaveAndListPolicies(t *testing.T) {
	h, _ := newHandler("fast")

	bad := policyBody(true)
	bad.Tiers = bad.Tiers[:1]
	rec := call(t, h, http.MethodPut, "/v1/admin/models/router/platform", bad)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	unknown := policyBody(true)
	unknown.Tiers[0].Models = []string{"acme/ghost"}
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", unknown)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "not in the catalog")

	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", policyBody(true))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var saved PolicyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.Equal(t, "platform", saved.Scope)
	require.Equal(t, modelrouter.DefaultClassifierModel, saved.ClassifierModel, "an omitted classifier takes the default")
	require.Equal(t, int64(1500), saved.ClassifierTimeoutMS)
	require.Equal(t, 1, saved.Version)
	require.Equal(t, uint(5), *saved.UpdatedBy)

	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/organizations/42", policyBody(false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/organizations/77", policyBody(true))
	require.Equal(t, http.StatusNotFound, rec.Code)
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/organizations/zero", policyBody(true))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	rec = call(t, h, http.MethodGet, "/v1/admin/models/router", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var list PolicyListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.NotNil(t, list.Platform)
	require.Len(t, list.Organizations, 1)
	require.Equal(t, "Acme", list.Organizations[0].OrganizationName)
	require.False(t, list.Organizations[0].Enabled)
	require.Equal(t, modelrouter.VirtualModelID, list.Defaults.VirtualModel)
	require.Len(t, list.Defaults.Tiers, 3)

	rec = call(t, h, http.MethodDelete, "/v1/admin/models/router/organizations/42", nil)
	require.Equal(t, http.StatusNoContent, rec.Code)
	rec = call(t, h, http.MethodDelete, "/v1/admin/models/router/organizations/42", nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestPreview(t *testing.T) {
	h, _ := newHandler("frontier")

	rec := call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "design a rate limiter"})
	require.Equal(t, http.StatusNotFound, rec.Code, "nothing to preview before a policy exists")

	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "  "})
	require.Equal(t, http.StatusBadRequest, rec.Code)

	draft := policyBody(false)
	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "design a rate limiter", Policy: &draft})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out PreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "acme/large", out.Decision.Model)
	require.Equal(t, "frontier", out.Decision.Tier)
	require.Empty(t, out.Error)

	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", policyBody(true))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "yes, do it", EarlierPrompts: []string{"design a rate limiter"}})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "acme/large", out.Decision.Model)

	invalid := policyBody(true)
	invalid.Tiers[2].Models = []string{"jev/jev-latest"}
	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "x", Policy: &invalid})
	require.Equal(t, http.StatusBadRequest, rec.Code, "a draft that could not be saved is not previewed")
}

func strengthBody() PolicyRequest {
	body := policyBody(true)
	body.Tiers[2].Models = []string{"openai/astra", "anthropic/fable"}
	body.Tiers[2].Strengths = map[string][]string{"anthropic/fable": {"coding", "frontend"}, "openai/astra": {"math"}}
	for _, t := range modelrouter.DefaultTasks() {
		body.Tasks = append(body.Tasks, TaskDTO{Name: t.Name, Description: t.Description})
	}
	return body
}

func TestSavePolicy_TasksAndStrengthsRoundTrip(t *testing.T) {
	h, _ := newHandler("frontier")
	body := strengthBody()
	body.PreferNativeAPI = true
	rec := call(t, h, http.MethodPut, "/v1/admin/models/router/platform", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var saved PolicyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.Len(t, saved.Tasks, len(modelrouter.DefaultTasks()))
	require.Equal(t, modelrouter.DefaultTaskMinConfidence, saved.TaskMinConfidence, "an omitted floor takes the default")
	require.True(t, saved.PreferNativeAPI)
	require.Equal(t, []string{"coding", "frontend"}, saved.Tiers[2].Strengths["anthropic/fable"])

	rec = call(t, h, http.MethodGet, "/v1/admin/models/router", nil)
	var list PolicyListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.NotEmpty(t, list.Defaults.Tasks, "the defaults offer the task taxonomy to start from")
	require.Equal(t, saved.Tiers[2].Strengths, list.Platform.Tiers[2].Strengths)

	bad := strengthBody()
	bad.Tiers[2].Strengths["acme/small"] = []string{"chat"}
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", bad)
	require.Equal(t, http.StatusBadRequest, rec.Code, "a strength for a model outside the tier")
	require.Contains(t, rec.Body.String(), "not one of its models")

	bad = strengthBody()
	bad.Tasks = nil
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", bad)
	require.Equal(t, http.StatusBadRequest, rec.Code, "strengths need tasks")
}

func TestPreview_ShowsTheKindOfWorkAndTheRequestsAPI(t *testing.T) {
	h, _ := newHandlerWithTask("frontier", "coding")
	draft := strengthBody()
	rec := call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "rewrite the module", Policy: &draft})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out PreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "anthropic/fable", out.Decision.Model)
	require.Equal(t, "coding", out.Decision.Task)
	require.Equal(t, modelrouter.PickedByStrength, out.Decision.PickedBy)

	h, _ = newHandlerWithTask("frontier", "architecture")
	draft.PreferNativeAPI = true
	for dialect, want := range map[string]string{"messages": "anthropic/fable", "responses": "openai/astra", "": "openai/astra"} {
		rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "design it", Policy: &draft, Dialect: dialect})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Equal(t, want, out.Decision.Model, "dialect %q", dialect)
	}
	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "x", Policy: &draft, Dialect: "grpc"})
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestSavePolicy_SessionSettingsRoundTrip(t *testing.T) {
	h, _ := newHandler("fast")
	body := policyBody(true)
	body.EscalateOnCorrection = true
	body.StickyMinContextTokens = 32000
	rec := call(t, h, http.MethodPut, "/v1/admin/models/router/platform", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var saved PolicyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.True(t, saved.EscalateOnCorrection)
	require.Equal(t, 32000, saved.StickyMinContextTokens)

	rec = call(t, h, http.MethodGet, "/v1/admin/models/router", nil)
	var list PolicyListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.True(t, list.Defaults.EscalateOnCorrection, "a new policy is offered both")
	require.Equal(t, modelrouter.DefaultStickyMinContextTokens, list.Defaults.StickyMinContextTokens)

	body.StickyMinContextTokens = -5
	rec = call(t, h, http.MethodPut, "/v1/admin/models/router/platform", body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "sticky_min_context_tokens")
}

func TestPreview_TriesAFollowUpAfterAPreviousModel(t *testing.T) {
	h, _ := newHandler("fast")
	h.router = modelrouter.NewRouter(h.policies, classifier{choice: "fast", correction: 0.96}, catalog{}, nil)
	draft := policyBody(true)
	draft.EscalateOnCorrection = true
	draft.StickyMinContextTokens = 20000

	// "That didn't work" after acme/small's answer starts a tier higher.
	rec := call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "that didn't work",
		EarlierPrompts: []string{"write the parser"}, PreviousModel: "acme/small", Policy: &draft})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out PreviewResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.True(t, out.Decision.Correction)
	require.Equal(t, modelrouter.ReasonCorrectionEscalated, out.Decision.Reason)
	require.Equal(t, "acme/medium", out.Decision.Model)
	require.Equal(t, "acme/small", out.Decision.PreviousModel)

	// A cheap follow-up of a long conversation on acme/large stays there.
	h.router = modelrouter.NewRouter(h.policies, classifier{choice: "fast", correction: 0.04}, catalog{}, nil)
	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "thanks, now add a docstring",
		EarlierPrompts: []string{"design the migration"}, PreviousModel: "acme/large", ContextTokens: 48000, Policy: &draft})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.True(t, out.Decision.Sticky)
	require.Equal(t, "acme/large", out.Decision.Model)

	rec = call(t, h, http.MethodPost, "/v1/admin/models/router/preview", PreviewRequest{Prompt: "x", ContextTokens: -1, Policy: &draft})
	require.Equal(t, http.StatusBadRequest, rec.Code)
}
