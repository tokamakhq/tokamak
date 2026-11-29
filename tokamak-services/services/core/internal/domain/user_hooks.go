package domain

import (
	"tokamak/core/internal/domain/user"
)

// ProvideUserServiceWithHooks constructs the user.Service and registers any
// cross-domain post-upsert callbacks that need to fire on every EnsureUser
// (preview login, GitHub OAuth, Keycloak refresh).
//
// No post-upsert hooks are registered here today — the team-member
// denormalization sync no longer exists. The
// platform.member RBAC grant hook is registered later in
// infra/infrastructure_provider.go::ProvideRBACMirrorWiring so the wiring
// depends on *rbac.Service without forcing wire to reorder this constructor.
//
// This wiring lives in a Wire-aware provider (rather than wire_gen.go)
// because wire_gen.go is auto-generated — patching it directly means any
// hook silently disappears on the next `wire` run.
func ProvideUserServiceWithHooks(repo user.Repository) *user.Service {
	return user.NewService(repo)
}
