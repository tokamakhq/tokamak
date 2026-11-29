package server

import "testing"

// agentAttribution() decides whether auth's agent classification becomes a
// trusted delegation claim. Every branch that drops or rewrites the value is
// security-relevant: the auth-method gate, the identity shape check, the
// positive-revision requirement, and re-deriving the type from the identity
// instead of trusting the wire field.
func TestIdentityResponseAgentAttribution(t *testing.T) {
	cases := map[string]struct {
		in               identityResponse
		wantType, wantID string
		wantRevision     int64
	}{
		"api key with built-in assignment": {
			in:       identityResponse{AuthMethod: "api_key", AgentType: "claude_code", AgentID: "claude_code", AgentRevision: 1},
			wantType: "claude_code", wantID: "claude_code", wantRevision: 1,
		},
		"api key with custom assignment, identity trimmed": {
			in:       identityResponse{AuthMethod: "apikey", AgentType: "custom", AgentID: " custom:0123456789abcdef ", AgentRevision: 7},
			wantType: "custom", wantID: "custom:0123456789abcdef", wantRevision: 7,
		},
		"type is recomputed from the identity, never trusted from the wire": {
			in:       identityResponse{AuthMethod: "api_key", AgentType: "codex", AgentID: "claude_code", AgentRevision: 2},
			wantType: "claude_code", wantID: "claude_code", wantRevision: 2,
		},
		"unassigned api key": {
			in: identityResponse{AuthMethod: "api_key"},
		},
		"malformed identity is dropped": {
			in: identityResponse{AuthMethod: "api_key", AgentType: "custom", AgentID: "custom:not-hex", AgentRevision: 1},
		},
		"unknown built-in is dropped": {
			in: identityResponse{AuthMethod: "api_key", AgentType: "gpt", AgentID: "gpt", AgentRevision: 1},
		},
		"identity without a positive revision is dropped": {
			in: identityResponse{AuthMethod: "api_key", AgentType: "codex", AgentID: "codex", AgentRevision: 0},
		},
		"session principal never carries an agent": {
			in: identityResponse{AuthMethod: "jwt", AgentType: "codex", AgentID: "codex", AgentRevision: 3},
		},
		"service principal never carries an agent": {
			in: identityResponse{AuthMethod: "service", AgentType: "codex", AgentID: "codex", AgentRevision: 3},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotType, gotID, gotRevision := tc.in.agentAttribution()
			if gotType != tc.wantType || gotID != tc.wantID || gotRevision != tc.wantRevision {
				t.Fatalf("agentAttribution() = (%q, %q, %d), want (%q, %q, %d)",
					gotType, gotID, gotRevision, tc.wantType, tc.wantID, tc.wantRevision)
			}
		})
	}
}
