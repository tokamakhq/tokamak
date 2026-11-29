package usagelimits

import (
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// Hierarchy semantics: runtime enforcement is min-wins across every matching
// scope (platform, organization, team, user, agent) and is unchanged by this file.
// These pure functions add write-time semantics on top:
//   - a child policy's limits may not exceed a comparable ancestor's limits
//     (ValidateAgainstAncestors -> ClampError, HTTP 422 at the handler);
//   - tightening a parent below existing descendants warns but never blocks
//     or rewrites the descendants (ValidateDescendants -> WriteWarnings);
//   - ResolveEffective merges all policies that apply to a scope into the
//     binding limit per dimension with its source scope.

type LimitDimension string

const (
	DimensionUSD         LimitDimension = "usd"
	DimensionRequests    LimitDimension = "requests"
	DimensionTotalTokens LimitDimension = "total_tokens"
)

var allDimensions = []LimitDimension{DimensionUSD, DimensionRequests, DimensionTotalTokens}

type ClampViolation struct {
	// PolicyID is the offending descendant policy when the violation comes
	// from ValidateDescendants; zero for a prospective (not yet saved) child.
	PolicyID               int64           `json:"policy_id,omitempty"`
	Dimension              LimitDimension  `json:"dimension"`
	RequestedLimit         decimal.Decimal `json:"requested_limit"`
	RequestedWindowKind    WindowKind      `json:"requested_window_kind"`
	ParentWindowKind       WindowKind      `json:"parent_window_kind"`
	RequestedWindowSeconds int             `json:"requested_window_seconds"`
	ParentPolicyID         int64           `json:"parent_policy_id"`
	ParentScopeKind        ScopeKind       `json:"parent_scope_kind"`
	ParentLimit            decimal.Decimal `json:"parent_limit"`
	ParentWindowSeconds    int             `json:"parent_window_seconds"`
	// WindowsDiffer marks comparisons made on rate (limit/window) rather
	// than on the raw limit because the two windows have different lengths.
	WindowsDiffer bool `json:"windows_differ,omitempty"`
}

type ClampError struct {
	Violations []ClampViolation
}

func (e *ClampError) Error() string {
	if e == nil || len(e.Violations) == 0 {
		return "usage limit exceeds parent policy"
	}
	v := e.Violations[0]
	return fmt.Sprintf("%s limit %s exceeds %s policy %d limit %s",
		v.Dimension, v.RequestedLimit.String(), v.ParentScopeKind, v.ParentPolicyID, v.ParentLimit.String())
}

type WriteWarnings struct {
	ChildrenExceeding []ClampViolation `json:"children_exceeding,omitempty"`
}

type PolicyWriteResult struct {
	Policy   *Policy        `json:"policy"`
	Warnings *WriteWarnings `json:"warnings,omitempty"`
}

type EffectiveDimension struct {
	Dimension        LimitDimension  `json:"dimension"`
	Limit            decimal.Decimal `json:"limit"`
	WindowKind       WindowKind      `json:"window_kind"`
	WindowSeconds    int             `json:"window_seconds"`
	SourcePolicyID   int64           `json:"source_policy_id"`
	SourceScopeKind  ScopeKind       `json:"source_scope_kind"`
	SourceAllocation Allocation      `json:"source_allocation"`
	EnforcementMode  EnforcementMode `json:"enforcement_mode"`
}

type EffectiveLimitGroup struct {
	Provider      *string  `json:"provider,omitempty"`
	Model         *string  `json:"model,omitempty"`
	ModelIDs      []string `json:"model_ids,omitempty"`
	ModelPatterns []string `json:"model_patterns,omitempty"`
	Source        *string  `json:"source,omitempty"`
	// TagMatch: an agent budget's required request tags; the group covers
	// only requests carrying them.
	TagMatch   []string             `json:"tag_match,omitempty"`
	Dimensions []EffectiveDimension `json:"dimensions"`
}

type EffectiveLimitsResult struct {
	ScopeKind ScopeKind             `json:"scope_kind"`
	ScopeID   *uint                 `json:"scope_id,omitempty"`
	Groups    []EffectiveLimitGroup `json:"groups"`
}

// AncestorChain lists the scope kinds whose policies clamp a policy of the
// given kind, nearest first.
func AncestorChain(kind ScopeKind) []ScopeKind {
	switch kind {
	case ScopeAgent:
		// An agent's broader budgets (fewer required tags) clamp its narrower
		// ones before the organization's do.
		return []ScopeKind{ScopeAgent, ScopeOrganization, ScopePlatform}
	case ScopeUser, ScopeTeam:
		return []ScopeKind{ScopeOrganization, ScopePlatform}
	case ScopeOrganization:
		return []ScopeKind{ScopePlatform}
	default:
		return nil
	}
}

// IsComparableAncestor reports whether candidate's limits bound child:
// candidate sits at an ancestor scope, its traffic filters cover at least
// the child's traffic, and its allocation caps the child's subjects.
func IsComparableAncestor(child, candidate Policy) bool {
	// A month has no fixed number of seconds. Different period kinds — and the
	// same calendar kind in two zones, two rolling lengths or two date ranges —
	// remain independent runtime constraints, not a fabricated average-rate
	// comparison.
	if !samePeriod(child, candidate) {
		return false
	}
	if !candidate.Enabled {
		return false
	}
	chain := AncestorChain(child.ScopeKind)
	at := -1
	for i, kind := range chain {
		if candidate.ScopeKind == kind {
			at = i
			break
		}
	}
	if at < 0 {
		return false
	}
	if candidate.ScopeKind == ScopeAgent && !agentBudgetCovers(candidate, child) {
		return false
	}
	if !filterCovers(candidate.Provider, child.Provider) ||
		!modelFilterCovers(candidate, child) ||
		!filterCovers(candidate.Source, child.Source) {
		return false
	}
	return allocationClamps(candidate, child)
}

// filterCovers reports whether an ancestor filter applies to all traffic the
// child filter applies to: a nil ancestor filter matches everything; a set
// ancestor filter only covers a child pinned to the same value. A child with
// a nil filter sees traffic a value-filtered ancestor never constrains, so
// that pair is not comparable.
func filterCovers(ancestor, child *string) bool {
	if ancestor == nil {
		return true
	}
	return child != nil && strings.EqualFold(*ancestor, *child)
}

// allocationClamps: a shared ancestor pool is a hard cap for every subject
// beneath it, so it clamps any child. A per-user ancestor only caps per-user
// budgets — a shared child pool may legitimately exceed one user's share.
func allocationClamps(ancestor, child Policy) bool {
	if ancestor.Allocation == AllocationShared {
		return true
	}
	// An agent is one principal: an organization's per-user allowance caps
	// all of its traffic, so it caps every one of its budgets.
	if child.ScopeKind == ScopeAgent && ancestor.ScopeKind != ScopeAgent {
		return true
	}
	return child.ScopeKind == ScopeUser || child.Allocation == AllocationPerUser ||
		(ancestor.Allocation == AllocationPerTag && child.Allocation == AllocationPerTag)
}

// agentBudgetCovers reports whether one of an agent's budgets bounds another
// of the same agent: it must see all of the child's traffic (its required
// tags are a subset of the child's) and be broader — fewer tags, or the same
// tags as a per-tag child it pools. A per-tag ancestor only bounds a per-tag
// child keyed on the same tag. Equal shared budgets are siblings.
func agentBudgetCovers(ancestor, child Policy) bool {
	if child.ScopeKind != ScopeAgent || ancestor.ScopeID == nil || child.ScopeID == nil || *ancestor.ScopeID != *child.ScopeID {
		return false
	}
	if ancestor.ID != 0 && ancestor.ID == child.ID {
		return false
	}
	if !tagSubset(ancestor.TagMatch, child.TagMatch) {
		return false
	}
	broader := len(ancestor.TagMatch) < len(child.TagMatch)
	switch ancestor.Allocation {
	case AllocationShared:
		return broader || child.Allocation == AllocationPerTag
	case AllocationPerTag:
		return broader && child.Allocation == AllocationPerTag && ancestor.TagKey != nil && child.TagKey != nil && *ancestor.TagKey == *child.TagKey
	default:
		return false
	}
}

// ValidateAgainstAncestors returns one violation per (dimension, ancestor)
// pair where the child's limit exceeds a comparable ancestor's. Candidates
// may include non-ancestor or non-comparable policies; they are skipped.
// Disabled children are the caller's concern (a disabled policy may stage
// any value; validation re-runs when it is enabled).
func ValidateAgainstAncestors(child Policy, candidates []Policy) []ClampViolation {
	var violations []ClampViolation
	for _, dimension := range allDimensions {
		childLimit := dimensionLimit(child, dimension)
		if childLimit == nil {
			continue
		}
		for _, candidate := range orderNearestFirst(child, candidates) {
			if candidate.ID != 0 && candidate.ID == child.ID {
				continue
			}
			if !IsComparableAncestor(child, candidate) {
				continue
			}
			parentLimit := dimensionLimit(candidate, dimension)
			if parentLimit == nil {
				continue
			}
			windowsDiffer := NormalizedWindowKind(child.WindowKind) == WindowFixed && candidate.WindowSeconds != child.WindowSeconds
			exceeds := false
			if windowsDiffer {
				exceeds = rate(*childLimit, child.WindowSeconds).GreaterThan(rate(*parentLimit, candidate.WindowSeconds))
			} else {
				exceeds = childLimit.GreaterThan(*parentLimit)
			}
			if !exceeds {
				continue
			}
			violations = append(violations, ClampViolation{
				Dimension:              dimension,
				RequestedLimit:         *childLimit,
				RequestedWindowSeconds: child.WindowSeconds,
				RequestedWindowKind:    NormalizedWindowKind(child.WindowKind),
				ParentWindowKind:       NormalizedWindowKind(candidate.WindowKind),
				ParentPolicyID:         candidate.ID,
				ParentScopeKind:        candidate.ScopeKind,
				ParentLimit:            *parentLimit,
				ParentWindowSeconds:    candidate.WindowSeconds,
				WindowsDiffer:          windowsDiffer,
			})
		}
	}
	return violations
}

// ValidateDescendants reports which existing descendants now exceed parent.
// Used to warn (never block, never rewrite) when a parent tightens: runtime
// min-wins already makes the tightened parent the binding constraint, and
// auto-clamping would destroy the descendants' recorded intent.
func ValidateDescendants(parent Policy, descendants []Policy) []ClampViolation {
	var violations []ClampViolation
	for _, descendant := range descendants {
		if !descendant.Enabled {
			continue
		}
		for _, violation := range ValidateAgainstAncestors(descendant, []Policy{parent}) {
			violation.PolicyID = descendant.ID
			violations = append(violations, violation)
		}
	}
	return violations
}

// ResolveEffective merges enabled policies into, per distinct traffic filter
// group, the binding (minimum-rate) limit per dimension and where it comes
// from. Ties go to the most specific scope.
func ResolveEffective(policies []Policy) []EffectiveLimitGroup {
	enabled := make([]Policy, 0, len(policies))
	for _, p := range policies {
		if p.Enabled {
			enabled = append(enabled, p)
		}
	}

	groups := make([]EffectiveLimitGroup, 0)
	seen := make(map[string]bool)
	for _, p := range enabled {
		key := filterKey(p) + "\x00" + periodKey(p) + "\x00" + string(p.EnforcementMode) + "\x00" + string(p.Allocation)
		if seen[key] {
			continue
		}
		seen[key] = true

		applicable := make([]Policy, 0, len(enabled))
		for _, q := range enabled {
			if q.EnforcementMode == p.EnforcementMode && q.Allocation == p.Allocation && samePeriod(q, p) && filterCovers(q.Provider, p.Provider) &&
				modelFilterCovers(q, p) &&
				filterCovers(q.Source, p.Source) &&
				tagSubset(q.TagMatch, p.TagMatch) {
				applicable = append(applicable, q)
			}
		}

		group := EffectiveLimitGroup{Provider: p.Provider, Model: p.Model, ModelIDs: p.ModelIDs, ModelPatterns: p.ModelPatterns, Source: p.Source, TagMatch: p.TagMatch}
		for _, dimension := range allDimensions {
			var best *EffectiveDimension
			var bestRate decimal.Decimal
			for _, q := range applicable {
				limit := dimensionLimit(q, dimension)
				if limit == nil {
					continue
				}
				qRate := rate(*limit, q.WindowSeconds)
				// Only fixed windows have a length to divide by; every other
				// kind is compared against the same kind and period only.
				if NormalizedWindowKind(q.WindowKind) != WindowFixed {
					qRate = *limit
				}
				better := best == nil || qRate.LessThan(bestRate) ||
					(qRate.Equal(bestRate) && scopeSpecificity(q.ScopeKind) > scopeSpecificity(best.SourceScopeKind))
				if !better {
					continue
				}
				bestRate = qRate
				best = &EffectiveDimension{
					Dimension:        dimension,
					Limit:            *limit,
					WindowKind:       NormalizedWindowKind(q.WindowKind),
					WindowSeconds:    q.WindowSeconds,
					SourcePolicyID:   q.ID,
					SourceScopeKind:  q.ScopeKind,
					SourceAllocation: q.Allocation,
					EnforcementMode:  q.EnforcementMode,
				}
			}
			if best != nil {
				group.Dimensions = append(group.Dimensions, *best)
			}
		}
		if len(group.Dimensions) > 0 {
			groups = append(groups, group)
		}
	}
	return groups
}

// ApplyPatch merges a sparse patch into policy. Double pointers distinguish
// "leave unchanged" (outer nil) from "clear" (inner nil).
func ApplyPatch(policy *Policy, patch PolicyPatch) {
	if policy == nil {
		return
	}
	if patch.ScopeKind != nil {
		policy.ScopeKind = *patch.ScopeKind
	}
	if patch.ScopeID != nil {
		policy.ScopeID = clonePtr(*patch.ScopeID)
	}
	if patch.Allocation != nil {
		policy.Allocation = *patch.Allocation
	}
	if patch.WindowKind != nil {
		policy.WindowKind = *patch.WindowKind
	}
	if patch.WindowSeconds != nil {
		policy.WindowSeconds = *patch.WindowSeconds
	}
	if patch.RollingDays != nil {
		policy.RollingDays = clonePtr(*patch.RollingDays)
	}
	if patch.StartsAt != nil {
		policy.StartsAt = clonePtr(*patch.StartsAt)
	}
	if patch.EndsAt != nil {
		policy.EndsAt = clonePtr(*patch.EndsAt)
	}
	if patch.TimeZone != nil {
		policy.TimeZone = strings.TrimSpace(*patch.TimeZone)
	}
	if patch.ModelIDs != nil {
		policy.ModelIDs = normalizedList(*patch.ModelIDs)
	}
	if patch.ModelPatterns != nil {
		policy.ModelPatterns = normalizedList(*patch.ModelPatterns)
	}
	if patch.Name != nil {
		policy.Name = NormalizeStringPtr(*patch.Name)
	}
	if patch.LimitUSD != nil {
		policy.LimitUSD = clonePtr(*patch.LimitUSD)
	}
	if patch.LimitRequests != nil {
		policy.LimitRequests = clonePtr(*patch.LimitRequests)
	}
	if patch.LimitTotalTokens != nil {
		policy.LimitTotalTokens = clonePtr(*patch.LimitTotalTokens)
	}
	if patch.Provider != nil {
		policy.Provider = NormalizeStringPtr(*patch.Provider)
	}
	if patch.Model != nil {
		policy.Model = NormalizeStringPtr(*patch.Model)
	}
	if patch.Source != nil {
		policy.Source = NormalizeStringPtr(*patch.Source)
	}
	if patch.ExcludeOrgKey != nil {
		policy.ExcludeOrgKey = *patch.ExcludeOrgKey
	}
	if patch.Enabled != nil {
		policy.Enabled = *patch.Enabled
	}
	if patch.EnforcementMode != nil {
		policy.EnforcementMode = *patch.EnforcementMode
	}
	if patch.AlertThresholds != nil {
		policy.AlertThresholds = NormalizeAlertThresholds(*patch.AlertThresholds)
	}
	if patch.Description != nil {
		policy.Description = NormalizeStringPtr(*patch.Description)
	}
	if patch.TagMatch != nil {
		policy.TagMatch = NormalizeTagMatch(*patch.TagMatch)
	}
	if patch.TagKey != nil {
		policy.TagKey = NormalizeTagKey(*patch.TagKey)
	}
}

func dimensionLimit(p Policy, dimension LimitDimension) *decimal.Decimal {
	switch dimension {
	case DimensionUSD:
		return clonePtr(p.LimitUSD)
	case DimensionRequests:
		if p.LimitRequests != nil {
			v := decimal.NewFromInt(*p.LimitRequests)
			return &v
		}
	case DimensionTotalTokens:
		if p.LimitTotalTokens != nil {
			v := decimal.NewFromInt(*p.LimitTotalTokens)
			return &v
		}
	}
	return nil
}

func rate(limit decimal.Decimal, windowSeconds int) decimal.Decimal {
	if windowSeconds <= 0 {
		windowSeconds = DefaultWindowSeconds
	}
	return limit.Div(decimal.NewFromInt(int64(windowSeconds)))
}

func orderNearestFirst(child Policy, candidates []Policy) []Policy {
	chain := AncestorChain(child.ScopeKind)
	ordered := make([]Policy, 0, len(candidates))
	for _, kind := range chain {
		for _, candidate := range candidates {
			if candidate.ScopeKind == kind {
				ordered = append(ordered, candidate)
			}
		}
	}
	return ordered
}

func scopeSpecificity(kind ScopeKind) int {
	switch kind {
	case ScopeAgent:
		return 4
	case ScopeUser:
		return 3
	case ScopeTeam:
		return 2
	case ScopeOrganization:
		return 1
	default:
		return 0
	}
}

func filterKey(p Policy) string {
	part := func(v *string) string {
		if v == nil {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(*v))
	}
	return part(p.Provider) + "\x00" + modelSetKey(p) + "\x00" + part(p.Source) + "\x00" + strings.Join(p.TagMatch, ",")
}

// periodKey groups policies that count usage over the same stretch of time.
func periodKey(p Policy) string {
	kind := NormalizedWindowKind(p.WindowKind)
	key := string(kind)
	if IsZoned(kind) {
		key += "@" + p.Location().String()
	}
	switch kind {
	case WindowRolling:
		if p.RollingDays != nil {
			key += fmt.Sprintf("/%dd", *p.RollingDays)
		}
	case WindowDateRange:
		if p.StartsAt != nil && p.EndsAt != nil {
			key += "/" + p.StartsAt.UTC().Format("20060102T150405") + "-" + p.EndsAt.UTC().Format("20060102T150405")
		}
	default:
		// values not listed above need no handling here
	}
	return key
}

func clonePtr[T any](in *T) *T {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}
