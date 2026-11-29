package messages

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/handlers/modelroute"
)

type stubRouter struct {
	decision *modelrouter.Decision
	err      error
}

func (s stubRouter) Route(context.Context, modelrouter.Request) (*modelrouter.Decision, error) {
	return s.decision, s.err
}

func TestCreateMessage_AutoRoutesToTheChosenModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	res := &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
		"anthropic/claude-haiku-4-5": {ID: 5, ModelPublicID: "anthropic/claude-haiku-4-5", ProviderOriginalModelID: "claude-haiku-4-5"},
	}}
	fwd := &recordingForwarder{}
	h := &MessagesHandler{forwarder: fwd, resolver: res, modelRouter: stubRouter{decision: &modelrouter.Decision{
		Requested: modelrouter.VirtualModelID, Model: "anthropic/claude-haiku-4-5", Tier: "fast",
	}}}
	c, rec := newCtx(`{"model":"tokamak/auto","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if err := h.CreateMessage(context.Background(), c, 7); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.asked) != 1 || res.asked[0] != "anthropic/claude-haiku-4-5" {
		t.Fatalf("asked %v", res.asked)
	}
	var body map[string]any
	if err := json.Unmarshal(fwd.got.Body, &body); err != nil || body["model"] != "claude-haiku-4-5" {
		t.Fatalf("upstream body model = %v (%v)", body["model"], err)
	}
	if got := rec.Header().Get(modelroute.HeaderRoutedModel); got != "anthropic/claude-haiku-4-5" {
		t.Fatalf("routed model header = %q", got)
	}
}

func TestCreateMessage_AutoRefusalsKeepTheAnthropicEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &MessagesHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{},
		modelRouter: stubRouter{err: &modelrouter.NoCandidateError{Denied: true}}}
	c, rec := newCtx(`{"model":"tokamak/auto","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	_ = h.CreateMessage(context.Background(), c, 7)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("every candidate refused by an access policy: status = %d, want 403", rec.Code)
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Type != "error" || env.Error.Type == "" {
		t.Fatalf("want the Anthropic error envelope, got %s", rec.Body.String())
	}

	// Disabled: the same not_found_error an unknown model gets.
	h = &MessagesHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{}, modelRouter: stubRouter{}}
	c, rec = newCtx(`{"model":"tokamak/auto","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	_ = h.CreateMessage(context.Background(), c, 7)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled virtual model: status = %d, want 404", rec.Code)
	}
}
