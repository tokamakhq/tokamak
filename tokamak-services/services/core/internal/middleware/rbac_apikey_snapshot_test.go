package middlewares

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/authz"
	"tokamak/core/internal/domain/rbac"
)

// fakeAccess answers PermissionSnapshot with one owner map, or an error.
type fakeAccess struct {
	perms map[string]map[string]bool
	err   error
	calls int
}

func (f *fakeAccess) ScopeAccess(context.Context, uint, string, string, int64) (authz.ScopeAccess, error) {
	return authz.ScopeAccess{}, nil
}

func (f *fakeAccess) PermissionSnapshot(context.Context, uint, int64) (authz.PermissionSnapshot, error) {
	f.calls++
	if f.err != nil {
		return authz.PermissionSnapshot{}, f.err
	}
	return authz.PermissionSnapshot{UserID: 23, Permissions: f.perms, Version: 7}, nil
}

func apiKeyCtx(t *testing.T, orgID int64) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/me/permissions", nil)
	attrs := map[string]any{}
	if orgID > 0 {
		attrs["organization_id"] = orgID
	}
	setPrincipal(c, domain.Principal{ID: "23", AuthMethod: domain.AuthMethodAPIKey, Attributes: attrs})
	return c
}

func ownerPerms() map[string]map[string]bool {
	one := uint(1)
	return map[string]map[string]bool{
		(rbac.Scope{Kind: rbac.ScopePlatform}).Key():      {"admin.workspace.manage": true},
		(rbac.Scope{Kind: rbac.ScopeOrg, ID: &one}).Key(): {"org.billing.view": true},
	}
}

// TestAttachSnapshot_BoundAPIKeyCarriesItsOrganization is the /v1/me/permissions
// half of the dev finding: a key bound to organization 1 whose owner may view
// billing there must say so, because the API already lets it.
func TestAttachSnapshot_BoundAPIKeyCarriesItsOrganization(t *testing.T) {
	access := &fakeAccess{perms: ownerPerms()}
	c := apiKeyCtx(t, 1)
	NewRBACMiddlewares(access).AttachSnapshot(c)

	snap, ok := SnapshotFromContext(c)
	if !ok || snap == nil {
		t.Fatal("no snapshot attached")
	}
	if !snap.IsAPIKey {
		t.Error("snapshot must remain an API-key snapshot")
	}
	one := uint(1)
	if !snap.Permissions[(rbac.Scope{Kind: rbac.ScopeOrg, ID: &one}).Key()]["org.billing.view"] {
		t.Errorf("org.billing.view missing for the bound org: %v", snap.Permissions)
	}
	if snap.Permissions[(rbac.Scope{Kind: rbac.ScopePlatform}).Key()]["admin.workspace.manage"] {
		t.Error("platform administration must not flow to the key")
	}
	if access.calls != 1 {
		t.Errorf("auth consulted %d times, want 1", access.calls)
	}
}

func TestAttachSnapshot_UnboundAPIKeyKeepsTheLegacySetWithoutAskingAuth(t *testing.T) {
	access := &fakeAccess{perms: ownerPerms()}
	c := apiKeyCtx(t, 0)
	NewRBACMiddlewares(access).AttachSnapshot(c)

	snap, _ := SnapshotFromContext(c)
	if len(snap.Permissions) != 1 {
		t.Errorf("unbound key should hold only the platform bucket, got %v", snap.Permissions)
	}
	if access.calls != 0 {
		t.Errorf("an unbound key has no organization to look up; auth consulted %d times", access.calls)
	}
}

func TestAttachSnapshot_AuthFailureFallsBackToTheLegacySet(t *testing.T) {
	access := &fakeAccess{err: errors.New("auth down")}
	c := apiKeyCtx(t, 1)
	NewRBACMiddlewares(access).AttachSnapshot(c)

	snap, _ := SnapshotFromContext(c)
	if !snap.IsAPIKey || len(snap.Permissions) != 1 {
		t.Errorf("on auth failure the key must keep working with the legacy set, got %v", snap.Permissions)
	}
}
