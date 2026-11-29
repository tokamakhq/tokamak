package organization

import (
	"context"

	"tokamak/contract/utils/platformerrors"
)

// Per-organization feature keys. Stored in organizations.enabled_features
// (JSONB map); a MISSING key resolves to the key's DEFAULT (featureDefault),
// which is ENABLED for every key, so existing orgs — including the default
// org — keep them without backfill. The always-on surfaces (model API, API
// keys, usage) are intentionally NOT keyed here.
const (
	FeatureAnalytics = "analytics"
	// FeatureMemberUsageTransparency lets EVERY member of the organization
	// read the organization-wide usage surface — totals, breakdowns by member
	// (e-mail and spend), export — through /v1/usage/active-org/*, without
	// org.usage_limits.manage.
	//
	// It is ON by default: shared spend is shared information, and a team that
	// cannot see what it is spending cannot manage it. It remains a
	// data-exposure decision the organization owns, so an organization that
	// wants the usage surface restricted to its admins switches it off with
	// PATCH /v1/admin/organizations/:id/features — an explicit false is stored
	// and always wins over this default.
	//
	FeatureMemberUsageTransparency = "member_usage_transparency"
	// FeatureInsights switches the Insights views on for an organization: coding-tool
	// sessions, the live strip and the activity heat maps, served on the
	// organization-admin analytics surface (org.usage_limits.manage) only.
	//
	// It is OFF by default. Insights shows when and how long each member's coding
	// tool ran, which is a step past the spend figures member_usage_transparency
	// governs, so an organization opts IN through the platform console
	// (PATCH /v1/admin/organizations/:id/features) and can switch it off again
	// at any time; the server refuses the routes the moment it is off.
	FeatureInsights = "insights"
	// FeatureInsightsPromptSummaries lets Insights answer "what was this person
	// working on": the launcher exports the text of each prompt, the server
	// keeps it only until a short generated summary exists, and the views show
	// the summary. OFF by default and independent of FeatureInsights: an
	// organization can have session timing without prompt content. While it
	// is off the launcher does not export prompt text and the ingest path
	// drops the attribute even if a client sends it.
	FeatureInsightsPromptSummaries = "insights_prompt_summaries"
	// FeatureBYOK lets the organization's owners and admins route inference
	// through the organization's own provider keys (domain/orgcredential). OFF by default: a platform admin enables it per org,
	// because it changes who the upstream bills.
	FeatureBYOK = "byok"
	// FeatureDataCapture records every inference request and its reassembled
	// response for the organization (domain/capture). OFF by
	// default and switched from the platform console only; the organization's
	// admins then choose metadata-only or full capture, retention and the
	// destination bucket. Members see a notice at `tokamak launch`.
	FeatureDataCapture = "data_capture"
	// FeatureUsageReports lets the organization's owners and admins generate
	// and download its monthly usage report (domain/usagereport)
	// from Organization › Settings › Reports, and have last month's report
	// generated on the 1st. OFF by default while the report is new: a platform
	// operator switches it on per organization from the console.
	FeatureUsageReports = "usage_reports"
	// FeatureGuardrails lets the organization's owners and admins screen its
	// inference traffic with content policies — flag, mask, cloak or block PII
	// and secrets (domain/guardrail). OFF by default: a platform
	// admin enables it per org, because a mask or cloak rule changes the bytes
	// the provider receives.
	FeatureGuardrails = "guardrails"
)

// LegacyFeatureAliases maps the name a feature carried before a rename to
// its current key. Reads answer BOTH names for one release so a launcher
// built before the rename still sees its decision (`tokamak launch` reads
// the prompt-summaries switch from GET /v1/me/org-features); writes accept
// either name and store the current one. The schema renamed the
// stored keys, so nothing here reads the old name from the row.
var LegacyFeatureAliases = map[string]string{
	"pulse":                  FeatureInsights,
	"pulse_prompt_summaries": FeatureInsightsPromptSummaries,
}

// CanonicalFeatureKey resolves a legacy alias to the current key; any other
// key passes through unchanged.
func CanonicalFeatureKey(key string) string {
	if canonical, ok := LegacyFeatureAliases[key]; ok {
		return canonical
	}
	return key
}

// canonicalFeatures rewrites a partial feature map onto current keys. Naming
// a feature by both its old and new key with different values is refused
// rather than resolved by map order.
func canonicalFeatures(ctx context.Context, partial map[string]bool) (map[string]bool, error) {
	out := make(map[string]bool, len(partial))
	for k, v := range partial {
		key := CanonicalFeatureKey(k)
		if prev, seen := out[key]; seen && prev != v {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"feature "+key+" is set to different values under its old and new names", nil, "6b1d3e0a-2c7f-4a58-9d41-0f8e5c2b7a13")
		}
		out[key] = v
	}
	return out, nil
}

// featureDefault is what a key resolves to when the organization has never
// set it. Every surface key defaults to enabled and an organization narrows
// what it wants narrowed by storing an explicit false; Insights and its prompt
// summaries are the opt-ins, so a missing key resolves to off and an
// organization stores an explicit true to turn one on.
func featureDefault(key string) bool {
	key = CanonicalFeatureKey(key)
	return key != FeatureInsights && key != FeatureInsightsPromptSummaries && key != FeatureBYOK && key != FeatureDataCapture &&
		key != FeatureUsageReports && key != FeatureGuardrails
}

// Organization creation templates: built-in presets that seed the feature
// map. Both write every known key explicitly so a key's default can't
// silently re-enable a feature for an api_only org later. full_workspace
// seeds every key at its default (analytics and member usage transparency on,
// every opt-in off); api_only seeds every key off.
const (
	OrgTemplateFullWorkspace = "full_workspace"
	OrgTemplateAPIOnly       = "api_only"
)

// KnownFeatures returns the canonical ordered list of per-org feature keys.
func KnownFeatures() []string {
	return []string{
		FeatureAnalytics,
		FeatureMemberUsageTransparency,
		FeatureInsights,
		FeatureInsightsPromptSummaries,
		FeatureBYOK,
		FeatureDataCapture,
		FeatureUsageReports,
		FeatureGuardrails,
	}
}

// IsValidFeatureKey reports whether key names a known per-org feature.
func IsValidFeatureKey(key string) bool {
	for _, k := range KnownFeatures() {
		if k == key {
			return true
		}
	}
	return false
}

// FeatureEnabled reports whether the feature is enabled for this org.
// A missing key (or nil map / nil org) resolves to the key's default.
func (o *Organization) FeatureEnabled(key string) bool {
	key = CanonicalFeatureKey(key)
	if o == nil || o.EnabledFeatures == nil {
		return featureDefault(key)
	}
	enabled, ok := o.EnabledFeatures[key]
	if !ok {
		return featureDefault(key)
	}
	return enabled
}

// ResolvedFeatures returns the feature map with every known key filled in
// (missing keys resolved to their default), plus each legacy alias carrying
// its current key's value. The returned map is a fresh copy.
func (o *Organization) ResolvedFeatures() map[string]bool {
	out := make(map[string]bool, len(KnownFeatures())+len(LegacyFeatureAliases))
	for _, key := range KnownFeatures() {
		out[key] = o.FeatureEnabled(key)
	}
	for legacy, key := range LegacyFeatureAliases {
		out[legacy] = out[key]
	}
	return out
}

// featuresForTemplate maps a creation template to its seed feature map.
// An empty template means full workspace.
func featuresForTemplate(ctx context.Context, template string) (map[string]bool, error) {
	switch template {
	case "", OrgTemplateFullWorkspace:
		// Every key at its default, which is on. Written out explicitly so a
		// later change to featureDefault cannot silently re-shape organizations
		// that were created under this template.
		features := make(map[string]bool, len(KnownFeatures()))
		for _, key := range KnownFeatures() {
			features[key] = featureDefault(key)
		}
		return features, nil
	case OrgTemplateAPIOnly:
		features := make(map[string]bool, len(KnownFeatures()))
		for _, key := range KnownFeatures() {
			features[key] = false
		}
		return features, nil
	default:
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"unknown organization template: "+template, nil, "7d1f4c2a-9b3e-4a85-b6c1-0e2f5a8d3b94")
	}
}

// ValidateFeatureKeys rejects partial maps carrying unknown feature keys.
func ValidateFeatureKeys(ctx context.Context, partial map[string]bool) error {
	for k := range partial {
		if !IsValidFeatureKey(k) {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"unknown feature key: "+k, nil, "2c8b5e1d-6f4a-4d92-a7b3-9e0c1f6a4d28")
		}
	}
	return nil
}

// MergeFeatures overlays partial onto current, validating every key, and
// returns a fresh merged map. Neither input is mutated. The persistence
// path uses Store.MergeOrganizationFeatures (atomic JSONB merge) instead —
// this helper backs in-memory uses (tests, fakes).
func MergeFeatures(ctx context.Context, current, partial map[string]bool) (map[string]bool, error) {
	partial, err := canonicalFeatures(ctx, partial)
	if err != nil {
		return nil, err
	}
	if err := ValidateFeatureKeys(ctx, partial); err != nil {
		return nil, err
	}
	merged := make(map[string]bool, len(current)+len(partial))
	for k, v := range current {
		merged[k] = v
	}
	for k, v := range partial {
		merged[k] = v
	}
	return merged, nil
}

// GetOrganizationFeatures returns the resolved feature map for the org
// (orgID==0 -> default org).
func (s *Service) GetOrganizationFeatures(ctx context.Context, orgID uint) (map[string]bool, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return org.ResolvedFeatures(), nil
}

// UpdateOrganizationFeatures merges partial into the org's stored feature
// map and returns the resolved result. The merge happens atomically in the
// store (JSONB concat) so concurrent partial updates can't overwrite each
// other's keys.
func (s *Service) UpdateOrganizationFeatures(ctx context.Context, orgID uint, partial map[string]bool) (map[string]bool, error) {
	partial, err := canonicalFeatures(ctx, partial)
	if err != nil {
		return nil, err
	}
	if err := ValidateFeatureKeys(ctx, partial); err != nil {
		return nil, err
	}
	org, err := s.requireOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if err := s.store.MergeOrganizationFeatures(ctx, org.ID, partial); err != nil {
		return nil, err
	}
	// Re-read so the response reflects the post-merge truth, including any
	// concurrent writes that interleaved with ours.
	updated, err := s.requireOrg(ctx, org.ID)
	if err != nil {
		return nil, err
	}
	return updated.ResolvedFeatures(), nil
}

// FeatureEnabled reports whether the feature is enabled for the org
// (orgID==0 -> default org). Satisfies middleware.OrgFeatureSource.
func (s *Service) FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return false, err
	}
	return org.FeatureEnabled(key), nil
}
