package modelrouter

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func validPolicy() *Policy {
	return &Policy{
		Enabled:           true,
		ClassifierModel:   DefaultClassifierModel,
		MinConfidence:     DefaultMinConfidence,
		ClassifierTimeout: DefaultClassifierTimeout,
		Tiers: []Tier{
			{Name: "fast", Description: "easy", Models: []string{"mock/small"}},
			{Name: "balanced", Description: "ordinary", Models: []string{"mock/medium"}},
			{Name: "frontier", Description: "hard", Models: []string{"mock/large", "mock/large-b"}},
		},
		Version: 1,
	}
}

func TestPolicyValidate(t *testing.T) {
	require.NoError(t, validPolicy().Validate())

	cases := map[string]func(p *Policy){
		"no classifier":         func(p *Policy) { p.ClassifierModel = "" },
		"classifier is virtual": func(p *Policy) { p.ClassifierModel = "tokamak/auto" },
		"confidence above one":  func(p *Policy) { p.MinConfidence = 1.5 },
		"timeout too short":     func(p *Policy) { p.ClassifierTimeout = 10 * time.Millisecond },
		"one tier":              func(p *Policy) { p.Tiers = p.Tiers[:1] },
		"bad tier name":         func(p *Policy) { p.Tiers[0].Name = "Fast Tier" },
		"duplicate tier":        func(p *Policy) { p.Tiers[1].Name = "fast" },
		"no description":        func(p *Policy) { p.Tiers[0].Description = "" },
		"long description":      func(p *Policy) { p.Tiers[0].Description = strings.Repeat("d", MaxTierDescription+1) },
		"empty tier":            func(p *Policy) { p.Tiers[0].Models = nil },
		"routes to itself":      func(p *Policy) { p.Tiers[0].Models = []string{"tokamak/auto"} },
		"duplicate model":       func(p *Policy) { p.Tiers[2].Models = []string{"mock/large", "mock/large"} },
		"unknown fallback":      func(p *Policy) { p.FallbackTier = "premium" },
		"negative sticky":       func(p *Policy) { p.StickyMinContextTokens = -1 },
		"sticky too large":      func(p *Policy) { p.StickyMinContextTokens = MaxStickyMinContextTokens + 1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := validPolicy()
			mutate(p)
			var verr *ValidationError
			require.ErrorAs(t, p.Validate(), &verr)
		})
	}
}

func TestPolicyNormalizeAndFallback(t *testing.T) {
	p := validPolicy()
	p.ClassifierModel = "  JEV/Jev-Latest "
	p.Tiers[0].Name = " FAST "
	p.Tiers[0].Models = []string{" Mock/Small ", "", "  "}
	p.Normalize()
	require.Equal(t, "jev/jev-latest", p.ClassifierModel)
	require.Equal(t, "fast", p.Tiers[0].Name)
	require.Equal(t, []string{"mock/small"}, p.Tiers[0].Models)

	require.Equal(t, 2, p.FallbackIndex(), "no fallback tier means the strongest")
	p.FallbackTier = "balanced"
	require.Equal(t, 1, p.FallbackIndex())
	require.Equal(t, "platform", p.Scope())
	org := uint(7)
	p.OrganizationID = &org
	require.Equal(t, "organization", p.Scope())
}

func TestIsVirtualModel(t *testing.T) {
	require.True(t, IsVirtualModel("tokamak/auto"))
	require.True(t, IsVirtualModel("  Tokamak/Auto "))
	require.False(t, IsVirtualModel("auto"))
	require.False(t, IsVirtualModel("tokamak/auto-2"))
}

func TestPolicyValidate_TasksAndStrengths(t *testing.T) {
	good := func() *Policy {
		p := validPolicy()
		p.Tasks = DefaultTasks()
		p.TaskMinConfidence = 0.5
		p.Tiers[2].Strengths = map[string][]string{"mock/large": {"math"}, "mock/large-b": {"coding", "frontend"}}
		return p
	}
	require.NoError(t, good().Validate())

	cases := map[string]func(p *Policy){
		"strengths without tasks":    func(p *Policy) { p.Tasks = nil },
		"strength for another model": func(p *Policy) { p.Tiers[2].Strengths["mock/small"] = []string{"chat"} },
		"strength naming no task":    func(p *Policy) { p.Tiers[2].Strengths["mock/large"] = []string{"poetry"} },
		"a task twice for one model": func(p *Policy) { p.Tiers[2].Strengths["mock/large"] = []string{"math", "math"} },
		"one task only":              func(p *Policy) { p.Tasks = p.Tasks[:1]; p.Tiers[2].Strengths = nil },
		"task named twice":           func(p *Policy) { p.Tasks[1].Name = p.Tasks[0].Name },
		"task without a description": func(p *Policy) { p.Tasks[0].Description = "" },
		"task with a bad name":       func(p *Policy) { p.Tasks[0].Name = "Front End" },
		"task floor out of range":    func(p *Policy) { p.TaskMinConfidence = 1.2 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := good()
			mutate(p)
			var ve *ValidationError
			require.ErrorAs(t, p.Validate(), &ve)
		})
	}

	t.Run("normalize lower-cases strengths and drops empty ones", func(t *testing.T) {
		p := good()
		p.Tiers[2].Strengths = map[string][]string{" Mock/Large ": {" MATH ", ""}, "mock/large-b": {" "}}
		p.Normalize()
		require.Equal(t, map[string][]string{"mock/large": {"math"}}, p.Tiers[2].Strengths)
		require.NoError(t, p.Validate())
		p.Tiers[2].Strengths = map[string][]string{"mock/large": {""}}
		p.Normalize()
		require.Nil(t, p.Tiers[2].Strengths)
	})
}
