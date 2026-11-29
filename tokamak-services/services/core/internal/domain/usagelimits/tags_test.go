package usagelimits

import (
	"strings"
	"testing"
)

func agentPolicy(id int64, mutate ...func(*Policy)) Policy {
	return policy(id, ScopeAgent, append([]func(*Policy){func(p *Policy) {
		p.ScopeID = uintPtr(77)
		p.OrganizationID = uintPtr(5)
		p.LimitUSD = usdPtr("10")
	}}, mutate...)...)
}

func perTag(key string) func(*Policy) {
	return func(p *Policy) {
		p.Allocation = AllocationPerTag
		p.TagKey = strPtr(key)
	}
}

func requiring(tags ...string) func(*Policy) {
	return func(p *Policy) { p.TagMatch = tags }
}

func limit(usd string) func(*Policy) {
	return func(p *Policy) { p.LimitUSD = usdPtr(usd) }
}

func TestParseRequestTags(t *testing.T) {
	tags, malformed := ParseRequestTags([]string{"app:drive, User:U_1", "tier:guest,,user:bad value", " APP:drive "})
	if strings.Join(tags, ",") != "app:drive,tier:guest,user:u_1" {
		t.Fatalf("tags = %v", tags)
	}
	if strings.Join(malformed, ",") != "user" {
		t.Fatalf("malformed keys = %v", malformed)
	}

	// The label path stops at 16 tags; the budget path must not, or a key that
	// sorts late would vanish and the request would escape its allowance.
	many := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		many = append(many, "a"+strings.Repeat("x", i))
	}
	many = append(many, "zz-user:late")
	tags, _ = ParseRequestTags([]string{strings.Join(many, ",")})
	if len(tags) != 21 || tags[20] != "zz-user:late" {
		t.Fatalf("budget tags were capped: %d %v", len(tags), tags[len(tags)-1])
	}
}

func TestTagValue(t *testing.T) {
	p := agentPolicy(1, perTag("user"))
	cases := []struct {
		name      string
		subject   Subject
		value     string
		refusal   string
		subjectID string
	}{
		{"one value", Subject{Tags: []string{"app:drive", "user:u_1"}}, "user:u_1", "", "tag:user:u_1"},
		{"none", Subject{Tags: []string{"app:drive"}}, "", TagRefusalMissing, SharedSubjectKey},
		{"empty value is none", Subject{Tags: []string{"user:"}}, "", TagRefusalMissing, SharedSubjectKey},
		{"two values", Subject{Tags: []string{"user:u_1", "user:u_2"}}, "", TagRefusalAmbiguous, SharedSubjectKey},
		{"malformed value", Subject{Tags: []string{"user:u_1"}, MalformedTagKeys: []string{"user"}}, "", TagRefusalMalformed, SharedSubjectKey},
		{"another key's prefix", Subject{Tags: []string{"username:x"}}, "", TagRefusalMissing, SharedSubjectKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value, refusal := TagValue(p, tc.subject)
			if value != tc.value || refusal != tc.refusal {
				t.Fatalf("TagValue = (%q, %q), want (%q, %q)", value, refusal, tc.value, tc.refusal)
			}
			if got := SubjectKey(p, tc.subject); got != tc.subjectID {
				t.Fatalf("SubjectKey = %q, want %q", got, tc.subjectID)
			}
		})
	}
	if got := CheckTagValues([]Policy{agentPolicy(2), p}, Subject{}); got == nil || got.PolicyID != 1 || got.Reason != TagRefusalMissing {
		t.Fatalf("CheckTagValues = %+v", got)
	}
	if got := CheckTagValues([]Policy{agentPolicy(2)}, Subject{}); got != nil {
		t.Fatalf("a shared agent budget needs no tag: %+v", got)
	}
}

func TestValidateTagFields(t *testing.T) {
	cases := []struct {
		name string
		p    Policy
		want string
	}{
		{"agent shared", agentPolicy(1), ""},
		{"agent per tag", agentPolicy(1, perTag("user"), requiring("tier:guest")), ""},
		{"agent needs organization", agentPolicy(1, func(p *Policy) { p.OrganizationID = nil }), "agent budgets require organization_id"},
		{"agent per user", agentPolicy(1, func(p *Policy) { p.Allocation = AllocationPerUser }), "shared or per_tag"},
		{"per tag without key", agentPolicy(1, func(p *Policy) { p.Allocation = AllocationPerTag }), "requires tag_key"},
		{"key without per tag", agentPolicy(1, func(p *Policy) { p.TagKey = strPtr("user") }), "requires tag_key"},
		{"key with colon", agentPolicy(1, perTag("user:id")), "tag_key must match"},
		{"malformed tag", agentPolicy(1, requiring("Tier Guest")), "tag_match: every tag"},
		{"tag names a key value", agentPolicy(1, perTag("user"), requiring("user:u_1")), "may not name a value"},
		{"team with tags", policy(1, ScopeTeam, func(p *Policy) {
			p.OrganizationID = uintPtr(5)
			p.LimitUSD = usdPtr("1")
			p.TagMatch = []string{"tier:guest"}
		}), "only valid on agent budgets"},
		{"organization per tag", policy(1, ScopeOrganization, func(p *Policy) { p.LimitUSD = usdPtr("1"); p.Allocation = AllocationPerTag }), "per_tag allocation is only valid on agent budgets"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePolicy(tc.p)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	tooMany := make([]string, MaxTagMatch+1)
	for i := range tooMany {
		tooMany[i] = "t:" + strings.Repeat("a", i+1)
	}
	if err := ValidatePolicy(agentPolicy(1, requiring(tooMany...))); err == nil {
		t.Fatal("more than MaxTagMatch tags must be refused")
	}
}

func TestNormalizeTagFields(t *testing.T) {
	if got := NormalizeTagMatch([]string{" Tier:Guest ", "tier:guest", "", "app:drive"}); strings.Join(got, ",") != "app:drive,tier:guest" {
		t.Fatalf("NormalizeTagMatch = %v", got)
	}
	if got := NormalizeTagKey(strPtr(" User: ")); got == nil || *got != "user" {
		t.Fatalf("NormalizeTagKey = %v", got)
	}
	if got := NormalizeTagKey(strPtr(" : ")); got != nil {
		t.Fatalf("an empty key clears: %v", *got)
	}
}

// The agent's broader budgets clamp its narrower ones; organization budgets
// clamp all of them, whatever their allocation, because an agent is one
// principal.
func TestAgentBudgetHierarchy(t *testing.T) {
	agentCap := agentPolicy(10, limit("150"))
	guestPool := agentPolicy(11, requiring("tier:guest"), limit("5"))
	clientPool := agentPolicy(12, requiring("tier:client"), limit("100"))
	eachUser := agentPolicy(13, perTag("user"), limit("20"))

	cases := []struct {
		name       string
		child      Policy
		candidates []Policy
		parents    []int64
	}{
		{"per guest above the guest pool", agentPolicy(0, requiring("tier:guest"), perTag("user"), limit("6")), []Policy{agentCap, guestPool, clientPool, eachUser}, []int64{11}},
		{"per guest within every cap", agentPolicy(0, requiring("tier:guest"), perTag("user"), limit("0.25")), []Policy{agentCap, guestPool, clientPool, eachUser}, nil},
		{"guest pool above the agent cap", agentPolicy(0, requiring("tier:guest"), limit("200")), []Policy{agentCap, clientPool}, []int64{10}},
		{"equal shared budgets are siblings", agentPolicy(0, requiring("tier:guest"), limit("50")), []Policy{guestPool}, nil},
		{"per client above every user's allowance", agentPolicy(0, requiring("tier:client"), perTag("user"), limit("30")), []Policy{eachUser}, []int64{13}},
		{"another agent never clamps", agentPolicy(0, limit("500")), []Policy{agentPolicy(20, limit("1"), func(p *Policy) { p.ScopeID = uintPtr(78) })}, nil},
		{"organization per-user caps the agent", agentPolicy(0, perTag("user"), limit("50")), []Policy{policy(30, ScopeOrganization, func(p *Policy) {
			p.ScopeID = uintPtr(5)
			p.Allocation = AllocationPerUser
			p.LimitUSD = usdPtr("40")
		})}, []int64{30}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			for _, v := range ValidateAgainstAncestors(tc.child, tc.candidates) {
				got = append(got, v.ParentPolicyID)
			}
			if len(got) != len(tc.parents) {
				t.Fatalf("violations from %v, want %v", got, tc.parents)
			}
			for i := range got {
				if got[i] != tc.parents[i] {
					t.Fatalf("violations from %v, want %v", got, tc.parents)
				}
			}
		})
	}
	// A team or member budget never sees an agent's budgets as ancestors.
	if IsComparableAncestor(policy(0, ScopeUser, limit("999")), agentCap) {
		t.Fatal("agent budgets must not clamp member budgets")
	}
}

// Equal spend: the request count breaks the tie, heaviest first.
func TestHeaviestTagPeriods(t *testing.T) {
	p := agentPolicy(1, perTag("user"))
	periods := make([]PeriodStatus, MaxTagPeriods+5)
	for i := range periods {
		periods[i] = PeriodStatus{PolicyID: 1, SubjectKey: "tag:user:u", Used: Amount{CostUSD: *usdPtr("0.01")}}
		periods[i].Used.Requests = int64(i)
	}
	got := heaviestTagPeriods(p, periods)
	if len(got) != MaxTagPeriods || got[0].Used.Requests != int64(MaxTagPeriods+4) {
		t.Fatalf("kept %d, heaviest first %d", len(got), got[0].Used.Requests)
	}
	shared := agentPolicy(2)
	if len(heaviestTagPeriods(shared, make([]PeriodStatus, MaxTagPeriods+5))) != MaxTagPeriods+5 {
		t.Fatal("only per_tag budgets are trimmed")
	}
}

// The scope preview keeps tag-limited agent budgets in their own groups: a
// tier:guest pool never reads as a limit on all of the agent's traffic.
func TestResolveEffectiveSeparatesTaggedAgentBudgets(t *testing.T) {
	groups := ResolveEffective([]Policy{
		agentPolicy(1, limit("150")),
		agentPolicy(2, requiring("tier:guest"), limit("5")),
	})
	if len(groups) != 2 {
		t.Fatalf("groups = %+v", groups)
	}
	for _, g := range groups {
		want := "150"
		if len(g.TagMatch) == 1 {
			want = "5" // the guest group is bound by its own pool, under the cap
		}
		if got := g.Dimensions[0].Limit.String(); got != want {
			t.Fatalf("group %v limit %s, want %s", g.TagMatch, got, want)
		}
	}
}
