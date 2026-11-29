package adminconfig

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/trafficlimit"
)

// A TYPED surface over INFERENCE_TRAFFIC_POLICY.
//
// The setting is stored as one JSON string, and the generic /config endpoint
// can already write it. That is exactly what this exists to avoid: admission
// limits are a safety control, and asking an operator to hand-edit a JSON blob
// in a textarea is how a misplaced brace takes rate limiting off entirely. The
// endpoints below accept and return the policy as structured fields, so the
// admin page never serialises JSON and a malformed body is a 400 with a field
// name rather than a parse error against a wall of text.
//
// Storage still goes through adminconfig.UpdateEntry, so this shares the
// override store, the audit record, the hot-reload publish and the same
// validator the generic path uses. Nothing here is a second way to write the
// setting — only a second way to SPELL it.

const trafficPolicyKey = "INFERENCE_TRAFFIC_POLICY"

// The 429 cooldown ceiling travels with the policy because it belongs to the
// same decision and the same page: the policy says how much traffic a scope
// may have, and this says how long ONE upstream refusal takes that scope out
// entirely. An operator shortening a cooldown is almost always doing it while
// the stale one is holding their traffic down, so it has to be reachable in
// the same place, in the same save.
//
// It ships at 60 s and is bounded by trafficlimit.MaxCooldown (15
// minutes), which Cooldown clamps at, so the page can never offer a value the
// router would quietly ignore. Shortening it is the direction an incident
// calls for; lengthening it up to the ceiling is an operator's explicit choice.
const cooldownMaxKey = "INFERENCE_COOLDOWN_MAX"

// The bound and the default both come from the registry overlay, which is the
// validator the generic /config editor runs. Restating either number here
// would let the two surfaces drift into accepting different values for the
// same setting.
const (
	minCooldownSeconds        = int64(adminconfig.MinInferenceCooldown / time.Second)
	maxCooldownSeconds        = int64(adminconfig.MaxInferenceCooldown / time.Second)
	defaultCooldownMaxSeconds = int64(adminconfig.DefaultInferenceCooldown / time.Second)
)

// limitDTO mirrors trafficlimit.Limit with pointers, so "field omitted" is
// distinguishable from "field set to zero" — and zero means UNLIMITED here, so
// silently defaulting an absent field to it would quietly remove a limit.
type limitDTO struct {
	Concurrent *int64 `json:"concurrent"`
	RPM        *int64 `json:"rpm"`
	TPM        *int64 `json:"tpm"`
}

type policyDTO struct {
	Organization limitDTO            `json:"organization"`
	User         limitDTO            `json:"user"`
	Team         limitDTO            `json:"team"`
	Key          limitDTO            `json:"key"`
	Provider     limitDTO            `json:"provider"`
	Account      limitDTO            `json:"account"`
	Overrides    map[string]limitDTO `json:"overrides,omitempty"`
	// Plain bools, not pointers, and spelled as DISABLES — so an omitted block
	// means "enforce everything". This is the one shape in which a truncated
	// request cannot take a safety control off.
	Enforce trafficlimit.Enforcement `json:"enforce"`
	// OPTIONAL, unlike every limit above. A limit omitted would read as zero
	// and zero means unlimited, so silence there is dangerous; a cooldown
	// omitted simply leaves the stored one alone, which is the safe reading and
	// keeps a client that predates this field working unchanged.
	CooldownMaxSeconds *int64 `json:"cooldown_max_seconds,omitempty"`
}

type trafficPolicyResponse struct {
	Policy trafficlimit.Policy `json:"policy"`
	// Default is what a reset restores, so the page can offer "restore
	// defaults" without hard-coding numbers that live in the domain.
	Default trafficlimit.Policy `json:"default"`
	// Source is "admin" when an override is stored, "env" when the deployed
	// environment value is in force.
	Source string `json:"source"`
	// Bounds let the form reject a mistyped value before it is submitted; the
	// server enforces the same numbers regardless.
	Bounds trafficPolicyBounds `json:"bounds"`
	// Hot reports whether a save applies without a restart. Read from the
	// registry rather than asserted, so the page cannot promise more than the
	// classification actually delivers.
	Hot bool `json:"hot"`
	// CooldownMaxSeconds bounds how long one upstream 429 parks a provider.
	// Seconds rather than a duration string: the form edits a number, and a
	// free-text "15m" is the kind of field that accepts "15" and means minutes
	// to the reader and seconds to the parser.
	CooldownMaxSeconds        int64 `json:"cooldown_max_seconds"`
	DefaultCooldownMaxSeconds int64 `json:"default_cooldown_max_seconds"`
}

type trafficPolicyBounds struct {
	MaxConcurrent int64 `json:"max_concurrent"`
	MaxRPM        int64 `json:"max_rpm"`
	MaxTPM        int64 `json:"max_tpm"`
	MaxOverrides  int   `json:"max_overrides"`
	// The cooldown bounds are in seconds, matching the field they bound. The
	// minimum is not zero: the router parks a refused scope for at least a
	// second whatever it is told.
	MinCooldownSeconds int64 `json:"min_cooldown_seconds"`
	MaxCooldownSeconds int64 `json:"max_cooldown_seconds"`
}

// isHot reports whether a save applies without a core restart.
//
// Read from the REGISTRY, not from a stored entry: Reload is a computed field
// that only the list path decorates, so an entry returned by GetEntry/
// UpdateEntry carries the zero value and would make every save claim it needs
// a restart. The registry is where the classification actually lives.
//
// BOTH keys must be hot. One Save writes both, so claiming "applies live" when
// only the policy does would be a promise the cooldown half does not keep.
func isHot() bool {
	for _, key := range []string{trafficPolicyKey, cooldownMaxKey} {
		if adminconfig.RegistryMap[key].Reload != adminconfig.ReloadHot {
			return false
		}
	}
	return true
}

func bounds() trafficPolicyBounds {
	return trafficPolicyBounds{
		MaxConcurrent:      trafficlimit.MaxConcurrent,
		MaxRPM:             trafficlimit.MaxRPM,
		MaxTPM:             trafficlimit.MaxTPM,
		MaxOverrides:       trafficlimit.MaxOverrides,
		MinCooldownSeconds: minCooldownSeconds,
		MaxCooldownSeconds: maxCooldownSeconds,
	}
}

// parseCooldownSeconds reads the stored duration. An unset value means the
// shipped default, exactly as an unset policy means the shipped policy.
func parseCooldownSeconds(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultCooldownMaxSeconds, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("cooldown_max is not a duration: %w", err)
	}
	return int64(d / time.Second), nil
}

// validateCooldownSeconds is the same rule the registry validator applies, so
// the typed page and the generic /config editor refuse the same values.
func validateCooldownSeconds(seconds int64) error {
	if seconds < minCooldownSeconds {
		return fmt.Errorf("cooldown_max_seconds must be at least %d", minCooldownSeconds)
	}
	if seconds > maxCooldownSeconds {
		return fmt.Errorf("cooldown_max_seconds %d exceeds the maximum of %d, the longest cooldown the router will apply", seconds, maxCooldownSeconds)
	}
	return nil
}

// toLimit requires every field. An omitted one is NOT treated as zero, because
// zero means unlimited: a client that forgot to send "rpm" would otherwise
// remove that scope's request limit and get a 200 saying so. Since the page
// always renders all three inputs, a missing field is a malformed request, and
// saying which field is missing is more useful than silently disabling a
// control.
func (d limitDTO) toLimit(scope string) (trafficlimit.Limit, error) {
	if d.Concurrent == nil {
		return trafficlimit.Limit{}, fmt.Errorf("%s.concurrent is required (use 0 for unlimited)", scope)
	}
	if d.RPM == nil {
		return trafficlimit.Limit{}, fmt.Errorf("%s.rpm is required (use 0 for unlimited)", scope)
	}
	if d.TPM == nil {
		return trafficlimit.Limit{}, fmt.Errorf("%s.tpm is required (use 0 for unlimited)", scope)
	}
	return trafficlimit.Limit{Concurrent: *d.Concurrent, RPM: *d.RPM, TPM: *d.TPM}, nil
}

func (p policyDTO) toPolicy() (trafficlimit.Policy, error) {
	var out trafficlimit.Policy
	for _, scope := range []struct {
		name string
		dto  limitDTO
		into *trafficlimit.Limit
	}{
		{"organization", p.Organization, &out.Organization},
		{"user", p.User, &out.User},
		{"team", p.Team, &out.Team},
		{"key", p.Key, &out.Key},
		{"provider", p.Provider, &out.Provider},
		{"account", p.Account, &out.Account},
	} {
		limit, err := scope.dto.toLimit(scope.name)
		if err != nil {
			return trafficlimit.Policy{}, err
		}
		*scope.into = limit
	}
	out.Enforce = p.Enforce
	if len(p.Overrides) > 0 {
		out.Overrides = make(map[string]trafficlimit.Limit, len(p.Overrides))
		for k, v := range p.Overrides {
			limit, err := v.toLimit("overrides." + k)
			if err != nil {
				return trafficlimit.Policy{}, err
			}
			out.Overrides[k] = limit
		}
	}
	return out, nil
}

// GetTrafficPolicy returns the policy in force, with the defaults and the
// bounds the form needs.
func (h *Handler) GetTrafficPolicy(c *gin.Context) {
	ctx := c.Request.Context()
	raw, err := h.service.GetValue(ctx, trafficPolicyKey)
	if err != nil {
		h.respondError(c, err, "failed to read the traffic policy")
		return
	}
	// ParsePolicy fills every unset field from the defaults, so the response is
	// always a COMPLETE policy — the form never has to decide what a missing
	// scope means.
	policy, err := trafficlimit.ParsePolicy(raw)
	if err != nil {
		h.respondError(c, err, "the stored traffic policy is not valid")
		return
	}

	rawCooldown, err := h.service.GetValue(ctx, cooldownMaxKey)
	if err != nil {
		h.respondError(c, err, "failed to read the cooldown ceiling")
		return
	}
	cooldown, err := parseCooldownSeconds(rawCooldown)
	if err != nil {
		h.respondError(c, err, "the stored cooldown ceiling is not valid")
		return
	}

	// "admin" if EITHER key is overridden: the page offers one "remove
	// override" control, and reporting "env" while one of the two is stored
	// would hide the control that clears it.
	source := "env"
	for _, key := range []string{trafficPolicyKey, cooldownMaxKey} {
		if entry, err := h.service.GetEntry(ctx, key); err == nil && entry != nil &&
			entry.Source == adminconfig.SourceAdmin {
			source = "admin"
			break
		}
	}

	c.JSON(http.StatusOK, trafficPolicyResponse{
		Policy:                    policy,
		Default:                   trafficlimit.DefaultPolicy(),
		Source:                    source,
		Bounds:                    bounds(),
		Hot:                       isHot(),
		CooldownMaxSeconds:        cooldown,
		DefaultCooldownMaxSeconds: defaultCooldownMaxSeconds,
	})
}

// UpdateTrafficPolicy stores the policy as an admin override.
//
// The body is validated by round-tripping it through the same parser the
// admission path uses: serialise, then ParsePolicy. A structured body that
// cannot survive that is refused before anything is stored, so the value in
// the override store is always one trafficlimit can serve.
func (h *Handler) UpdateTrafficPolicy(c *gin.Context) {
	var req policyDTO
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: expected a traffic policy object"})
		return
	}

	policy, err := req.toPolicy()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "traffic policy could not be encoded"})
		return
	}
	if _, err := trafficlimit.ParsePolicy(string(encoded)); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Validated BEFORE either key is written. These are two stores under one
	// Save, so a cooldown rejected after the policy landed would leave the
	// operator looking at a 400 over a page that had already half-applied.
	if req.CooldownMaxSeconds != nil {
		if err := validateCooldownSeconds(*req.CooldownMaxSeconds); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	entry, err := h.service.UpdateEntry(c.Request.Context(), trafficPolicyKey, string(encoded), h.updatedBy(c))
	h.logAudit(c, "update_traffic_policy", trafficPolicyKey, entry, err, errorStatus(err))
	if err != nil {
		h.respondError(c, err, "failed to update the traffic policy")
		return
	}

	stored, err := trafficlimit.ParsePolicy(entry.ConfigValue)
	if err != nil {
		h.respondError(c, err, "stored traffic policy could not be read back")
		return
	}

	// Stored as a duration string because that is what config.Config parses off
	// the environment; seconds are the wire and form unit only.
	cooldown := defaultCooldownMaxSeconds
	if req.CooldownMaxSeconds != nil {
		cdEntry, cdErr := h.service.UpdateEntry(c.Request.Context(), cooldownMaxKey,
			fmt.Sprintf("%ds", *req.CooldownMaxSeconds), h.updatedBy(c))
		h.logAudit(c, "update_inference_cooldown_max", cooldownMaxKey, cdEntry, cdErr, errorStatus(cdErr))
		if cdErr != nil {
			h.respondError(c, cdErr, "failed to update the cooldown ceiling")
			return
		}
		cooldown, err = parseCooldownSeconds(cdEntry.ConfigValue)
		if err != nil {
			h.respondError(c, err, "stored cooldown ceiling could not be read back")
			return
		}
	} else if raw, rErr := h.service.GetValue(c.Request.Context(), cooldownMaxKey); rErr == nil {
		if parsed, pErr := parseCooldownSeconds(raw); pErr == nil {
			cooldown = parsed
		}
	}

	c.JSON(http.StatusOK, trafficPolicyResponse{
		Policy:                    stored,
		Default:                   trafficlimit.DefaultPolicy(),
		Source:                    "admin",
		Bounds:                    bounds(),
		Hot:                       isHot(),
		CooldownMaxSeconds:        cooldown,
		DefaultCooldownMaxSeconds: defaultCooldownMaxSeconds,
	})
}

// ResetTrafficPolicy drops the override, restoring the deployed environment
// value (which may itself be empty, meaning the defaults).
//
// BOTH keys are reset. The page presents one "restore defaults" control over
// what the operator reads as one setting; leaving the cooldown override behind
// would hand back a page that says "env" while a stored value is still parking
// providers.
func (h *Handler) ResetTrafficPolicy(c *gin.Context) {
	ctx := c.Request.Context()
	entry, err := h.service.ResetEntry(ctx, trafficPolicyKey)
	h.logAudit(c, "reset_traffic_policy", trafficPolicyKey, entry, err, errorStatus(err))
	if err != nil {
		h.respondError(c, err, "failed to reset the traffic policy")
		return
	}
	policy, parseErr := trafficlimit.ParsePolicy(entry.ConfigValue)
	if parseErr != nil {
		policy = trafficlimit.DefaultPolicy()
	}

	cdEntry, cdErr := h.service.ResetEntry(ctx, cooldownMaxKey)
	h.logAudit(c, "reset_inference_cooldown_max", cooldownMaxKey, cdEntry, cdErr, errorStatus(cdErr))
	if cdErr != nil {
		h.respondError(c, cdErr, "failed to reset the cooldown ceiling")
		return
	}
	cooldown, cdParseErr := parseCooldownSeconds(cdEntry.ConfigValue)
	if cdParseErr != nil {
		cooldown = defaultCooldownMaxSeconds
	}

	c.JSON(http.StatusOK, trafficPolicyResponse{
		Policy:                    policy,
		Default:                   trafficlimit.DefaultPolicy(),
		Source:                    "env",
		Bounds:                    bounds(),
		Hot:                       isHot(),
		CooldownMaxSeconds:        cooldown,
		DefaultCooldownMaxSeconds: defaultCooldownMaxSeconds,
	})
}
