package usagelimits

import (
	"errors"
	"sort"
	"strings"
)

// A policy's model set is a list of exact catalog public ids
// and a list of prefix patterns written with a trailing '*'
// ("anthropic/claude-opus-*", "openai/*"). A request whose model is outside a
// non-empty set does not match the policy at all: it is neither checked nor
// charged there and falls through to the other policies that apply. Budgets are
// never allow-lists; model access is the access policies' job.
//
// Patterns rather than the catalog's family field: family is empty for most
// catalog rows and inconsistent where set, while the public id's prefix names
// the vendor and the model line reliably, and a pattern covers a model added to
// the catalog after the budget was written.

// MaxModelSetEntries bounds each list so the admission test stays trivial.
const MaxModelSetEntries = 50

// maxModelIDLength mirrors model_catalogs.public_id.
const maxModelIDLength = 128

// UnknownModelsError names the ids and patterns a write referenced that the
// catalog does not hold. Handlers answer it with 422 unknown_model.
type UnknownModelsError struct {
	Models []string `json:"unknown_models"`
}

func (e *UnknownModelsError) Error() string {
	return "unknown_model: " + strings.Join(e.Models, ", ")
}

// IsUnknownModels reports whether err carries an UnknownModelsError.
func IsUnknownModels(err error) (*UnknownModelsError, bool) {
	var target *UnknownModelsError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// HasModelSet reports whether the policy restricts traffic by the schema model
// set. When it does, the legacy free-text Model column is ignored.
func (p Policy) HasModelSet() bool {
	return len(p.ModelIDs) > 0 || len(p.ModelPatterns) > 0
}

// PatternPrefix is the literal prefix a pattern matches.
func PatternPrefix(pattern string) string {
	return strings.TrimSuffix(pattern, "*")
}

// MatchesModel reports whether a request for model is inside the policy's
// model filter. It is the Go twin of the SQL predicate in the repository and
// exists for read-side explanations and tests; admission uses the SQL.
func (p Policy) MatchesModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if !p.HasModelSet() {
		return p.Model == nil || strings.EqualFold(*p.Model, model)
	}
	for _, id := range p.ModelIDs {
		if id == model {
			return true
		}
	}
	for _, pattern := range p.ModelPatterns {
		if strings.HasPrefix(model, PatternPrefix(pattern)) {
			return true
		}
	}
	return false
}

// NormalizeModelSet lower-cases, trims, de-duplicates and sorts both lists so
// equality, coverage and the stored row are independent of how a client typed
// them.
func NormalizeModelSet(policy *Policy) {
	policy.ModelIDs = normalizedList(policy.ModelIDs)
	policy.ModelPatterns = normalizedList(policy.ModelPatterns)
}

func normalizedList(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// validateModelSet checks the shape of both lists. Whether each entry names
// something in the catalog is the repository's check, inside the write
// transaction.
func validateModelSet(policy Policy) error {
	if len(policy.ModelIDs) > MaxModelSetEntries || len(policy.ModelPatterns) > MaxModelSetEntries {
		return NewValidationError("a budget may list at most %d models and %d patterns", MaxModelSetEntries, MaxModelSetEntries)
	}
	for _, id := range policy.ModelIDs {
		if len(id) > maxModelIDLength || !validModelChars(id) {
			return NewValidationError("invalid model id %q", id)
		}
	}
	for _, pattern := range policy.ModelPatterns {
		prefix := PatternPrefix(pattern)
		if !strings.HasSuffix(pattern, "*") || strings.Contains(prefix, "*") {
			return NewValidationError("model pattern %q must end with a single '*', like anthropic/claude-opus-*", pattern)
		}
		// "a*" would match half the catalog by accident; a vendor prefix such
		// as "openai/*" is the broadest intended pattern.
		if len(prefix) < 3 || len(pattern) > maxModelIDLength || !validModelChars(prefix) {
			return NewValidationError("invalid model pattern %q", pattern)
		}
	}
	if policy.HasModelSet() && policy.Model != nil {
		return NewValidationError("use model_ids or model_patterns, not the legacy model field, on the same budget")
	}
	return nil
}

func validModelChars(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '/', r == '.', r == '-', r == '_', r == ':', r == '@', r == '+':
		default:
			return false
		}
	}
	return true
}

// modelFilterCovers reports whether every request the child's model filter
// admits is also admitted by the ancestor's, which is what makes the ancestor's
// limit a bound on the child's.
func modelFilterCovers(ancestor, child Policy) bool {
	if !ancestor.HasModelSet() {
		if ancestor.Model == nil {
			return true
		}
		if !child.HasModelSet() {
			return filterCovers(ancestor.Model, child.Model)
		}
		if len(child.ModelPatterns) > 0 {
			return false
		}
		for _, id := range child.ModelIDs {
			if !strings.EqualFold(id, *ancestor.Model) {
				return false
			}
		}
		return true
	}
	childIDs := child.ModelIDs
	if !child.HasModelSet() {
		if child.Model == nil {
			// The child sees every model; a set-filtered ancestor sees some.
			return false
		}
		childIDs = []string{strings.ToLower(*child.Model)}
	}
	for _, id := range childIDs {
		if !ancestor.MatchesModel(id) {
			return false
		}
	}
	for _, pattern := range child.ModelPatterns {
		covered := false
		for _, candidate := range ancestor.ModelPatterns {
			if strings.HasPrefix(PatternPrefix(pattern), PatternPrefix(candidate)) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func modelSetKey(p Policy) string {
	if !p.HasModelSet() {
		if p.Model == nil {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(*p.Model))
	}
	return "ids:" + strings.Join(p.ModelIDs, ",") + "|patterns:" + strings.Join(p.ModelPatterns, ",")
}
