package models

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/orgcredential"
	modelresponses "tokamak/core/internal/responses/model"
)

type stubBYOK struct{ models []orgcredential.MemberModel }

func (s stubBYOK) MemberModels(context.Context, uint) (bool, orgcredential.Settings, []orgcredential.MemberModel, error) {
	return true, orgcredential.Settings{}, s.models, nil
}

// An organization's own key does not bring a voice model back onto the list.
func TestGetModels_LeavesOrgKeyVoiceModelsOff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	route := &ModelRoute{
		modelHandler: &stubSource{models: accessible("openai/gpt-5.5")},
		byokModels: stubBYOK{models: []orgcredential.MemberModel{
			{ModelPublicID: "openai/gpt-realtime-2.1", Kind: "openai", Status: orgcredential.StatusActive},
			{ModelPublicID: "openai/gpt-transcribe", Kind: "openai", Status: orgcredential.StatusActive},
			{ModelPublicID: "openai/gpt-5.6-sol", Kind: "openai", Status: orgcredential.StatusActive},
		}},
	}
	ids := listedIDs(t, newModelsRequest(t, route, 42, "").Body.Bytes())
	if len(ids) != 2 || ids[0] != "openai/gpt-5.5" || ids[1] != "openai/gpt-5.6-sol" {
		t.Fatalf("agent list = %v, want the text models only", ids)
	}
}

// Coding agents pick from /v1/models, so the voice-only models are left off
// it; the provider-data rows admin forms read still carry them.
func TestGetModels_LeavesVoiceModelsOffTheAgentList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	route := &ModelRoute{modelHandler: &stubSource{models: accessible(
		"openai/gpt-5.5", "openai/gpt-realtime-2.1-mini", "openai/gpt-transcribe", "openai/gpt-live-transcribe", "anthropic/claude-sonnet-5")}}

	rec := newModelsRequest(t, route, 42, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	ids := listedIDs(t, rec.Body.Bytes())
	if len(ids) != 2 || ids[0] != "openai/gpt-5.5" || ids[1] != "anthropic/claude-sonnet-5" {
		t.Fatalf("agent list = %v, want only the text models", ids)
	}

	rec = newModelsRequest(t, route, 42, "true")
	var withProvider modelresponses.ModelWithProviderResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &withProvider); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(withProvider.Data) != 5 {
		t.Fatalf("provider-data rows keep every model: %d", len(withProvider.Data))
	}
}
