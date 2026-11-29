package organization

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// maxInternalModelLen caps the stored model id length (matches the column).
const maxInternalModelLen = 128

// internalModelPattern validates a canonical vendor/model id (ModelCatalog
// PublicID), e.g. "minimaxai/minimax-m2.5" or "anthropic/claude-haiku-4-5".
// Deliberately permissive within a safe charset — the admin UI dropdown is the
// real constraint; this just rejects junk before it is stored.
var internalModelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/\-]+$`)

// ResolveInternalModel returns the org's chosen internal/housekeeping model id
// (a ModelCatalog PublicID), or "" to signal "use the platform env default".
// A nil/zero orgID, a missing org, or a read error all resolve to "" so callers
// degrade gracefully to the default. Never errors — it sits on a best-effort
// path (e.g. the CLI session summarizer).
func (s *Service) ResolveInternalModel(ctx context.Context, orgID *uint) string {
	if s == nil || orgID == nil || *orgID == 0 {
		return ""
	}
	org, err := s.store.GetOrganizationByID(ctx, *orgID)
	if err != nil || org == nil {
		return ""
	}
	return strings.TrimSpace(org.InternalModel)
}

// UpdateOrganizationInternalModel sets the org's internal/housekeeping model id
// and returns the stored value. An empty model clears the setting (revert to
// the env default).
//
// Validation is shape-only (charset + length). Catalog membership is NOT
// enforced server-side: the value is a free-form model id and the admin UI that
// sets it is constrained to the org's catalog. This is deliberate — an
// unavailable model degrades gracefully (the summarizer's inference call fails
// and falls back to neutral templates), so a stricter cross-org catalog check
// (which would require threading the model-catalog service through this admin
// path) is not worth the coupling. Promote to a server-side catalog check if a
// non-UI caller ever needs the guarantee.
func (s *Service) UpdateOrganizationInternalModel(ctx context.Context, orgID uint, model string) (string, error) {
	model = strings.TrimSpace(model)
	if len(model) > maxInternalModelLen {
		return "", fmt.Errorf("model id too long (max %d)", maxInternalModelLen)
	}
	if model != "" && !internalModelPattern.MatchString(model) {
		return "", fmt.Errorf("invalid model id %q", model)
	}

	org, err := s.requireOrg(ctx, orgID)
	if err != nil {
		return "", err
	}
	if err := s.store.SetOrganizationInternalModel(ctx, org.ID, model); err != nil {
		return "", err
	}
	updated, err := s.store.GetOrganizationByID(ctx, org.ID)
	if err != nil || updated == nil {
		return model, nil
	}
	return updated.InternalModel, nil
}
