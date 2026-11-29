package chat

import (
	"context"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/handlers/modelroute"
)

// byModelResolver resolves each catalog id to its own provider model and
// records what was asked.
type byModelResolver struct {
	models map[string]*domainmodel.ProviderModel
	asked  []string
}

func (r *byModelResolver) lookup(id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	r.asked = append(r.asked, id)
	pm, ok := r.models[id]
	if !ok {
		return nil, nil, platformerrors.NewError(context.Background(), platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found in accessible providers", nil, "")
	}
	return pm, &domainmodel.Provider{ID: 1, PublicID: "prov_1", DisplayName: "Acme", Active: true, BaseURL: "http://acme.test/v1"}, nil
}

func (r *byModelResolver) SelectProviderModelForModelPublicID(_ context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return r.lookup(id)
}

func (r *byModelResolver) SelectProviderModelForModelPublicIDIncludingInactive(_ context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return r.lookup(id)
}

type stubRouter struct{ decision *modelrouter.Decision }

func (s stubRouter) Route(context.Context, modelrouter.Request) (*modelrouter.Decision, error) {
	return s.decision, nil
}

func TestForward_AutoRoutesToTheChosenModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	res := &byModelResolver{models: map[string]*domainmodel.ProviderModel{
		"acme/small": {ID: 9, ModelPublicID: "acme/small", ProviderOriginalModelID: "small-2026"},
	}}
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: res, modelRouter: stubRouter{decision: &modelrouter.Decision{
		Requested: modelrouter.VirtualModelID, Model: "acme/small", Tier: "fast", Reason: modelrouter.ReasonClassified,
	}}}

	c := newGinCtx(`{"model":"tokamak/auto","messages":[{"role":"user","content":"hi"}]}`, contract.PrincipalAPIKey)
	if err := h.Forward(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.asked) != 1 || res.asked[0] != "acme/small" {
		t.Fatalf("the handler must resolve the chosen catalog id, asked %v", res.asked)
	}
	if want := `{"model":"small-2026","messages":[{"role":"user","content":"hi"}]}`; string(fwd.got.Body) != want {
		t.Fatalf("the provider must receive its own id for the chosen model:\n got %s\nwant %s", fwd.got.Body, want)
	}
	if got := c.Writer.Header().Get(modelroute.HeaderRoutedModel); got != "acme/small" {
		t.Fatalf("routed model header = %q", got)
	}
}

func TestForward_DisabledAutoIsTheSameNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	res := &byModelResolver{models: map[string]*domainmodel.ProviderModel{}}
	h := &ChatHandler{forwarder: &recordingForwarder{}, resolver: res, modelRouter: stubRouter{}}
	err := h.Forward(context.Background(), newGinCtx(`{"model":"tokamak/auto"}`, contract.PrincipalUser), 7)
	if !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("a disabled virtual model resolves like any unknown id: got %v", err)
	}
	if len(res.asked) != 1 || res.asked[0] != "tokamak/auto" {
		t.Fatalf("asked %v", res.asked)
	}
}
