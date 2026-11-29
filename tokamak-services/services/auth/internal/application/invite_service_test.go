package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/invite"
)

// fakeInviteRepo implements InviteRepository for service-level tests. Only the
// methods exercised here carry behavior; the rest satisfy the interface.
type fakeInviteRepo struct {
	approved    bool
	approvedErr error
	gotEmail    string

	ensuredEmail    string
	ensuredReviewer int64
	ensureErr       error
}

func (f *fakeInviteRepo) HasApprovedInvite(_ context.Context, email string) (bool, error) {
	f.gotEmail = email
	return f.approved, f.approvedErr
}

func (f *fakeInviteRepo) CreateInvite(context.Context, invite.Invite) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) FindInviteByID(context.Context, string) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) FindInviteByToken(context.Context, string) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) ListInvites(context.Context, invite.Status) ([]invite.Invite, error) {
	return nil, nil
}
func (f *fakeInviteRepo) ApproveInvite(context.Context, string, string, time.Time, int64, string) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) RejectInvite(context.Context, string, int64, string) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) MarkInviteUsed(context.Context, string) (invite.Invite, error) {
	return invite.Invite{}, nil
}
func (f *fakeInviteRepo) SoftDeleteInvite(context.Context, string) error { return nil }
func (f *fakeInviteRepo) CountPendingInvites(context.Context) (int64, error) {
	return 0, nil
}
func (f *fakeInviteRepo) EnsureApprovedInvite(_ context.Context, id, email string, reviewerID int64) (invite.Invite, error) {
	f.ensuredEmail = email
	f.ensuredReviewer = reviewerID
	if f.ensureErr != nil {
		return invite.Invite{}, f.ensureErr
	}
	return invite.Invite{ID: id, Email: email, Status: invite.StatusApproved}, nil
}

func TestInviteService_HasApprovedInvite(t *testing.T) {
	repo := &fakeInviteRepo{approved: true}
	svc := NewInviteService(repo)

	ok, err := svc.HasApprovedInvite(context.Background(), "user@gmail.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected approved=true")
	}
	if repo.gotEmail != "user@gmail.com" {
		t.Fatalf("repo got email %q", repo.gotEmail)
	}

	repo.approved = false
	if ok, _ := svc.HasApprovedInvite(context.Background(), "x@gmail.com"); ok {
		t.Fatal("expected approved=false")
	}

	repo.approvedErr = errors.New("db down")
	if _, err := svc.HasApprovedInvite(context.Background(), "x@gmail.com"); err == nil {
		t.Fatal("expected error to propagate")
	}
}

func TestInviteService_EnsureApproved(t *testing.T) {
	repo := &fakeInviteRepo{}
	svc := NewInviteService(repo)

	row, err := svc.EnsureApproved(context.Background(), "  User@Gmail.com ", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if row.Status != invite.StatusApproved {
		t.Fatalf("expected approved, got %q", row.Status)
	}
	if repo.ensuredEmail != "user@gmail.com" {
		t.Fatalf("expected normalized email, got %q", repo.ensuredEmail)
	}
	if repo.ensuredReviewer != 42 {
		t.Fatalf("expected reviewer 42, got %d", repo.ensuredReviewer)
	}

	// Invalid email is rejected before the repo is touched.
	repo.ensuredEmail = ""
	if _, err := svc.EnsureApproved(context.Background(), "not-an-email", 1); err == nil {
		t.Fatal("expected invalid-email error")
	}
	if repo.ensuredEmail != "" {
		t.Fatal("repo must not be called for an invalid email")
	}

	var nilSvc *InviteService
	if _, err := nilSvc.EnsureApproved(context.Background(), "x@gmail.com", 1); err == nil {
		t.Fatal("expected error for nil service")
	}
}

func TestInviteService_HasApprovedInvite_NotInitialized(t *testing.T) {
	var svc *InviteService
	if _, err := svc.HasApprovedInvite(context.Background(), "x@gmail.com"); err == nil {
		t.Fatal("expected error for nil service")
	}
	if _, err := (&InviteService{}).HasApprovedInvite(context.Background(), "x@gmail.com"); err == nil {
		t.Fatal("expected error for service with nil repo")
	}
}
