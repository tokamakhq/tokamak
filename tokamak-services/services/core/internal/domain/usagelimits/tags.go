package usagelimits

import (
	"regexp"
	"sort"
	"strings"
)

// Agent budgets by tag.
//
// Request tags (X-Tokamak-Tag) are caller-declared labels. They become a quota
// input in exactly one place: a budget on one of the organization's agents.
// An agent's key lives on its owner's server, which knows its own end users
// ("user:u_123", "tier:guest"); a budget there can give each of them an
// allowance. Every other budget the request matches — the agent's shared caps,
// the organization's, the platform's — still applies, so a wrong or forged tag
// only moves spend inside what the agent may already spend. It never raises it.
//
// Three rules keep that true:
//   - Tags are read only for a request on an agent key (Subject.Agent, from
//     the signed service-account claim) and only by that agent's budgets.
//   - A per_tag budget that applies requires exactly one well-formed value of
//     its key. None, two, or a malformed one is refused (400), never admitted
//     unbounded: a request that dodged its per-user allowance by dropping or
//     mangling its tag would otherwise fall through to the shared pools.
//   - Only the request's own tags count; data capture default tags never
//     reach admission.

const (
	// TagSubjectPrefix starts a per_tag window's subject key: "tag:user:u_123".
	TagSubjectPrefix = "tag:"
	// MaxTagMatch bounds the tags one budget may require.
	MaxTagMatch = 8

	TagRefusalMissing   = "missing"
	TagRefusalAmbiguous = "ambiguous"
	TagRefusalMalformed = "malformed"
)

// tagShape is usagemeta's request-tag shape; tagKeyShape is the part before
// the first ':' of such a tag.
var (
	tagShape    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/@-]{0,63}$`)
	tagKeyShape = regexp.MustCompile(`^[a-z0-9][a-z0-9._/@-]{0,31}$`)
)

// TagRefusal says why an applicable per_tag budget could not place a request.
type TagRefusal struct {
	PolicyID   int64   `json:"policy_id"`
	PolicyName *string `json:"policy_name,omitempty"`
	TagKey     string  `json:"tag_key"`
	Reason     string  `json:"reason"`
}

func (r *TagRefusal) Message() string {
	switch r.Reason {
	case TagRefusalAmbiguous:
		return "this agent's budget allows one allowance per " + r.TagKey + ": tag, and the request carries more than one; send exactly one X-Tokamak-Tag " + r.TagKey + ":<value>"
	case TagRefusalMalformed:
		return "this agent's budget allows one allowance per " + r.TagKey + ": tag, and the request's " + r.TagKey + ": tag is malformed; tags must match ^[a-z0-9][a-z0-9._:/@-]{0,63}$"
	default:
		return "this agent's budget allows one allowance per " + r.TagKey + ": tag, and the request carries none; send X-Tokamak-Tag " + r.TagKey + ":<value>"
	}
}

// TagValue returns the one "<key>:<value>" tag the subject carries for a
// per_tag policy, or the refusal reason when there is not exactly one.
func TagValue(policy Policy, subject Subject) (string, string) {
	if policy.TagKey == nil {
		return "", TagRefusalMissing
	}
	key := *policy.TagKey
	for _, malformed := range subject.MalformedTagKeys {
		if malformed == key {
			return "", TagRefusalMalformed
		}
	}
	prefix := key + ":"
	found, count := "", 0
	for _, tag := range subject.Tags {
		if strings.HasPrefix(tag, prefix) && len(tag) > len(prefix) {
			found = tag
			count++
		}
	}
	switch count {
	case 0:
		return "", TagRefusalMissing
	case 1:
		return found, ""
	default:
		return "", TagRefusalAmbiguous
	}
}

// CheckTagValues returns the first per_tag policy among the matched ones that
// cannot place the subject, or nil.
func CheckTagValues(policies []Policy, subject Subject) *TagRefusal {
	for _, policy := range policies {
		if policy.Allocation != AllocationPerTag {
			continue
		}
		if _, reason := TagValue(policy, subject); reason != "" {
			key := ""
			if policy.TagKey != nil {
				key = *policy.TagKey
			}
			return &TagRefusal{PolicyID: policy.ID, PolicyName: policy.Name, TagKey: key, Reason: reason}
		}
	}
	return nil
}

// ParseRequestTags reads raw X-Tokamak-Tag values for an agent budget. Unlike
// the label path it keeps every well-formed tag (no 16-tag cap: a budget key
// must not be dropped for sorting late) and reports the key of every value it
// could not accept, so a mangled "user:" tag refuses instead of vanishing.
func ParseRequestTags(values []string) (tags []string, malformedKeys []string) {
	seenTag, seenKey := map[string]bool{}, map[string]bool{}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			v := strings.ToLower(strings.TrimSpace(part))
			if v == "" {
				continue
			}
			if tagShape.MatchString(v) {
				if !seenTag[v] {
					seenTag[v] = true
					tags = append(tags, v)
				}
				continue
			}
			if i := strings.IndexByte(v, ':'); i > 0 {
				if key := v[:i]; !seenKey[key] {
					seenKey[key] = true
					malformedKeys = append(malformedKeys, key)
				}
			}
		}
	}
	sort.Strings(tags)
	sort.Strings(malformedKeys)
	return tags, malformedKeys
}

// NormalizeTagMatch lower-cases, trims, de-duplicates and sorts a budget's
// required tags; validation rejects what is left malformed.
func NormalizeTagMatch(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, tag := range tags {
		v := strings.ToLower(strings.TrimSpace(tag))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// NormalizeTagKey trims and lower-cases a budget's tag key, accepting a
// trailing ':' ("user:" means the key "user").
func NormalizeTagKey(key *string) *string {
	if key == nil {
		return nil
	}
	v := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(*key)), ":")
	if v == "" {
		return nil
	}
	return &v
}

// validateTagFields keeps tags a label everywhere except an agent budget.
func validateTagFields(policy Policy) error {
	if policy.ScopeKind != ScopeAgent {
		if len(policy.TagMatch) > 0 || policy.TagKey != nil {
			return NewValidationError("tag_match and tag_key are only valid on agent budgets")
		}
		if policy.Allocation == AllocationPerTag {
			return NewValidationError("per_tag allocation is only valid on agent budgets")
		}
		return nil
	}
	if policy.Allocation != AllocationShared && policy.Allocation != AllocationPerTag {
		return NewValidationError("agent budgets use shared or per_tag allocation")
	}
	if (policy.Allocation == AllocationPerTag) != (policy.TagKey != nil) {
		return NewValidationError("per_tag allocation requires tag_key, and tag_key requires per_tag allocation")
	}
	if policy.TagKey != nil && !tagKeyShape.MatchString(*policy.TagKey) {
		return NewValidationError("tag_key must match ^[a-z0-9][a-z0-9._/@-]{0,31}$ (the part of a tag before ':')")
	}
	if len(policy.TagMatch) > MaxTagMatch {
		return NewValidationError("tag_match accepts at most %d tags", MaxTagMatch)
	}
	for _, tag := range policy.TagMatch {
		if !tagShape.MatchString(tag) {
			return NewValidationError("tag_match: every tag must match ^[a-z0-9][a-z0-9._:/@-]{0,63}$")
		}
		if policy.TagKey != nil && strings.HasPrefix(tag, *policy.TagKey+":") {
			return NewValidationError("tag_match may not name a value of tag_key %q; the per-tag allowance already separates them", *policy.TagKey)
		}
	}
	return nil
}

// tagSubset reports whether every tag in sub is in super.
func tagSubset(sub, super []string) bool {
	set := make(map[string]bool, len(super))
	for _, tag := range super {
		set[tag] = true
	}
	for _, tag := range sub {
		if !set[tag] {
			return false
		}
	}
	return true
}
