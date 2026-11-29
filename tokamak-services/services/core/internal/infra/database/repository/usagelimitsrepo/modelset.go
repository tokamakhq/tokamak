package usagelimitsrepo

import (
	"strings"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagelimits"
)

// resolveModelSetTx validates a policy's model set against the catalog inside
// the write transaction and rewrites it to canonical public ids.
//
// Soft-deleted catalog rows do not count; inactive ones do, because an admin
// may pause a model and re-activate it, and a budget saved on it should apply
// again when it comes back. No inference route serves an inactive model.
//
// An id may be a catalog public id or a published alias (model_aliases): the
// alias is stored as the model it names, because admission matches the
// canonical id handlers resolve before reserving. A pattern must match at
// least one catalog model today, so a typo cannot save a budget that silently
// matches nothing. Anything unresolvable is reported together as one
// UnknownModelsError.
func resolveModelSetTx(tx *gorm.DB, policy *usagelimits.Policy) error {
	if !policy.HasModelSet() {
		return nil
	}
	var unknown []string
	resolved := make([]string, 0, len(policy.ModelIDs))
	for _, id := range policy.ModelIDs {
		canonical, ok, err := canonicalModelID(tx, id)
		if err != nil {
			return err
		}
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		resolved = append(resolved, canonical)
	}
	for _, pattern := range policy.ModelPatterns {
		var count int64
		if err := tx.Table("model_catalogs").
			Where("deleted_at IS NULL AND starts_with(LOWER(public_id), ?)", usagelimits.PatternPrefix(pattern)).
			Limit(1).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			unknown = append(unknown, pattern)
		}
	}
	if len(unknown) > 0 {
		return &usagelimits.UnknownModelsError{Models: unknown}
	}
	policy.ModelIDs = resolved
	usagelimits.NormalizeModelSet(policy)
	return nil
}

func canonicalModelID(tx *gorm.DB, id string) (string, bool, error) {
	var ids []string
	if err := tx.Table("model_catalogs").Where("deleted_at IS NULL AND LOWER(public_id) = ?", id).Limit(1).Pluck("public_id", &ids).Error; err != nil {
		return "", false, err
	}
	if len(ids) == 1 {
		return strings.ToLower(ids[0]), true, nil
	}
	// An alias counts only while the model it names is still in the catalog:
	// aliases are not removed with their model.
	if err := tx.Table("model_aliases a").
		Joins("JOIN model_catalogs c ON LOWER(c.public_id) = LOWER(a.model_public_id) AND c.deleted_at IS NULL").
		Where("a.alias = ?", id).Limit(1).Pluck("a.model_public_id", &ids).Error; err != nil {
		return "", false, err
	}
	if len(ids) == 1 {
		return strings.ToLower(ids[0]), true, nil
	}
	return "", false, nil
}
