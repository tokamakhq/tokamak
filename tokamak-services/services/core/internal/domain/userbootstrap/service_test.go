package userbootstrap

import (
	"context"
	"testing"
	"tokamak/core/internal/domain/organization"
)

type forbiddenEnrollmentStore struct{ organization.Store }

func (forbiddenEnrollmentStore) ListOrganizations(context.Context, bool) ([]organization.Organization, error) {
	panic("unverified or ineligible user reached enrollment")
}

func TestMaterializeRequiresBothVerificationAndEligibility(t *testing.T) {
	svc := NewService(organization.NewService(forbiddenEnrollmentStore{}, nil))
	for _, input := range []Input{
		{UserID: 7, Email: "raw@example.com"},
		{UserID: 7, Email: "verified@example.com", EmailVerified: true},
		{UserID: 7, Email: "raw@example.com", OnboardingEligible: true},
	} {
		result, err := svc.Materialize(context.Background(), input)
		if err != nil || result.OrgAutoEnrolled {
			t.Fatalf("unsafe enrollment: %+v %v", result, err)
		}
	}
}

// TestMaterializeIsBusinessOnly pins the post-RBAC-consolidation contract:
// the materializer performs business linking only (organization
// auto-enrollment) — it seeds no RBAC state and syncs nothing. The grants
// implied by the business writes travel through the auth-sync outbox the
// org service emits into, and the platform Member baseline is granted by
// auth at user creation.
func TestMaterializeIsBusinessOnly(t *testing.T) {
	svc := NewService(nil)

	result, err := svc.Materialize(context.Background(), Input{UserID: 42, Email: "x@example.com"})
	if err != nil {
		t.Fatalf("Materialize with nil collaborators must be a no-op, got %v", err)
	}
	if result.UserID != 42 {
		t.Fatalf("result.UserID = %d, want 42", result.UserID)
	}
	if result.OrgAutoEnrolled {
		t.Fatalf("nil collaborators must produce empty side effects: %+v", result)
	}
}

// TestMaterializeZeroUserNoOp keeps the guard for anonymous callers.
func TestMaterializeZeroUserNoOp(t *testing.T) {
	svc := NewService(nil)
	result, err := svc.Materialize(context.Background(), Input{UserID: 0, Email: "x@example.com"})
	if err != nil {
		t.Fatalf("Materialize(0) must not error: %v", err)
	}
	if result.UserID != 0 {
		t.Fatalf("result.UserID = %d, want 0", result.UserID)
	}
}
