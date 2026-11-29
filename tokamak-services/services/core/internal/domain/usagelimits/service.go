package usagelimits

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

func (s *Service) ListPolicies(ctx context.Context) ([]Policy, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.ListPolicies(ctx)
}

// CreatePolicy / UpdatePolicy delegate hierarchy clamping to the repository,
// which validates the exact snapshot it persists inside one transaction
// (UpdatePolicy locks the row, so concurrent patches serialize). The service
// adds the warn-only children check after the write.
func (s *Service) CreatePolicy(ctx context.Context, policy *Policy) (*PolicyWriteResult, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	normalizePolicy(policy)
	created, err := s.repo.CreatePolicy(ctx, policy)
	if err != nil {
		return nil, err
	}
	return &PolicyWriteResult{Policy: created, Warnings: s.childrenWarnings(ctx, *created)}, nil
}

func (s *Service) UpdatePolicy(ctx context.Context, id int64, patch PolicyUpdate) (*PolicyWriteResult, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	updated, err := s.repo.UpdatePolicy(ctx, id, patch.toRepositoryPatch())
	if err != nil {
		return nil, err
	}
	return &PolicyWriteResult{Policy: updated, Warnings: s.childrenWarnings(ctx, *updated)}, nil
}

// maxChildrenWarnings caps the advisory children_exceeding list in write
// responses; the descendant scan itself is bounded in the repository.
const maxChildrenWarnings = 100

// childrenWarnings lists existing descendants the written policy now caps.
// Warn-only by design: runtime min-wins already enforces the parent, so a
// descendant that slipped past clamping (created while this ancestor was
// disabled, or before the ancestor tightened) is never an enforcement hole —
// it is just dead headroom this warning makes visible.
func (s *Service) childrenWarnings(ctx context.Context, policy Policy) *WriteWarnings {
	if !policy.Enabled {
		return nil
	}
	if policy.ScopeKind != ScopePlatform && policy.ScopeKind != ScopeOrganization && policy.ScopeKind != ScopeAgent {
		return nil
	}
	descendants, err := s.repo.DescendantPolicies(ctx, policy)
	if err != nil || len(descendants) == 0 {
		return nil
	}
	violations := ValidateDescendants(policy, descendants)
	if len(violations) == 0 {
		return nil
	}
	if len(violations) > maxChildrenWarnings {
		violations = violations[:maxChildrenWarnings]
	}
	return &WriteWarnings{ChildrenExceeding: violations}
}

func (s *Service) EffectiveLimitsForScope(ctx context.Context, kind ScopeKind, scopeID *uint, organizationID ...uint) (*EffectiveLimitsResult, error) {
	return s.effectiveLimits(ctx, kind, scopeID, 0, organizationID...)
}

// PreviewEffectiveLimits omits the policy being edited from the read-only
// explanation. It never changes write-time clamping or request admission.
func (s *Service) PreviewEffectiveLimits(ctx context.Context, kind ScopeKind, scopeID *uint, organizationID uint, excludePolicyID int64) (*EffectiveLimitsResult, error) {
	return s.effectiveLimits(ctx, kind, scopeID, excludePolicyID, organizationID)
}

func (s *Service) effectiveLimits(ctx context.Context, kind ScopeKind, scopeID *uint, excludePolicyID int64, organizationID ...uint) (*EffectiveLimitsResult, error) {
	if s == nil || s.repo == nil {
		return &EffectiveLimitsResult{ScopeKind: kind, ScopeID: scopeID, Groups: []EffectiveLimitGroup{}}, nil
	}
	policies, err := s.repo.PoliciesForHierarchy(ctx, kind, scopeID, true, organizationID...)
	if err != nil {
		return nil, err
	}
	if excludePolicyID > 0 {
		retained := make([]Policy, 0, len(policies))
		for _, policy := range policies {
			if policy.ID != excludePolicyID {
				retained = append(retained, policy)
			}
		}
		policies = retained
	}
	groups := ResolveEffective(policies)
	if groups == nil {
		groups = []EffectiveLimitGroup{}
	}
	return &EffectiveLimitsResult{ScopeKind: kind, ScopeID: scopeID, Groups: groups}, nil
}

func (s *Service) ListPoliciesForOrg(ctx context.Context, orgID uint) ([]Policy, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.ListPoliciesForOrg(ctx, orgID)
}

func (s *Service) GetPolicy(ctx context.Context, id int64) (*Policy, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.GetPolicy(ctx, id)
}

func (s *Service) TeamInOrg(ctx context.Context, teamID, orgID uint) (bool, error) {
	if s == nil || s.repo == nil {
		return false, nil
	}
	return s.repo.TeamInOrg(ctx, teamID, orgID)
}

func (s *Service) UserInOrg(ctx context.Context, userID, orgID uint) (bool, error) {
	if s == nil || s.repo == nil {
		return false, nil
	}
	return s.repo.UserInOrg(ctx, userID, orgID)
}

func (s *Service) DeletePolicy(ctx context.Context, id int64) error {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.DeletePolicy(ctx, id)
}

func (s *Service) GetWindow(ctx context.Context, id int64) (*Window, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.GetWindow(ctx, id)
}

func (s *Service) ResetWindow(ctx context.Context, id int64) (*Window, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.ResetWindow(ctx, id, time.Now(), nil)
}

func (s *Service) ResolveSubject(ctx context.Context, userID uint, explicitOrgID, explicitTeamID *uint) Subject {
	subject := Subject{UserID: userID, OrganizationID: explicitOrgID, TeamID: explicitTeamID}
	if s == nil || s.repo == nil {
		return subject
	}
	if subject.OrganizationID == nil {
		if orgID, err := s.repo.ResolveSingleOrganizationForUser(ctx, userID); err == nil && orgID != nil {
			subject.OrganizationID = orgID
		}
	}
	return subject
}

func (s *Service) CheckAndReserve(ctx context.Context, req CheckRequest) (*CheckResult, error) {
	if s == nil || s.repo == nil {
		return &CheckResult{Allowed: true}, nil
	}
	req.Amount = req.Amount.Normalize()
	req.Match = normalizeMatch(req.Match)
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	return s.repo.CheckAndReserve(ctx, req)
}

func (s *Service) FinalizeReservationGroup(ctx context.Context, groupID string, actual Amount) error {
	if s == nil || s.repo == nil || strings.TrimSpace(groupID) == "" {
		return nil
	}
	return s.repo.FinalizeReservationGroup(ctx, strings.TrimSpace(groupID), actual.Normalize())
}

func (s *Service) CancelReservationGroup(ctx context.Context, groupID string) error {
	if s == nil || s.repo == nil || strings.TrimSpace(groupID) == "" {
		return nil
	}
	return s.repo.CancelReservationGroup(ctx, strings.TrimSpace(groupID))
}

func (s *Service) CurrentStatus(ctx context.Context, req CheckRequest) (*CheckResult, error) {
	if s == nil || s.repo == nil {
		return &CheckResult{Allowed: true}, nil
	}
	req.Amount = req.Amount.Normalize()
	req.Match = normalizeMatch(req.Match)
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	return s.repo.CurrentStatus(ctx, req)
}

type PolicyUpdate struct {
	ScopeKind        *ScopeKind
	ScopeID          **uint
	Allocation       *Allocation
	WindowKind       *WindowKind
	WindowSeconds    *int
	RollingDays      **int
	StartsAt         **time.Time
	EndsAt           **time.Time
	TimeZone         *string
	ModelIDs         *[]string
	ModelPatterns    *[]string
	Name             **string
	LimitUSD         **decimal.Decimal
	LimitRequests    **int64
	LimitTotalTokens **int64
	Provider         **string
	Model            **string
	Source           **string
	ExcludeOrgKey    *bool
	Enabled          *bool
	EnforcementMode  *EnforcementMode
	AlertThresholds  *[]int64
	Description      **string
	TagMatch         *[]string
	TagKey           **string
}

func (p PolicyUpdate) toRepositoryPatch() PolicyPatch {
	return PolicyPatch(p)
}

func normalizePolicy(policy *Policy) {
	if policy == nil {
		return
	}
	policy.WindowKind = NormalizedWindowKind(policy.WindowKind)
	if policy.WindowSeconds <= 0 {
		policy.WindowSeconds = DefaultWindowSeconds
	}
	if policy.Allocation == "" {
		policy.Allocation = AllocationShared
	}
	if policy.EnforcementMode == "" {
		policy.EnforcementMode = EnforcementObserve
	}
	policy.Provider = NormalizeStringPtr(policy.Provider)
	policy.Model = NormalizeStringPtr(policy.Model)
	policy.Source = NormalizeStringPtr(policy.Source)
	policy.Description = NormalizeStringPtr(policy.Description)
	policy.Name = NormalizeStringPtr(policy.Name)
	policy.TimeZone = strings.TrimSpace(policy.TimeZone)
	if policy.TimeZone == "" {
		policy.TimeZone = DefaultTimeZone
	}
	NormalizeModelSet(policy)
	policy.TagMatch = NormalizeTagMatch(policy.TagMatch)
	policy.TagKey = NormalizeTagKey(policy.TagKey)
	if policy.AlertThresholds != nil {
		policy.AlertThresholds = NormalizeAlertThresholds(policy.AlertThresholds)
	}
}

func normalizeMatch(match Match) Match {
	match.Provider = strings.TrimSpace(match.Provider)
	match.Model = strings.TrimSpace(match.Model)
	match.Source = strings.TrimSpace(match.Source)
	return match
}

func EstimateJSONTokens(v any) int64 {
	if s, ok := v.(string); ok {
		return EstimateJSONStringTokens(s)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return EstimateTextTokens(string(raw))
}

// EstimateJSONStringTokens is EstimateJSONTokens(string(s)) without building
// the encoded string: it counts the characters json.Marshal would produce for
// s (the quotes, its escapes and its U+FFFD replacements) and rounds them
// exactly as EstimateTextTokens does. A request body is estimated in one pass
// with no copy of it.
func EstimateJSONStringTokens[T string | []byte](s T) int64 {
	// The encoded form starts and ends with a quote, so it is never empty and
	// strings.TrimSpace leaves it whole.
	chars := jsonStringChars(s)
	tokens := int64(chars / 4)
	if chars%4 != 0 {
		tokens++
	}
	return max(tokens, 1)
}

// jsonEscapedWidth is how many characters json.Marshal (HTML escaping on)
// writes for each ASCII byte: 1 when copied, 2 for \", \\, \b, \f, \n, \r,
// \t, and 6 for a \u00XX escape (other control bytes and <, >, &).
var jsonEscapedWidth = func() (w [utf8.RuneSelf]int8) {
	for b := range utf8.RuneSelf {
		switch {
		case b == '"' || b == '\\' || b == '\b' || b == '\f' || b == '\n' || b == '\r' || b == '\t':
			w[b] = 2
		case b < 0x20 || b == '<' || b == '>' || b == '&':
			w[b] = 6
		default:
			w[b] = 1
		}
	}
	return w
}()

// jsonStringChars counts the runes of json.Marshal(string(s)). It walks s the
// way encoding/json's appendString does: an invalid byte becomes the
// six-character \ufffd, U+2028 and U+2029 become six-character escapes, and
// every other multi-byte rune is copied, counting once.
func jsonStringChars[T string | []byte](s T) int {
	n := 2 // the enclosing quotes
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			n += int(jsonEscapedWidth[b])
			i++
			continue
		}
		end := min(len(s), i+utf8.UTFMax)
		c, size := utf8.DecodeRuneInString(string(s[i:end]))
		if (c == utf8.RuneError && size == 1) || c == '\u2028' || c == '\u2029' {
			n += 6
		} else {
			n++
		}
		i += size
	}
	return n
}

func EstimateTextTokens(text string) int64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	chars := len([]rune(text))
	tokens := int64(chars / 4)
	if chars%4 != 0 {
		tokens++
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}
