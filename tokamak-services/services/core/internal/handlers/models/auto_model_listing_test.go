package models

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	modelresponses "tokamak/core/internal/responses/model"
)

type stubAutoModels struct {
	policy *modelrouter.Policy
	orgs   map[uint]bool
	asked  []uint
}

func (s *stubAutoModels) Enabled(_ context.Context, orgID uint) (*modelrouter.Policy, bool) {
	s.asked = append(s.asked, orgID)
	if !s.orgs[orgID] {
		return nil, false
	}
	return s.policy, true
}

func autoPolicy() *modelrouter.Policy {
	return &modelrouter.Policy{
		Enabled:   true,
		CreatedAt: time.Unix(1_790_000_000, 0),
		Tiers: []modelrouter.Tier{
			{Name: "fast", Description: "easy", Models: []string{"small"}},
			{Name: "frontier", Description: "hard", Models: []string{"large"}},
		},
	}
}

func accessibleWithLimits() *domainmodel.AccessibleModels {
	m := accessible("small", "large", "other")
	m.ProviderModels[0].TokenLimits = &domainmodel.TokenLimits{ContextLength: 200000, MaxCompletionTokens: 64000}
	m.ProviderModels[1].TokenLimits = &domainmodel.TokenLimits{ContextLength: 1000000, MaxCompletionTokens: 32000}
	m.ProviderModels[2].TokenLimits = &domainmodel.TokenLimits{ContextLength: 8000}
	return m
}

func TestGetModels_ListsAutoOnlyForOrganizationsThatCanUseIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	auto := &stubAutoModels{policy: autoPolicy(), orgs: map[uint]bool{42: true}}
	route := &ModelRoute{modelHandler: &stubSource{models: accessibleWithLimits()}, autoModels: auto}

	rec := newModelsRequest(t, route, 42, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got modelresponses.ModelResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	last := got.Data[len(got.Data)-1]
	if last.ID != modelrouter.VirtualModelID || last.DisplayName != "Tokamak Auto" {
		t.Fatalf("tokamak/auto must be listed last, got %v", modelIDs(got))
	}
	// The smallest window and cap among the CANDIDATES — "other" (8k) is not one.
	if last.ContextLength != 200000 || last.MaxCompletionTokens != 32000 {
		t.Fatalf("context=%d max_completion=%d", last.ContextLength, last.MaxCompletionTokens)
	}

	rec = newModelsRequest(t, route, 43, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, id := range modelIDs(got) {
		if id == modelrouter.VirtualModelID {
			t.Fatal("an organization without an enabled policy must not see tokamak/auto")
		}
	}

	rec = newModelsRequest(t, route, 42, "true")
	var withProvider modelresponses.ModelWithProviderResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &withProvider); err != nil {
		t.Fatal(err)
	}
	row := withProvider.Data[len(withProvider.Data)-1]
	if row.ID != modelrouter.VirtualModelID || row.ProviderID != "tokamak" {
		t.Fatalf("provider-data shape: %+v", row)
	}
	if auto.asked[0] != 42 {
		t.Fatalf("the policy must be looked up for the caller's organization, asked %v", auto.asked)
	}
}
