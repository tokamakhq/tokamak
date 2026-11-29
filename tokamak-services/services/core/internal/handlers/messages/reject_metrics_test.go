package messages

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
)

// An unknown model is counted at stage=model: the series that shows how
// many 404s reach the model step, and so how many pay traffic-guard first (B2).
func TestCreateMessage_UnknownModelIsCountedAtTheModelStage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &MessagesHandler{forwarder: &recordingForwarder{}, resolver: &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{}}}

	before := inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound)
	c, rec := newCtx(`{"model":"nope","max_tokens":5,"messages":[]}`)
	if err := h.CreateMessage(context.Background(), c, 7); err == nil || rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for an unknown model, got %d / %v", rec.Code, err)
	}
	if got := inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound); got != before+1 {
		t.Fatalf("model/model_not_found delta = %v, want 1", got-before)
	}

	// A missing model is a malformed request, not a model-stage refusal.
	before = inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound)
	c, _ = newCtx(`{"max_tokens":5}`)
	_ = h.CreateMessage(context.Background(), c, 7)
	if inferencemetrics.RejectCount(inferencemetrics.StageModel, inferencemetrics.CodeModelNotFound) != before {
		t.Fatal("a request with no model was counted as an unknown model")
	}
}
