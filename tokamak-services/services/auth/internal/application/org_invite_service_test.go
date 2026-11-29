package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/invite"
)

// fakeOrgInviteRepo implements both InviteRepository (unused here) and
// OrgInviteRepository, mirroring the real store where one type satisfies both.
type fakeOrgInviteRepo struct {
	InviteRepository
	created  invite.Invite
	byToken  map[string]invite.Invite
	accepted string
	acceptor int64
}

func newFakeOrgRepo() *fakeOrgInviteRepo {
	return &fakeOrgInviteRepo{byToken: map[string]invite.Invite{}}
}

func (f *fakeOrgInviteRepo) CreateOrgInvite(_ context.Context, in invite.Invite) (invite.Invite, error) {
	f.created = in
	if in.InviteToken != "" {
		f.byToken[in.InviteToken] = in
	}
	return in, nil
}
func (f *fakeOrgInviteRepo) ListOrgInvites(context.Context, int64) ([]invite.Invite, error) {
	return nil, nil
}
func (f *fakeOrgInviteRepo) FindOrgInviteByToken(_ context.Context, token string) (invite.Invite, error) {
	row, ok := f.byToken[token]
	if !ok {
		return invite.Invite{}, invite.ErrNotFound
	}
	return row, nil
}
func (f *fakeOrgInviteRepo) RevokeOrgInvite(context.Context, int64, string) error { return nil }
func (f *fakeOrgInviteRepo) MarkOrgInviteAccepted(_ context.Context, token string, by int64) (invite.Invite, error) {
	f.accepted, f.acceptor = token, by
	return f.byToken[token], nil
}

func orgSvc(t *testing.T, repo *fakeOrgInviteRepo) *InviteService {
	t.Helper()
	return &InviteService{repo: repo, now: time.Now}
}

func seedLiveInvite(f *fakeOrgInviteRepo, email string) string {
	org := int64(7)
	future := time.Now().Add(time.Hour)
	row := invite.Invite{
		ID: "inv_1", Email: email, Status: invite.StatusApproved,
		InviteToken: "tok_live", ExpiresAt: &future,
		OrganizationID: &org, RoleName: invite.RoleMember,
	}
	f.byToken[row.InviteToken] = row
	return row.InviteToken
}

// An organization invitation is issued by an admin, so there is nobody left to
// approve it — it must be born approved and carry its token immediately, or
// the recipient has nothing to redeem. It also has to read as approved so the
// platform access gate admits an external address invited into an org.
func TestCreateOrgInvite_IsBornApprovedWithAToken(t *testing.T) {
	repo := newFakeOrgRepo()
	row, err := orgSvc(t, repo).CreateOrgInvite(context.Background(), invite.CreateOrgInviteInput{
		Email: "new@example.com", OrganizationID: 7, Role: invite.RoleAdmin, InvitedBy: 42,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row.Status != invite.StatusApproved {
		t.Fatalf("status = %q, want approved", row.Status)
	}
	if row.InviteToken == "" {
		t.Fatalf("an invitation with no token cannot be redeemed")
	}
	if row.InviteToken == row.ID {
		t.Fatalf("the token must not be the row id — ids are shown to admins in listings")
	}
	if row.ExpiresAt == nil {
		t.Fatalf("a bearer token must expire")
	}
	if row.OrganizationID == nil || *row.OrganizationID != 7 {
		t.Fatalf("organization not recorded: %+v", row.OrganizationID)
	}
	if row.InvitedByUserID == nil || *row.InvitedByUserID != 42 {
		t.Fatalf("inviter not recorded: %+v", row.InvitedByUserID)
	}
}

// The reason acceptance is not simply "bearer of the token joins": a link
// forwarded to the wrong person, or pasted into a shared channel, must not
// enrol whoever opens it.
func TestAcceptOrgInvite_RefusesADifferentAddress(t *testing.T) {
	repo := newFakeOrgRepo()
	token := seedLiveInvite(repo, "invited@example.com")

	_, err := orgSvc(t, repo).AcceptOrgInvite(context.Background(), token, "someone.else@example.com", 99)

	if !errors.Is(err, invite.ErrWrongRecipient) {
		t.Fatalf("err = %v, want ErrWrongRecipient", err)
	}
	if repo.accepted != "" {
		t.Fatalf("the token must NOT be consumed when the recipient is wrong")
	}
}

func TestAcceptOrgInvite_MatchesAddressCaseInsensitively(t *testing.T) {
	repo := newFakeOrgRepo()
	token := seedLiveInvite(repo, "invited@example.com")

	if _, err := orgSvc(t, repo).AcceptOrgInvite(context.Background(), token, "  Invited@Example.COM ", 99); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.accepted != token || repo.acceptor != 99 {
		t.Fatalf("accept not recorded: token=%q acceptor=%d", repo.accepted, repo.acceptor)
	}
}

func TestAcceptOrgInvite_RefusesAnExpiredInvitation(t *testing.T) {
	repo := newFakeOrgRepo()
	org := int64(7)
	past := time.Now().Add(-time.Hour)
	repo.byToken["tok_old"] = invite.Invite{
		ID: "inv_2", Email: "a@b.com", Status: invite.StatusApproved,
		InviteToken: "tok_old", ExpiresAt: &past, OrganizationID: &org,
	}

	_, err := orgSvc(t, repo).AcceptOrgInvite(context.Background(), "tok_old", "a@b.com", 1)

	if !errors.Is(err, invite.ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	if repo.accepted != "" {
		t.Fatalf("an expired token must not be consumed")
	}
}

func TestAcceptOrgInvite_RefusesAConsumedInvitation(t *testing.T) {
	repo := newFakeOrgRepo()
	org := int64(7)
	used := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	repo.byToken["tok_used"] = invite.Invite{
		ID: "inv_3", Email: "a@b.com", Status: invite.StatusUsed,
		InviteToken: "tok_used", ExpiresAt: &future, UsedAt: &used, OrganizationID: &org,
	}

	_, err := orgSvc(t, repo).AcceptOrgInvite(context.Background(), "tok_used", "a@b.com", 1)

	if !errors.Is(err, invite.ErrAlreadyUsed) {
		t.Fatalf("err = %v, want ErrAlreadyUsed", err)
	}
}

// A platform access request has no organization on it. Redeeming one through
// the organization path would be a membership grant nobody authorized.
func TestAcceptOrgInvite_RefusesAPlatformAccessRequest(t *testing.T) {
	repo := newFakeOrgRepo()
	future := time.Now().Add(time.Hour)
	repo.byToken["tok_platform"] = invite.Invite{
		ID: "inv_4", Email: "a@b.com", Status: invite.StatusApproved,
		InviteToken: "tok_platform", ExpiresAt: &future, // no OrganizationID
	}

	_, err := orgSvc(t, repo).AcceptOrgInvite(context.Background(), "tok_platform", "a@b.com", 1)

	if !errors.Is(err, invite.ErrNotOrgInvite) {
		t.Fatalf("err = %v, want ErrNotOrgInvite", err)
	}
	if repo.accepted != "" {
		t.Fatalf("a platform access request must not be consumed as an org invitation")
	}
}
