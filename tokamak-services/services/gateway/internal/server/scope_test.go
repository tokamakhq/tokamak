package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokamak/contract"
)

func TestResolveRequestScope_PrefersTeamOverOrg(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/core/widgets/teams/62?organization_id=7", nil)
	scope := resolveRequestScope(req)
	if scope.Kind != contract.ScopeTeam || scope.ID != 62 {
		t.Fatalf("scope = %s:%d, want team:62", scope.Kind, scope.ID)
	}
	if scope.OrganizationID != 7 || scope.ParentTeamID != 62 {
		t.Fatalf("parents = org:%d team:%d, want org:7 team:62", scope.OrganizationID, scope.ParentTeamID)
	}
}

func TestResolveRequestScope_ReadsJSONBodyAndRestoresIt(t *testing.T) {
	body := `{"organization_id":7,"team_id":62}`
	req := httptest.NewRequest(http.MethodPost, "/api/core/widgets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	scope := resolveRequestScope(req)
	if scope.Kind != contract.ScopeTeam || scope.ID != 62 {
		t.Fatalf("scope = %s:%d, want team:62", scope.Kind, scope.ID)
	}
	if scope.OrganizationID != 7 || scope.ParentTeamID != 62 {
		t.Fatalf("parents = org:%d team:%d, want org:7 team:62", scope.OrganizationID, scope.ParentTeamID)
	}
	if req.GetBody == nil {
		t.Fatal("expected body to be restorable")
	}
	restored, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody: %v", err)
	}
	defer restored.Close()
	buf, err := io.ReadAll(restored)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(buf) != body {
		t.Fatalf("body = %q, want %q", string(buf), body)
	}
}
