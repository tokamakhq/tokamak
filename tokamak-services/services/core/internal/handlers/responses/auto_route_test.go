package responses

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/responseroute"
	"tokamak/core/internal/handlers/modelroute"
)

type stubRouter struct {
	decision *modelrouter.Decision
	err      error
	dialect  *modelrouter.Dialect
	got      *modelrouter.Request
}

func (s stubRouter) Route(_ context.Context, req modelrouter.Request) (*modelrouter.Decision, error) {
	if s.dialect != nil {
		*s.dialect = req.Dialect
	}
	if s.got != nil {
		*s.got = req
	}
	return s.decision, s.err
}

func TestCreateResponse_AutoRoutesToTheChosenModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fwd := &answeringForwarder{responseID: "resp_1"}
	var dialect modelrouter.Dialect
	h := &ResponseHandler{
		forwarder: fwd,
		resolver:  &fakeResolver{pm: &domainmodel.ProviderModel{ID: 4, ModelPublicID: "openai/gpt-5.4-mini", ProviderOriginalModelID: "gpt-5.4-mini"}},
		routes:    &memRoutes{},
		modelRouter: stubRouter{dialect: &dialect, decision: &modelrouter.Decision{
			Requested: modelrouter.VirtualModelID, Model: "openai/gpt-5.4-mini", Tier: "fast",
		}},
	}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"tokamak/auto","input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if dialect != modelrouter.DialectResponses {
		t.Fatalf("router saw dialect %q", dialect)
	}
	var body map[string]any
	if err := json.Unmarshal(fwd.got.Body, &body); err != nil || body["model"] != "gpt-5.4-mini" {
		t.Fatalf("upstream model = %v (%v)", body["model"], err)
	}
	if got := rec.Header().Get(modelroute.HeaderRoutedModel); got != "openai/gpt-5.4-mini" {
		t.Fatalf("routed model header = %q", got)
	}
}

func TestCreateResponse_AutoUnavailableIs503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &ResponseHandler{forwarder: &answeringForwarder{}, resolver: &fakeResolver{}, routes: &memRoutes{},
		modelRouter: stubRouter{err: &modelrouter.NoCandidateError{}}}
	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"tokamak/auto","input":"hi"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var env ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error.Message == "" {
		t.Fatalf("want the OpenAI error envelope, got %s", rec.Body.String())
	}
}

func TestCreateResponse_AutoContinuationCarriesThePreviousRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	routes := &memRoutes{}
	fwd := &answeringForwarder{responseID: "resp_2"}
	var got modelrouter.Request
	h := &ResponseHandler{
		forwarder: fwd,
		resolver:  &fakeResolver{pm: &domainmodel.ProviderModel{ID: 4, ModelPublicID: "openai/gpt-5.5", ProviderOriginalModelID: "gpt-5.5"}},
		routes:    routes,
		modelRouter: stubRouter{got: &got, decision: &modelrouter.Decision{
			Requested: modelrouter.VirtualModelID, Model: "openai/gpt-5.5", Tier: "frontier", Reason: modelrouter.ReasonContinuation,
		}},
	}
	_ = routes.Save(context.Background(), responseroute.Route{ResponseID: "resp_1", ProviderID: 11, UserID: 7, ModelPublicID: "openai/gpt-5.5"})

	c, rec := newCtx(http.MethodPost, "/v1/responses", `{"model":"tokamak/auto","previous_response_id":"resp_1","input":"yes, do it"}`)
	h.CreateResponse(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got.Continuation == nil || got.Continuation.Model != "openai/gpt-5.5" || got.Continuation.ProviderID != 11 {
		t.Fatalf("continuation = %+v, want the model and provider of resp_1", got.Continuation)
	}
	// The new response's route remembers the model that produced it.
	next, _ := routes.Find(context.Background(), "resp_2", 7)
	if next == nil || next.ModelPublicID != "openai/gpt-5.5" {
		t.Fatalf("route for resp_2 = %+v, want model openai/gpt-5.5", next)
	}

	// A caller with no route for the id gets no continuation.
	got = modelrouter.Request{}
	c, _ = newCtx(http.MethodPost, "/v1/responses", `{"model":"tokamak/auto","previous_response_id":"resp_other","input":"x"}`)
	h.CreateResponse(c)
	if got.Continuation != nil {
		t.Fatalf("unknown previous id must not pin: %+v", got.Continuation)
	}
}
