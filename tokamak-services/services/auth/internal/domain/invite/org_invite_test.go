package invite

import (
	"errors"
	"testing"
	"time"
)

func TestRole_OwnerIsNotInvitable(t *testing.T) {
	// Ownership moves only through auth's atomic transfer, which promotes and
	// demotes inside one transaction so the owner floor is never momentarily
	// empty. An invitation that could mint a second owner would defeat that.
	if Role("owner").IsValid() {
		t.Fatalf("owner must not be an invitable role")
	}
	for _, r := range []Role{RoleAdmin, RoleBillingAdmin, RoleMember} {
		if !r.IsValid() {
			t.Fatalf("%q must be invitable", r)
		}
	}
	if Role("").IsValid() || Role("superuser").IsValid() {
		t.Fatalf("unknown roles must not validate")
	}
}

func TestCreateOrgInviteInput_Validate(t *testing.T) {
	cases := []struct {
		name    string
		in      CreateOrgInviteInput
		wantErr error
		wantRol Role
	}{
		{
			name:    "normalises the address and defaults the role",
			in:      CreateOrgInviteInput{Email: "  Person@Example.COM ", OrganizationID: 7},
			wantRol: RoleMember,
		},
		{
			name:    "keeps an explicit role",
			in:      CreateOrgInviteInput{Email: "a@b.com", OrganizationID: 7, Role: RoleAdmin},
			wantRol: RoleAdmin,
		},
		{
			name:    "rejects owner",
			in:      CreateOrgInviteInput{Email: "a@b.com", OrganizationID: 7, Role: Role("owner")},
			wantErr: ErrInvalidRole,
		},
		{
			name:    "rejects a missing organization",
			in:      CreateOrgInviteInput{Email: "a@b.com"},
			wantErr: ErrInvalidOrg,
		},
		{
			name:    "rejects a bad address",
			in:      CreateOrgInviteInput{Email: "not-an-email", OrganizationID: 7},
			wantErr: ErrInvalidEmail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			err := in.Validate()
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if in.Role != tc.wantRol {
				t.Fatalf("role = %q, want %q", in.Role, tc.wantRol)
			}
			if in.Email != "person@example.com" && tc.name == "normalises the address and defaults the role" {
				t.Fatalf("email = %q, want it lowercased and trimmed", in.Email)
			}
		})
	}
}

func TestInvite_IsOrganizationInvite(t *testing.T) {
	var platformRequest Invite
	if platformRequest.IsOrganizationInvite() {
		t.Fatalf("a platform access request must not read as an org invitation")
	}
	zero := int64(0)
	if (Invite{OrganizationID: &zero}).IsOrganizationInvite() {
		t.Fatalf("organization 0 is not an organization")
	}
	seven := int64(7)
	if !(Invite{OrganizationID: &seven}).IsOrganizationInvite() {
		t.Fatalf("organization 7 must read as an org invitation")
	}
}

func TestDefaultExpiry_IsBounded(t *testing.T) {
	// The token is a bearer credential; an unbounded one would be a standing
	// key to the organization.
	if DefaultExpiry <= 0 || DefaultExpiry > 30*24*time.Hour {
		t.Fatalf("DefaultExpiry = %v, want a bounded window", DefaultExpiry)
	}
}
