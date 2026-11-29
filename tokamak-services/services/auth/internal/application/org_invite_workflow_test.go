package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/invite"
)

func (f *fakeOrgInviteRepo) FindOrgInviteByID(_ context.Context, orgID int64, id string) (invite.Invite, error) {
	for _, row := range f.byToken {
		if row.ID == id && row.OrganizationID != nil && *row.OrganizationID == orgID {
			return row, nil
		}
	}
	return invite.Invite{}, invite.ErrNotFound
}
func (f *fakeOrgInviteRepo) UpdateOrgInviteTeams(ctx context.Context, orgID int64, id string, ids []int64) (invite.Invite, error) {
	row, err := f.FindOrgInviteByID(ctx, orgID, id)
	if err != nil {
		return row, err
	}
	row.TeamIDs = append([]int64{}, ids...)
	f.byToken[row.InviteToken] = row
	return row, nil
}
func (f *fakeOrgInviteRepo) ClaimOrgInviteDelivery(ctx context.Context, orgID int64, id string) (invite.Invite, bool, error) {
	row, err := f.FindOrgInviteByID(ctx, orgID, id)
	if err != nil {
		return row, false, err
	}
	if row.DeliveryStatus == "pending" || row.DeliveryStatus == "delivered" {
		return row, false, nil
	}
	row.DeliveryStatus = "pending"
	row.DeliveryAttempts++
	f.byToken[row.InviteToken] = row
	return row, true, nil
}
func (f *fakeOrgInviteRepo) RecordOrgInviteDelivery(ctx context.Context, orgID int64, id string, attempt int, delivered bool) (invite.Invite, error) {
	row, err := f.FindOrgInviteByID(ctx, orgID, id)
	if err != nil {
		return row, err
	}
	if row.DeliveryAttempts == attempt {
		row.DeliveryStatus = "failed"
		if delivered {
			row.DeliveryStatus = "delivered"
		}
		f.byToken[row.InviteToken] = row
	}
	return row, nil
}
func (f *fakeOrgInviteRepo) CompleteOrgInviteAcceptance(ctx context.Context, token string, userID int64) error {
	row, err := f.FindOrgInviteByToken(ctx, token)
	if err != nil {
		return err
	}
	if row.AcceptedByUserID == nil || *row.AcceptedByUserID != userID {
		return invite.ErrWrongRecipient
	}
	now := time.Now()
	row.AcceptanceCompletedAt = &now
	f.byToken[token] = row
	return nil
}

type inviteSenderFake struct {
	calls  int
	tokens []string
	fail   bool
}

func (f *inviteSenderFake) SendInvitation(_ context.Context, row invite.Invite) error {
	f.calls++
	f.tokens = append(f.tokens, row.InviteToken)
	if f.fail {
		return errors.New("local SMTP failure")
	}
	return nil
}

func TestOrgInviteDeliveryFailureRetainsInvitationAndRetriesSameToken(t *testing.T) {
	repo := newFakeOrgRepo()
	svc := orgSvc(t, repo)
	sender := &inviteSenderFake{fail: true}
	svc.SetEmailSender(sender)
	created, err := svc.CreateOrgInvite(context.Background(), invite.CreateOrgInviteInput{
		Email: "recipient@example.invalid", OrganizationID: 7, OrganizationName: "Atlas", TeamIDs: []int64{11},
	})
	if err != nil || created.DeliveryStatus != "failed" || created.InviteToken == "" || len(created.TeamIDs) != 1 {
		t.Fatalf("creation lost after delivery failure: %+v, %v", created, err)
	}
	sender.fail = false
	delivered, err := svc.DeliverOrgInvite(context.Background(), 7, created.ID)
	if err != nil || delivered.DeliveryStatus != "delivered" || delivered.DeliveryAttempts != 2 {
		t.Fatalf("retry: %+v, %v", delivered, err)
	}
	if sender.tokens[0] != sender.tokens[1] {
		t.Fatal("retry minted a different credential")
	}
	if _, err := svc.DeliverOrgInvite(context.Background(), 7, created.ID); err != nil || sender.calls != 2 {
		t.Fatal("completed delivery was sent again")
	}
	if _, err := svc.DeliverOrgInvite(context.Background(), 9, created.ID); !errors.Is(err, invite.ErrNotFound) {
		t.Fatal("delivery accepted another organization's invitation")
	}
}

func TestOrgInviteRecoveryIsBoundToOriginalRecipientIdentity(t *testing.T) {
	repo := newFakeOrgRepo()
	token := seedLiveInvite(repo, "recipient@example.invalid")
	row := repo.byToken[token]
	by, now := int64(5), time.Now()
	row.Status, row.UsedAt, row.AcceptedByUserID = invite.StatusUsed, &now, &by
	repo.byToken[token] = row
	svc := orgSvc(t, repo)
	if _, err := svc.AcceptOrgInvite(context.Background(), token, row.Email, 6); !errors.Is(err, invite.ErrAlreadyUsed) {
		t.Fatal("same email on a different identity reused a consumed grant")
	}
	if _, err := svc.AcceptOrgInvite(context.Background(), token, row.Email, 5); err != nil {
		t.Fatal(err)
	}
	if err := svc.CompleteOrgInviteAcceptance(context.Background(), token, 5); err != nil {
		t.Fatal(err)
	}
	completed, err := svc.AcceptOrgInvite(context.Background(), token, row.Email, 5)
	if err != nil || completed.AcceptanceCompletedAt == nil {
		t.Fatal("retry lost completion marker")
	}
	if _, err := svc.UpdateOrgInviteTeams(context.Background(), 7, row.ID, []int64{9}); !errors.Is(err, invite.ErrAlreadyUsed) {
		t.Fatal("consumed invitation teams changed")
	}
}

func TestPendingInviteTeamsRequireScopedExistingInvitationAndValidIDs(t *testing.T) {
	repo := newFakeOrgRepo()
	token := seedLiveInvite(repo, "recipient@example.invalid")
	svc := orgSvc(t, repo)
	for _, ids := range [][]int64{{0}, {1, 1}, {-1}} {
		if _, err := svc.UpdateOrgInviteTeams(context.Background(), 7, "inv_1", ids); !errors.Is(err, invite.ErrInvalidTeams) {
			t.Fatal("invalid team selection accepted")
		}
	}
	if _, err := svc.UpdateOrgInviteTeams(context.Background(), 9, "inv_1", []int64{2}); !errors.Is(err, invite.ErrNotFound) {
		t.Fatal("cross-org selection accepted")
	}
	if _, err := svc.UpdateOrgInviteTeams(context.Background(), 7, "inv_1", []int64{2}); err != nil {
		t.Fatal(err)
	}
	if len(repo.byToken[token].TeamIDs) != 1 {
		t.Fatal("selection not persisted")
	}
}
