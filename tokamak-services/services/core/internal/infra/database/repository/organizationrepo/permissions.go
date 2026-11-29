package organizationrepo

import (
	"context"
	"sync"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/organization"
)

// PermissionRepository implements organization.PermissionStore with a simple
// in-process cache. The catalog is static after the seed migration, so a
// lazy one-time load per (orgID, role) is sufficient.
type PermissionRepository struct {
	db    *gorm.DB
	mu    sync.RWMutex
	cache map[string][]string
}

var _ organization.PermissionStore = (*PermissionRepository)(nil)

func NewPermissionRepository(db *gorm.DB) *PermissionRepository {
	return &PermissionRepository{
		db:    db,
		cache: make(map[string][]string),
	}
}

// ListPermissionsForRole used to read a per-deployment permission catalog; tokamak-auth is now the single
// RBAC store (R7). Returning an empty set makes
// organization.Service fall through to its static per-role fallback, which is
// the behaviour every deployment without the legacy catalog already had.
func (r *PermissionRepository) ListPermissionsForRole(_ context.Context, _ uint, _ organization.Role) ([]string, error) {
	return nil, nil
}

func (r *PermissionRepository) Invalidate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cache = make(map[string][]string)
}
