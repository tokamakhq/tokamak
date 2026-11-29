package postgres

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tokamak/auth/internal/domain/invite"
)

func TestOrgInvitationDeliveryLeaseAndRecipientRecovery(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, store, "invitation-workflow", false)
	user := mustUser(t, store, "invite-recipient", "recipient@example.invalid")
	expires := time.Now().Add(time.Hour)
	created, err := store.CreateOrgInvite(ctx, invite.Invite{
		ID: "inv_workflow", Email: "recipient@example.invalid", InviteToken: "workflow-fixture-token",
		OrganizationID: &orgID, RoleName: invite.RoleMember, ExpiresAt: &expires, TeamIDs: []int64{11, 12},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(created.TeamIDs) != 2 || created.DeliveryStatus != "not_configured" {
		t.Fatal("invitation fields did not round trip")
	}
	if _, err := store.FindOrgInviteByID(ctx, orgID+999, created.ID); !errors.Is(err, invite.ErrNotFound) {
		t.Fatal("cross-org invitation visible")
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimed, err := store.ClaimOrgInviteDelivery(ctx, orgID, created.ID)
			if err != nil {
				t.Error(err)
			}
			if claimed {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("delivery leases granted: %d", winners.Load())
	}
	if _, err := store.RecordOrgInviteDelivery(ctx, orgID, created.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	retried, claimed, err := store.ClaimOrgInviteDelivery(ctx, orgID, created.ID)
	if err != nil || !claimed || retried.DeliveryAttempts != 2 {
		t.Fatalf("retry claim: %+v %v", retried, err)
	}
	stale, err := store.RecordOrgInviteDelivery(ctx, orgID, created.ID, 1, true)
	if err != nil || stale.DeliveryStatus != "pending" {
		t.Fatal("stale delivery overwrote newer attempt")
	}
	if _, err := store.RecordOrgInviteDelivery(ctx, orgID, created.ID, 2, true); err != nil {
		t.Fatal(err)
	}
	accepted, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID)
	if err != nil || accepted.AcceptedByUserID == nil || *accepted.AcceptedByUserID != user.ID {
		t.Fatalf("acceptance identity: %+v %v", accepted, err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID); err != nil {
		t.Fatalf("same-recipient recovery failed: %v", err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID+1); !errors.Is(err, invite.ErrAlreadyUsed) {
		t.Fatal("different identity recovered token")
	}
	if err := store.CompleteOrgInviteAcceptance(ctx, created.InviteToken, user.ID); err != nil {
		t.Fatal(err)
	}
	completed, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID)
	if err != nil || completed.AcceptanceCompletedAt == nil {
		t.Fatal("completed retry lost its terminal marker")
	}
	if _, err := store.UpdateOrgInviteTeams(ctx, orgID, created.ID, []int64{13}); !errors.Is(err, invite.ErrAlreadyUsed) {
		t.Fatal("consumed teams were edited")
	}
	if err := store.RevokeOrgInvite(ctx, orgID, created.ID); !errors.Is(err, invite.ErrNotFound) {
		t.Fatal("completed invitation revoked")
	}
}

func TestOrgInvitationExpiryIsCheckedAtomicallyAtConsumption(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, store, "invitation-expiry", false)
	user := mustUser(t, store, "expired-recipient", "expired@example.invalid")
	past := time.Now().Add(-time.Minute)
	created, err := store.CreateOrgInvite(ctx, invite.Invite{ID: "inv_expired", Email: "expired@example.invalid", InviteToken: "expired-fixture-token", OrganizationID: &orgID, RoleName: invite.RoleMember, ExpiresAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID); !errors.Is(err, invite.ErrExpired) {
		t.Fatalf("expired token accepted: %v", err)
	}
}

func TestInterruptedInvitationCanBeRevokedToStopRecovery(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, store, "invitation-cancel-recovery", false)
	user := mustUser(t, store, "cancel-recipient", "cancel@example.invalid")
	row, err := store.CreateOrgInvite(ctx, invite.Invite{ID: "inv_cancel", Email: "cancel@example.invalid", InviteToken: "cancel-fixture-token", OrganizationID: &orgID, RoleName: invite.RoleMember})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, row.InviteToken, user.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeOrgInvite(ctx, orgID, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, row.InviteToken, user.ID); !errors.Is(err, invite.ErrNotFound) {
		t.Fatalf("revoked recovery accepted: %v", err)
	}
	if err := store.CompleteOrgInviteAcceptance(ctx, row.InviteToken, user.ID); !errors.Is(err, invite.ErrNotFound) {
		t.Fatalf("revoked recovery completed: %v", err)
	}
}

func TestDuplicatePendingOrgInvitationAndReinviteAfterConsumption(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, store, "duplicate-invitation", false)
	user := mustUser(t, store, "duplicate-recipient", "duplicate@example.invalid")
	row := invite.Invite{ID: "inv_duplicate_first", Email: "duplicate@example.invalid", InviteToken: "duplicate-first-token", OrganizationID: &orgID, RoleName: invite.RoleMember}
	created, err := store.CreateOrgInvite(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	row.ID, row.InviteToken, row.Email = "inv_duplicate_next", "duplicate-next-token", "DUPLICATE@example.invalid"
	if _, err := store.CreateOrgInvite(ctx, row); !errors.Is(err, invite.ErrAlreadyExists) {
		t.Fatalf("duplicate pending invitation was not refused: %v", err)
	}
	if _, err := store.MarkOrgInviteAccepted(ctx, created.InviteToken, user.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteOrgInviteAcceptance(ctx, created.InviteToken, user.ID); err != nil {
		t.Fatal(err)
	}
	next, err := store.CreateOrgInvite(ctx, row)
	if err != nil || next.InviteToken == created.InviteToken || next.AcceptedByUserID != nil {
		t.Fatalf("reinvite must receive a fresh unconsumed credential: %v", err)
	}
	old, err := store.FindOrgInviteByToken(ctx, created.InviteToken)
	if err != nil || old.AcceptanceCompletedAt == nil {
		t.Fatal("reinvite changed completed invitation history")
	}
}
