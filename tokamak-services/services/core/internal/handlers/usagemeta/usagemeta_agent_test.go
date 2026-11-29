package usagemeta

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/usagetracking"
)

func agentTestContext(principal *domain.Principal) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	if principal != nil {
		c.Set("principal", *principal)
	}
	return c
}

// Collect stamps the agent classification the delegation token carried — and
// only that: no header, no key lookup, nothing derived.
func TestCollectStampsAgentAttributionFromThePrincipal(t *testing.T) {
	c := agentTestContext(&domain.Principal{
		AuthMethod: domain.AuthMethodAPIKey,
		Credentials: map[string]string{
			"api_key_id": "11111111-1111-1111-1111-111111111111",
			"agent_id":   "custom:0123456789abcdef",
			"agent_type": "custom",
			// The revision is bridged as text and parsed back.
			"agent_revision": "6",
		},
	})
	m := Collect(c)
	if m.AgentID == nil || *m.AgentID != "custom:0123456789abcdef" || m.AgentType == nil || *m.AgentType != "custom" || m.AgentRevision == nil || *m.AgentRevision != 6 {
		t.Fatalf("agent attribution not collected: %+v", m)
	}
	var e usagetracking.UsageEvent
	m.Apply(&e)
	if e.AgentID == nil || *e.AgentID != "custom:0123456789abcdef" || e.AgentRevision == nil || *e.AgentRevision != 6 {
		t.Fatalf("Apply did not stamp the event: %+v", e)
	}

	// An unassigned key leaves every agent field nil.
	plain := Collect(agentTestContext(&domain.Principal{
		AuthMethod:  domain.AuthMethodAPIKey,
		Credentials: map[string]string{"api_key_id": "11111111-1111-1111-1111-111111111111"},
	}))
	if plain.AgentID != nil || plain.AgentType != nil || plain.AgentRevision != nil {
		t.Fatalf("unassigned key must collect nil agent fields: %+v", plain)
	}

	// A half-stamped triple never reaches the row: an identity without its
	// type, or without a positive revision, collects as unassigned.
	for name, creds := range map[string]map[string]string{
		"no type":       {"api_key_id": "11111111-1111-1111-1111-111111111111", "agent_id": "codex", "agent_revision": "1"},
		"zero revision": {"api_key_id": "11111111-1111-1111-1111-111111111111", "agent_id": "codex", "agent_type": "codex", "agent_revision": "0"},
		"no revision":   {"api_key_id": "11111111-1111-1111-1111-111111111111", "agent_id": "codex", "agent_type": "codex"},
	} {
		partial := Collect(agentTestContext(&domain.Principal{AuthMethod: domain.AuthMethodAPIKey, Credentials: creds}))
		if partial.AgentID != nil || partial.AgentType != nil || partial.AgentRevision != nil {
			t.Fatalf("%s: a partial triple must collect nothing: %+v", name, partial)
		}
	}

	// A session principal carrying stray agent credentials is ignored.
	session := Collect(agentTestContext(&domain.Principal{
		AuthMethod:  domain.AuthMethodJWT,
		Credentials: map[string]string{"agent_id": "codex"},
	}))
	if session.AgentID != nil {
		t.Fatal("agent attribution must come only from an API-key principal")
	}
}
