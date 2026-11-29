package usagelimitguard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagelimits"
)

func taggedRequest(principal *contract.Principal, tags ...string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for _, tag := range tags {
		c.Request.Header.Add("X-Tokamak-Tag", tag)
	}
	if principal != nil {
		c.Request = c.Request.WithContext(contract.ContextWithAuthorizedRequest(c.Request.Context(), contract.AuthorizedRequest{Principal: *principal}))
	}
	return c
}

// Tags reach a budget only on an agent's key, and "agent" comes only from the
// gateway-signed service-account claim.
func TestApplyAgentTagsOnlyOnSignedAgentKeys(t *testing.T) {
	var agent bool
	var tags, malformed []string

	ApplyAgentTags(taggedRequest(&contract.Principal{ID: 4, OrgID: 7}, "user:u_1"), &agent, &tags, &malformed)
	if agent || tags != nil {
		t.Fatalf("a personal key's tags must stay labels: agent=%v tags=%v", agent, tags)
	}
	ApplyAgentTags(taggedRequest(nil, "user:u_1"), &agent, &tags, &malformed)
	if agent || tags != nil {
		t.Fatalf("no principal, no agent: agent=%v tags=%v", agent, tags)
	}

	c := taggedRequest(&contract.Principal{ID: 4, OrgID: 7, ServiceAccountID: "sa_0123"}, "app:drive, User:U_1", "user:bad value")
	c.Request.Header.Add("Tokamak-Tag", "tier:guest")
	ApplyAgentTags(c, &agent, &tags, &malformed)
	if !agent || strings.Join(tags, ",") != "app:drive,tier:guest,user:u_1" || strings.Join(malformed, ",") != "user" {
		t.Fatalf("agent=%v tags=%v malformed=%v", agent, tags, malformed)
	}

	subject := ResolveSubject(c.Request.Context(), c, &usagelimits.Service{}, 4)
	if !subject.Agent || len(subject.Tags) != 3 {
		t.Fatalf("ResolveSubject dropped the agent tags: %+v", subject)
	}
}

// A per-tag refusal is the client's to fix: 400 with the budget named, never
// the 429 a client reads as "allowance used", and no Retry-After.
func TestWriteLimitExceededTagRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	name := "Each guest"
	err := &usagelimits.LimitExceededError{Result: &usagelimits.CheckResult{TagRefusal: &usagelimits.TagRefusal{
		PolicyID: 12, PolicyName: &name, TagKey: "user", Reason: usagelimits.TagRefusalMissing,
	}}}
	if !WriteLimitExceeded(c, err) {
		t.Fatal("the refusal was not written")
	}
	if w.Code != http.StatusBadRequest || w.Header().Get("Retry-After") != "" {
		t.Fatalf("status=%d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	budget, _ := body["budget"].(map[string]any)
	if budget["tag_key"] != "user" || budget["reason"] != "missing" || budget["name"] != "Each guest" || budget["scope_kind"] != "agent" {
		t.Fatalf("budget = %v", body)
	}
	if !strings.Contains(w.Body.String(), "budget_tag_required") || !strings.Contains(w.Body.String(), "send X-Tokamak-Tag user:") {
		t.Fatalf("body = %s", w.Body.String())
	}
}
