package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/contract/insightsaccess"
)

type mcpValidationStore struct{ mcpgrant.Store }

func TestMCPTokenResponseKeepsLogIdentityInternal(t *testing.T) {
	raw, err := json.Marshal(MCPTokenResponse{UserID: 987654321})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "987654321") || strings.Contains(string(raw), "user_id") || strings.Contains(string(raw), "UserID") {
		t.Fatal("operational actor ID changed the OAuth token response")
	}
}

func TestMCPAuthorizationValidation(t *testing.T) {
	service, err := NewMCPService(mcpValidationStore{}, MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test", Clients: []MCPClient{{ID: "test-client", RedirectURIs: []string{"https://client.example.test/callback"}}}})
	if err != nil {
		t.Fatal(err)
	}
	valid := MCPAuthorizeRequest{ClientID: "tokamak-cli", RedirectURI: "http://127.0.0.1:32123/callback", ResponseType: "code", CodeChallenge: strings.Repeat("A", 43), CodeChallengeMethod: "S256", Resource: service.Resource(), Scope: insightsaccess.UsageRead, State: strings.Repeat("s", 32), OrganizationID: 42}
	if err := service.ValidateAuthorization(context.Background(), valid); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*MCPAuthorizeRequest)
	}{
		{"resource", func(req *MCPAuthorizeRequest) { req.Resource = "https://other.example.test/v1/mcp" }},
		{"redirect host", func(req *MCPAuthorizeRequest) { req.RedirectURI = "http://attacker.example.test:123/callback" }},
		{"redirect user", func(req *MCPAuthorizeRequest) { req.RedirectURI = "http://attacker@127.0.0.1:123/callback" }},
		{"redirect path", func(req *MCPAuthorizeRequest) { req.RedirectURI = "http://127.0.0.1:123/other" }},
		{"redirect zero port", func(req *MCPAuthorizeRequest) { req.RedirectURI = "http://127.0.0.1:0/callback" }},
		{"redirect invalid port", func(req *MCPAuthorizeRequest) { req.RedirectURI = "http://127.0.0.1:65536/callback" }},
		{"redirect query", func(req *MCPAuthorizeRequest) { req.RedirectURI += "?redirect=evil" }},
		{"unknown client", func(req *MCPAuthorizeRequest) { req.ClientID = "unknown" }},
		{"plain PKCE", func(req *MCPAuthorizeRequest) { req.CodeChallengeMethod = "plain" }},
		{"challenge", func(req *MCPAuthorizeRequest) { req.CodeChallenge = "invalid" }},
		{"state", func(req *MCPAuthorizeRequest) { req.State = "" }},
		{"negative organization", func(req *MCPAuthorizeRequest) { req.OrganizationID = -1 }},
		{"write scope", func(req *MCPAuthorizeRequest) { req.Scope = "org.admin" }},
		{"summary without insights", func(req *MCPAuthorizeRequest) { req.Scope = insightsaccess.SummariesRead }},
		{"duplicate scope", func(req *MCPAuthorizeRequest) { req.Scope += " " + req.Scope }},
		{"implicit flow", func(req *MCPAuthorizeRequest) { req.ResponseType = "token" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			test.change(&request)
			if err := service.ValidateAuthorization(context.Background(), request); err == nil {
				t.Fatal("invalid authorization accepted")
			}
		})
	}
	valid.ClientID, valid.RedirectURI = "test-client", "https://client.example.test/callback"
	if err := service.ValidateAuthorization(context.Background(), valid); err != nil {
		t.Fatal(err)
	}
	// A standard client sends no organization_id: validation passes (the
	// member picks one on the consent page), approval refuses without one.
	valid.OrganizationID = 0
	if err := service.ValidateAuthorization(context.Background(), valid); err != nil {
		t.Fatalf("authorization without organization refused: %v", err)
	}
	if _, err := service.Authorize(context.Background(), 7, valid); !errors.Is(err, mcpgrant.ErrInvalidRequest) {
		t.Fatalf("approval without organization: %v", err)
	}
}

func TestMCPConfigRejectsInsecureOrAmbiguousEndpoints(t *testing.T) {
	for _, endpoint := range []string{"http://public.example.test", "https://api.example.test/prefix", "https://user@api.example.test", "https://api.example.test?host=evil", "https://api.example.test#fragment"} {
		if _, err := NewMCPService(mcpValidationStore{}, MCPConfig{PublicURL: endpoint, AppURL: "https://app.example.test"}); err == nil {
			t.Fatalf("accepted %s", endpoint)
		}
	}
}
