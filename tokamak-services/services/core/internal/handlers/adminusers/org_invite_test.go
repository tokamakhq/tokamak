package adminusers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
)

// inviteDirFake is a contract.OrgInviteDirectory that records what it was
// asked to do, so a test can assert an invitation was NOT consumed.
type inviteDirFake struct {
	created      bool
	acceptCalled bool
	lookup       contract.OrgInvite
	lookupErr    error
}

func (f *inviteDirFake) Create(_ context.Context, orgID int64, email, role string, invitedBy int64, options contract.OrgInviteOptions) (contract.OrgInvite, error) {
	f.created = true
	return contract.OrgInvite{ID: "inv_1", Email: email, Role: role, OrganizationID: orgID, InviteToken: "tok"}, nil
}
func (f *inviteDirFake) List(context.Context, int64) ([]contract.OrgInvite, error) { return nil, nil }
func (f *inviteDirFake) Revoke(context.Context, int64, string) error               { return nil }
func (f *inviteDirFake) Lookup(context.Context, string) (contract.OrgInvite, error) {
	return f.lookup, f.lookupErr
}
func (f *inviteDirFake) Accept(_ context.Context, _, _ string, _ int64) (contract.OrgInvite, error) {
	f.acceptCalled = true
	return f.lookup, nil
}

func inviteHandler(t *testing.T) (*OrgInviteHandler, *orgStoreFake, *inviteDirFake) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := newOrgStoreFake()
	dir := &inviteDirFake{}
	orgSvc := organization.NewService(store, nil)
	return NewOrgInviteHandler(dir, orgSvc, nil, nil), store, dir
}

// An archived organization is decommissioned, and ListUserOrganizations filters
// archived orgs out — so an invitation into one produces a membership its own
// holder cannot see. Verified live before the guard: the invite was accepted.
func TestCreateOrgInvite_RefusesAnArchivedOrganization(t *testing.T) {
	h, store, dir := inviteHandler(t)
	archived := time.Now()
	store.orgs[7].ArchivedAt = &archived

	c, rec := orgCtx(7, http.MethodPost, `{"email":"someone@example.com"}`, nil)
	h.CreateOrgInvite(c)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if dir.created {
		t.Fatalf("no invitation should have been issued for an archived organization")
	}
}

func TestCreateOrgInvite_AllowsALiveOrganization(t *testing.T) {
	h, _, dir := inviteHandler(t)

	c, rec := orgCtx(7, http.MethodPost, `{"email":"someone@example.com","role":"admin"}`, nil)
	h.CreateOrgInvite(c)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if !dir.created {
		t.Fatalf("the invitation was not issued")
	}
	var resp struct {
		Data orgInviteDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// The token is shown once, on create, because there is no mail sender —
	// so a create response without it leaves the admin nothing to share.
	if resp.Data.InviteToken == "" || resp.Data.AcceptURL == "" {
		t.Fatalf("create must return the token and a ready-made link, got %+v", resp.Data)
	}
}

// The org may be archived between issue and acceptance. Rejecting must not
// burn the token: unarchiving has to leave the invitation usable, or archiving
// briefly would silently void every outstanding invitation.
func TestAcceptInvite_RefusesAnArchivedOrgWithoutConsumingTheToken(t *testing.T) {
	h, store, dir := inviteHandler(t)
	archived := time.Now()
	store.orgs[7].ArchivedAt = &archived
	dir.lookup = contract.OrgInvite{ID: "inv_1", Email: "a@b.com", Role: "member", OrganizationID: 7}

	c, rec := orgCtx(0, http.MethodPost, "", gin.Params{{Key: "token", Value: "tok"}})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 42, Email: "a@b.com"},
	})
	c.Params = gin.Params{{Key: "token", Value: "tok"}}
	h.AcceptInvite(c)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if dir.acceptCalled {
		t.Fatalf("the token must NOT be consumed when the organization is archived")
	}
}

// A caller with no resolvable email cannot be matched against an invitation,
// and must not be admitted on the strength of the token alone.
func TestAcceptInvite_RequiresACallerEmail(t *testing.T) {
	h, _, dir := inviteHandler(t)
	dir.lookup = contract.OrgInvite{ID: "inv_1", Email: "a@b.com", Role: "member", OrganizationID: 7}

	c, rec := orgCtx(0, http.MethodPost, "", gin.Params{{Key: "token", Value: "tok"}})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 42}, // no email
	})
	c.Params = gin.Params{{Key: "token", Value: "tok"}}
	h.AcceptInvite(c)

	if rec.Code == http.StatusOK {
		t.Fatalf("a caller with no email must not be able to accept; body=%s", rec.Body.String())
	}
	if dir.acceptCalled {
		t.Fatalf("the token must NOT be consumed for an unidentifiable caller")
	}
}

// Somebody already in the organization does not need an invitation, and
// issuing one would let an admin re-role an existing member through a path
// that skips the roster's own rules.
//
// The lookup is two indexed queries — address to user id, then membership —
// rather than walking the roster and fetching each member's account, which was
// O(roster) sequential round trips on a path hit every time an admin invites
// somebody.
func TestCreateOrgInvite_RefusesSomebodyAlreadyInTheOrganization(t *testing.T) {
	h, store, dir := inviteHandler(t)
	store.usersByEmail["already@example.com"] = 42
	store.members[mkey(7, 42)] = &organization.Member{
		OrganizationID: 7, UserID: 42, Role: organization.RoleMember,
	}

	c, rec := orgCtx(7, http.MethodPost, `{"email":"already@example.com"}`, nil)
	h.CreateOrgInvite(c)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if dir.created {
		t.Fatalf("no invitation should be issued for an existing member")
	}
}

// An address that belongs to a known user who is NOT in this organization is
// invitable — the membership check must be scoped to the org, not global.
func TestCreateOrgInvite_AllowsAKnownUserFromAnotherOrganization(t *testing.T) {
	h, store, dir := inviteHandler(t)
	store.usersByEmail["elsewhere@example.com"] = 43
	store.members[mkey(1, 43)] = &organization.Member{
		OrganizationID: 1, UserID: 43, Role: organization.RoleMember,
	}

	c, rec := orgCtx(7, http.MethodPost, `{"email":"elsewhere@example.com"}`, nil)
	h.CreateOrgInvite(c)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if !dir.created {
		t.Fatalf("a user who belongs to a different org must still be invitable")
	}
}

func (f *inviteDirFake) Complete(context.Context, string, int64) error { return nil }
func (f *inviteDirFake) UpdateTeams(context.Context, int64, string, []int64) (contract.OrgInvite, error) {
	return f.lookup, nil
}
func (f *inviteDirFake) Deliver(context.Context, int64, string) (contract.OrgInvite, error) {
	return f.lookup, nil
}
