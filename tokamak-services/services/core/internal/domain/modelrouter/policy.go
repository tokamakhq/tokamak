// Package modelrouter implements the `tokamak/auto` virtual model: a request
// that names it is served by a real catalog model chosen per request.
//
// The choice is two steps. A System One classifier (TypeSafe Jev, a provider
// of kind `jev`) reads the latest human request and answers one Choice
// question — which of the policy's tiers, ordered cheapest to strongest, is
// the cheapest one that would answer it well. The router then takes the first
// candidate model in that tier that is servable, generative, large enough for
// the request and permitted by the caller's access policies, escalating to the
// next tier when none is.
//
// The chosen catalog id replaces the requested one BEFORE the dialect handler
// resolves it, so admission, usage limits, pricing, the provider forward and
// the usage row are exactly those of a request that had named that model.
// Nothing downstream knows the request said `tokamak/auto` except the routing
// record (token_usage.routing_decision.model_route).
package modelrouter

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

// VirtualModelID is the model id clients send to be auto-routed. It is
// defined in the model domain so the alias validation there can refuse it.
const VirtualModelID = domainmodel.VirtualAutoModelID

// IsVirtualModel reports whether a requested model id names the router.
// Matching is case-insensitive and ignores surrounding whitespace. (Catalog
// ids themselves are lowercase — NormalizeModelKey slugs them — which is why
// Normalize can lowercase a policy's candidates.)
func IsVirtualModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), VirtualModelID)
}

const (
	// DefaultClassifierModel is the catalog id of TypeSafe's flagship System
	// One model as a `jev` provider syncs it.
	DefaultClassifierModel = "jev/jev-latest"
	// DefaultMinConfidence is the confidence floor below which the classified
	// tier is escalated one step. 0.5 was the best threshold on the
	// 34-prompt evaluation (0.3 missed the one
	// low-confidence under-route, 0.7 over-routed three prompts).
	DefaultMinConfidence = 0.5
	// DefaultClassifierTimeout bounds the classifier call. A warm Jev call
	// takes ~250-300 ms; past the bound the request goes to the fallback tier
	// instead of waiting.
	DefaultClassifierTimeout = 1500 * time.Millisecond

	MinClassifierTimeout = 100 * time.Millisecond
	MaxClassifierTimeout = 10 * time.Second
	MinTiers             = 2
	MaxTiers             = 6
	MaxModelsPerTier     = 8
	MaxTierDescription   = 600

	// DefaultTaskMinConfidence is the floor below which the classified kind of
	// work is ignored and the tier's own order serves. 0.5, as for the tier:
	// every one of the 46 prompts of the task evaluation (eval3) was above it; the lowest answer was 0.67.
	DefaultTaskMinConfidence = 0.5
	MinTasks                 = 2
	MaxTasks                 = 12
	MaxTaskDescription       = 300

	// DefaultStickyMinContextTokens is the context size a new policy draft
	// keeps a conversation on its model from. Past ~20K tokens a switch
	// forfeits a provider prompt cache worth more than the cheaper model
	// saves: a cache read costs a tenth of fresh input, so staying is cheaper
	// whenever the cheaper model's input price is above a tenth of the current
	// model's.
	DefaultStickyMinContextTokens = 20000
	MaxStickyMinContextTokens     = 2000000
)

var tierNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Tier is one quality level: a description the classifier judges the request
// against, and the candidate models that serve it in preference order.
//
// Strengths names, per candidate, the kinds of work (Policy.Tasks) it is the
// better choice for within this tier. A request classified as one of them
// tries the models strong at it first, in their listed order, then the rest —
// so a frontier tier can send math to one model and front-end work to
// another instead of always to its first model.
type Tier struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Models      []string            `json:"models"`
	Strengths   map[string][]string `json:"strengths,omitempty"`
}

// StrongAt reports whether model is listed as strong at task in this tier.
func (t Tier) StrongAt(model, task string) bool {
	if task == "" {
		return false
	}
	for _, s := range t.Strengths[model] {
		if s == task {
			return true
		}
	}
	return false
}

// Task is one kind of work the classifier can name — coding, math, writing —
// with the description it judges the request against.
type Task struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Policy is one routing configuration. The platform default has a nil
// OrganizationID; an organization's own row overrides it entirely, including
// switching the virtual model off for that organization.
type Policy struct {
	ID                uint
	OrganizationID    *uint
	Enabled           bool
	ClassifierModel   string
	MinConfidence     float64
	ClassifierTimeout time.Duration
	// FallbackTier serves requests the classifier could not judge (error,
	// timeout, no human text). Empty means the strongest tier: when the
	// router cannot show a cheaper model is good enough, it does not guess.
	FallbackTier string
	// Tiers are ordered cheapest first. The order is the escalation order.
	Tiers []Tier
	// Tasks are the kinds of work the classifier names alongside the tier, in
	// the same call. Empty: no task question is asked and tier strengths are
	// not allowed. TaskMinConfidence is the floor below which the answer is
	// ignored.
	Tasks             []Task
	TaskMinConfidence float64
	// PreferNativeAPI orders a tier's candidates so a request tries the models
	// of the family whose API it speaks first: anthropic/* for the Messages
	// API (Claude Code), openai/* for the Responses API. Chat Completions is
	// every family's second API, so it has no preference. Strengths come
	// first; this breaks ties.
	PreferNativeAPI bool
	// EscalateOnCorrection: when the classifier says a follow-up corrects the
	// previous answer ("that didn't work", "try again") and that answer came
	// from below the strongest tier, the follow-up starts one tier above it.
	EscalateOnCorrection bool
	// StickyMinContextTokens: from this estimated request size on, a new turn
	// of a session stays on the model that served the previous one instead of
	// moving to another model of the same or a cheaper tier, so it keeps that
	// model's prompt cache. A stronger tier still wins. 0 turns it off.
	StickyMinContextTokens int
	Version                int
	UpdatedBy              *uint
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// Scope names where the effective policy came from, for the routing record.
func (p *Policy) Scope() string {
	if p.OrganizationID != nil {
		return "organization"
	}
	return "platform"
}

// TaskIndex returns the position of a task by name, or -1.
func (p *Policy) TaskIndex(name string) int {
	for i, t := range p.Tasks {
		if t.Name == name {
			return i
		}
	}
	return -1
}

// TierIndex returns the position of a tier by name, or -1.
func (p *Policy) TierIndex(name string) int {
	for i, t := range p.Tiers {
		if t.Name == name {
			return i
		}
	}
	return -1
}

// AsksCorrection reports whether the classifier is asked, on a follow-up,
// whether it corrects the previous answer: when the policy escalates on a
// correction, or keeps long conversations on their model (a correction must
// not stick). Neither on — every policy from before that schema change — asks nothing
// new.
func (p *Policy) AsksCorrection() bool {
	return p.EscalateOnCorrection || p.StickyMinContextTokens > 0
}

// modelTier returns the tier a model serves from, or -1: the tier at rank
// when it lists the model (a model may sit in several tiers), else the first
// that does.
func (p *Policy) modelTier(model string, rank int) int {
	if rank >= 0 && rank < len(p.Tiers) && slices.Contains(p.Tiers[rank].Models, model) {
		return rank
	}
	for i, t := range p.Tiers {
		if slices.Contains(t.Models, model) {
			return i
		}
	}
	return -1
}

// FallbackIndex is the tier used when the classifier gives no usable answer.
func (p *Policy) FallbackIndex() int {
	if i := p.TierIndex(p.FallbackTier); i >= 0 {
		return i
	}
	return len(p.Tiers) - 1
}

// Normalize trims every field and lower-cases ids, the form the catalog keys
// on. Validate expects a normalized policy.
func (p *Policy) Normalize() {
	p.ClassifierModel = strings.ToLower(strings.TrimSpace(p.ClassifierModel))
	p.FallbackTier = strings.ToLower(strings.TrimSpace(p.FallbackTier))
	for i := range p.Tiers {
		t := &p.Tiers[i]
		t.Name = strings.ToLower(strings.TrimSpace(t.Name))
		t.Description = strings.TrimSpace(t.Description)
		models := make([]string, 0, len(t.Models))
		for _, m := range t.Models {
			if m = strings.ToLower(strings.TrimSpace(m)); m != "" {
				models = append(models, m)
			}
		}
		t.Models = models
		if len(t.Strengths) > 0 {
			strengths := make(map[string][]string, len(t.Strengths))
			for m, tasks := range t.Strengths {
				m = strings.ToLower(strings.TrimSpace(m))
				var kept []string
				for _, task := range tasks {
					if task = strings.ToLower(strings.TrimSpace(task)); task != "" {
						kept = append(kept, task)
					}
				}
				if m != "" && len(kept) > 0 {
					strengths[m] = append(strengths[m], kept...)
				}
			}
			t.Strengths = strengths
		}
		if len(t.Strengths) == 0 {
			t.Strengths = nil
		}
	}
	for i := range p.Tasks {
		p.Tasks[i].Name = strings.ToLower(strings.TrimSpace(p.Tasks[i].Name))
		p.Tasks[i].Description = strings.TrimSpace(p.Tasks[i].Description)
	}
}

// ValidationError is a policy the router cannot run. The message names the
// field so an administrator can fix it.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// Validate checks the structural rules. Whether the named models exist in the
// catalog is checked by the service, which can see it.
func (p *Policy) Validate() error {
	if p.ClassifierModel == "" {
		return invalid("classifier_model is required")
	}
	if IsVirtualModel(p.ClassifierModel) {
		return invalid("classifier_model cannot be %s", VirtualModelID)
	}
	if p.MinConfidence < 0 || p.MinConfidence > 1 {
		return invalid("min_confidence must be between 0 and 1")
	}
	if p.ClassifierTimeout < MinClassifierTimeout || p.ClassifierTimeout > MaxClassifierTimeout {
		return invalid("classifier_timeout_ms must be between %d and %d",
			MinClassifierTimeout.Milliseconds(), MaxClassifierTimeout.Milliseconds())
	}
	if len(p.Tiers) < MinTiers || len(p.Tiers) > MaxTiers {
		return invalid("a policy needs between %d and %d tiers, ordered cheapest first", MinTiers, MaxTiers)
	}
	names := make(map[string]bool, len(p.Tiers))
	for i, t := range p.Tiers {
		if !tierNamePattern.MatchString(t.Name) {
			return invalid("tiers[%d].name %q must be 1-32 characters of a-z, 0-9, '_' or '-'", i, t.Name)
		}
		if names[t.Name] {
			return invalid("tier name %q is used twice", t.Name)
		}
		names[t.Name] = true
		if t.Description == "" {
			return invalid("tier %q needs a description: it is what the classifier judges the request against", t.Name)
		}
		if len([]rune(t.Description)) > MaxTierDescription {
			return invalid("tier %q description is longer than %d characters", t.Name, MaxTierDescription)
		}
		if len(t.Models) == 0 || len(t.Models) > MaxModelsPerTier {
			return invalid("tier %q needs between 1 and %d models", t.Name, MaxModelsPerTier)
		}
		seen := make(map[string]bool, len(t.Models))
		for _, m := range t.Models {
			if IsVirtualModel(m) {
				return invalid("tier %q cannot route to %s itself", t.Name, VirtualModelID)
			}
			if seen[m] {
				return invalid("tier %q lists %q twice", t.Name, m)
			}
			seen[m] = true
		}
	}
	if p.FallbackTier != "" && !names[p.FallbackTier] {
		return invalid("fallback_tier %q is not one of the tiers", p.FallbackTier)
	}
	if p.StickyMinContextTokens < 0 || p.StickyMinContextTokens > MaxStickyMinContextTokens {
		return invalid("sticky_min_context_tokens must be between 0 (off) and %d", MaxStickyMinContextTokens)
	}
	return p.validateTasks()
}

// validateTasks checks the kinds of work and the tier strengths that name
// them.
func (p *Policy) validateTasks() error {
	if p.TaskMinConfidence < 0 || p.TaskMinConfidence > 1 {
		return invalid("task_min_confidence must be between 0 and 1")
	}
	if len(p.Tasks) > 0 && (len(p.Tasks) < MinTasks || len(p.Tasks) > MaxTasks) {
		return invalid("tasks: a policy names between %d and %d kinds of work, or none", MinTasks, MaxTasks)
	}
	tasks := make(map[string]bool, len(p.Tasks))
	for i, t := range p.Tasks {
		if !tierNamePattern.MatchString(t.Name) {
			return invalid("tasks[%d].name %q must be 1-32 characters of a-z, 0-9, '_' or '-'", i, t.Name)
		}
		if tasks[t.Name] {
			return invalid("task %q is named twice", t.Name)
		}
		tasks[t.Name] = true
		if t.Description == "" {
			return invalid("task %q needs a description: it is what the classifier judges the request against", t.Name)
		}
		if len([]rune(t.Description)) > MaxTaskDescription {
			return invalid("task %q description is longer than %d characters", t.Name, MaxTaskDescription)
		}
	}
	for _, tier := range p.Tiers {
		if len(tier.Strengths) == 0 {
			continue
		}
		if len(p.Tasks) == 0 {
			return invalid("tier %q lists strengths, but the policy names no kinds of work (tasks) for them to refer to", tier.Name)
		}
		listed := make(map[string]bool, len(tier.Models))
		for _, m := range tier.Models {
			listed[m] = true
		}
		for m, strong := range tier.Strengths {
			if !listed[m] {
				return invalid("tier %q lists strengths for %q, which is not one of its models", tier.Name, m)
			}
			seen := make(map[string]bool, len(strong))
			for _, task := range strong {
				if !tasks[task] {
					return invalid("tier %q: %q is not one of the policy's kinds of work", tier.Name, task)
				}
				if seen[task] {
					return invalid("tier %q lists %q twice for %q", tier.Name, task, m)
				}
				seen[task] = true
			}
		}
	}
	return nil
}

// DefaultTiers is the three-tier template the evaluation used: 34/34 prompts routed correctly with the default
// confidence floor. Administrators add the models; the descriptions are what
// the classifier reads, so edit them to the organization's own bar.
func DefaultTiers() []Tier {
	return []Tier{
		{Name: "fast", Description: "A small, fast model is enough: greetings, thanks, short factual lookups, " +
			"one-line commands, typo fixes, format conversion, trivial renames or edits.", Models: []string{}},
		{Name: "balanced", Description: "A capable mid-size model is needed: ordinary coding tasks such as writing " +
			"a function with tests, fixing a clear bug, writing a query, explaining or refactoring a small piece " +
			"of code, a short comparison.", Models: []string{}},
		{Name: "frontier", Description: "The strongest model is needed: deep multi-step reasoning, system or " +
			"architecture design with trade-offs, subtle concurrency or distributed-systems bugs, security " +
			"review, proofs, large migrations or refactors.", Models: []string{}},
	}
}

// DefaultTasks is the taxonomy of the task evaluation,
// with the catch-all TypeSafe recommends so an unusual request is not forced
// into a kind it is not. In the same call as the tier question it named the
// kind correctly on 45 of 46 prompts; the miss chose `other`.
func DefaultTasks() []Task {
	return []Task{
		{Name: "chat", Description: "Conversation or a quick fact: greetings, thanks, a short factual or how-to question with no real work."},
		{Name: "coding", Description: "Writing, editing, explaining or testing ordinary code, scripts, queries, configs or CI files."},
		{Name: "frontend", Description: "User-interface work: web or mobile UI components, HTML/CSS, layout, styling, accessibility, front-end performance."},
		{Name: "debugging", Description: "Finding the cause of a specific failure, error, leak or wrong behaviour and fixing it."},
		{Name: "architecture", Description: "System design, trade-offs between approaches, large migrations or refactoring plans."},
		{Name: "security", Description: "Security review, vulnerabilities, threat analysis, authentication or authorization safety."},
		{Name: "math", Description: "Mathematics, proofs, derivations, formal reasoning or algorithm complexity."},
		{Name: "writing", Description: "Prose for people: translation, proofreading, commit messages, release notes, docs, posts, emails."},
		{Name: "research", Description: "Comparing options, synthesising information or analysing a long document to reach conclusions."},
		{Name: "other", Description: "Anything the other kinds do not describe."},
	}
}
