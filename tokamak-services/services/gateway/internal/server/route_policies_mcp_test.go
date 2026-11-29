package server

import (
	"testing"

	"tokamak/contract"
)

// MCP dynamic client registration is reachable with no credential: a client
// registers before it holds one. The rest of /auth/mcp is unchanged.
func TestMCPRegistrationRouteIsPublic(t *testing.T) {
	for _, path := range []string{"/auth/mcp/register", "/api/auth/mcp/register"} {
		policy, ok := matchRoutePolicy("POST", path)
		if !ok || !policy.Public || policy.Service != contract.ServiceAuth {
			t.Fatalf("%s policy = %+v (matched %v), want public auth", path, policy, ok)
		}
		if policy, ok := matchRoutePolicy("GET", path); ok && policy.Public {
			t.Fatalf("GET %s must not be public", path)
		}
	}
	if policy, ok := matchRoutePolicy("GET", "/auth/mcp/clients/tmcp_client_x"); ok && policy.Public {
		t.Fatal("client lookup must not be public")
	}
}
