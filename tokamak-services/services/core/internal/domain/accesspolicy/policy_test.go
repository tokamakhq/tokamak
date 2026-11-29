package accesspolicy

import "testing"

func allow(kind ScopeKind, models ...string) Policy {
	return Policy{ScopeKind: kind, AllowedModels: models, EnforcementMode: ModeBlock}
}

// TestIntersectionNarrowsNeverWidens is the core guarantee. A lower level may
// only take away.
func TestIntersectionNarrowsNeverWidens(t *testing.T) {
	// Platform permits two models; the org narrows to one.
	set := NewSet(
		allow(ScopePlatform, "claude-opus-5", "claude-sonnet-5"),
		allow(ScopeOrg, "claude-sonnet-5"),
	)
	if d := set.AllowsModel("claude-sonnet-5", "anthropic"); !d.Allowed {
		t.Error("a model both levels permit must survive")
	}
	if d := set.AllowsModel("claude-opus-5", "anthropic"); d.Allowed {
		t.Error("the org's narrower list must win over the platform's")
	}

	// A lower level naming a model the ceiling excludes cannot re-admit it.
	widening := NewSet(
		allow(ScopePlatform, "claude-sonnet-5"),
		allow(ScopeAPIKey, "claude-opus-5", "claude-sonnet-5"),
	)
	if d := widening.AllowsModel("claude-opus-5", "anthropic"); d.Allowed {
		t.Error("a key policy must not widen past the platform ceiling")
	}
}

// TestEmptyMeansAll pins OpenRouter's rule. This is what makes intersection
// safe: a level with no opinion contributes nothing rather than emptying the
// set.
func TestEmptyMeansAll(t *testing.T) {
	set := NewSet(
		Policy{ScopeKind: ScopePlatform, EnforcementMode: ModeBlock},
		allow(ScopeTeam, "claude-opus-5"),
	)
	if d := set.AllowsModel("claude-opus-5", "anthropic"); !d.Allowed {
		t.Error("an empty platform list must not restrict anything")
	}
	if d := set.AllowsModel("gpt-5.5", "openai"); d.Allowed {
		t.Error("the team's list must still apply")
	}
	if d := NewSet().AllowsModel("anything", "anyone"); !d.Allowed {
		t.Error("no policies at all means no restriction")
	}
}

// TestProvidersComposeIndependently: a model may pass while its provider does
// not. Both dimensions intersect.
func TestProvidersComposeIndependently(t *testing.T) {
	set := NewSet(Policy{
		ScopeKind:        ScopeOrg,
		AllowedProviders: []string{"anthropic"},
		EnforcementMode:  ModeBlock,
	})
	if d := set.AllowsModel("claude-opus-5", "anthropic"); !d.Allowed {
		t.Error("permitted provider must pass")
	}
	if d := set.AllowsModel("claude-opus-5", "bedrock"); d.Allowed {
		t.Error("a disallowed provider must refuse even for an allowed model")
	}
}

// TestBlockBeatsObserveRegardlessOfOrder is the regression test for a review
// finding: returning at the FIRST refusal short-circuited a wider observe
// policy over a narrower block one, so a request a block policy forbids was
// logged and let through.
func TestBlockBeatsObserveRegardlessOfOrder(t *testing.T) {
	set := NewSet(
		Policy{ScopeKind: ScopePlatform, AllowedModels: []string{"a"}, EnforcementMode: ModeObserve},
		Policy{ScopeKind: ScopeTeam, AllowedModels: []string{"c"}, EnforcementMode: ModeBlock},
	)
	d := set.AllowsModel("b", "p")
	if d.Allowed {
		t.Fatal("expected refusal")
	}
	if !d.Enforced {
		t.Error("a block policy anywhere in the set must enforce, even behind a wider observe policy")
	}
	if d.Reason != ScopeTeam {
		t.Errorf("reason = %q, want team (the level that blocks)", d.Reason)
	}
	// And the candidate must actually be filtered out.
	if got := set.FilterModels([]Candidate{{ModelPublicID: "b", ProviderPublicID: "p"}}); len(got) != 0 {
		t.Errorf("blocked candidate survived FilterModels: %+v", got)
	}

	// The converse: observe alone still does not enforce.
	observeOnly := NewSet(
		Policy{ScopeKind: ScopePlatform, AllowedModels: []string{"a"}, EnforcementMode: ModeObserve},
		Policy{ScopeKind: ScopeTeam, AllowedModels: []string{"a", "b"}, EnforcementMode: ModeObserve},
	)
	if d := observeOnly.AllowsModel("b", "p"); d.Enforced {
		t.Error("observe-only refusals must not enforce")
	}
}

// TestRefusalNamesTheRefusingLevel keeps the observe log and the error message
// useful.
func TestRefusalNamesTheRefusingLevel(t *testing.T) {
	set := NewSet(
		allow(ScopePlatform, "a", "b"),
		allow(ScopeTeam, "a"),
	)
	d := set.AllowsModel("b", "p")
	if d.Allowed {
		t.Fatal("expected refusal")
	}
	if d.Reason != ScopeTeam {
		t.Errorf("reason = %q, want team (the level that actually refused)", d.Reason)
	}
}

// TestObserveModeDoesNotEnforce covers the staged rollout: the decision is
// computed and reportable, but the request is not refused.
func TestObserveModeDoesNotEnforce(t *testing.T) {
	set := NewSet(Policy{
		ScopeKind:       ScopeOrg,
		AllowedModels:   []string{"claude-opus-5"},
		EnforcementMode: ModeObserve,
	})
	d := set.AllowsModel("gpt-5.5", "openai")
	if d.Allowed {
		t.Error("the decision must still record a refusal")
	}
	if d.Enforced {
		t.Error("observe mode must not enforce")
	}
}

// TestFilterModelsDropsDisallowedCandidates is the "filter every routing
// candidate BEFORE selection" half.
//
// A single admission check on the initially-chosen model is trivially bypassed
// by any request whose fallback lands on a disallowed one, so the router must
// never be offered a candidate it may not use.
func TestFilterModelsDropsDisallowedCandidates(t *testing.T) {
	set := NewSet(allow(ScopeTeam, "claude-opus-5"))
	got := set.FilterModels([]Candidate{
		{ModelPublicID: "claude-opus-5", ProviderPublicID: "anthropic"},
		{ModelPublicID: "gpt-5.5", ProviderPublicID: "openai"},
		{ModelPublicID: "claude-fable-5", ProviderPublicID: "anthropic"},
	})
	if len(got) != 1 || got[0].ModelPublicID != "claude-opus-5" {
		t.Fatalf("filtered candidates = %+v, want only claude-opus-5", got)
	}

	// In observe mode nothing is removed — the fallback list must not change
	// shape before enforcement is switched on, or observe would alter routing.
	observing := NewSet(Policy{
		ScopeKind: ScopeTeam, AllowedModels: []string{"claude-opus-5"},
		EnforcementMode: ModeObserve,
	})
	if got := observing.FilterModels([]Candidate{
		{ModelPublicID: "gpt-5.5", ProviderPublicID: "openai"},
	}); len(got) != 1 {
		t.Errorf("observe mode must not filter candidates, got %d", len(got))
	}
}

// An enforcement mode this package does not recognise must BLOCK, not degrade
// to observe. The migration's CHECK admits only observe|block today, so this
// pins the direction the code fails in when that changes: a mode nobody taught
// accesspolicy about refuses loudly rather than silently permitting everything
// the policy was created to forbid.
func TestUnknownEnforcementModeFailsClosed(t *testing.T) {
	for _, mode := range []EnforcementMode{"", "dry-run", "warn", "BLOCK"} {
		t.Run(string(mode), func(t *testing.T) {
			set := NewSet(Policy{
				ScopeKind:       ScopeOrg,
				AllowedModels:   []string{"claude-opus-5"},
				EnforcementMode: mode,
			})
			d := set.AllowsModel("gpt-4o", "openai")
			if d.Allowed {
				t.Fatalf("mode %q: allowed a model outside the allowlist", mode)
			}
			if !d.Enforced {
				t.Fatalf("mode %q: refusal not enforced — degraded to observe", mode)
			}
		})
	}
}
