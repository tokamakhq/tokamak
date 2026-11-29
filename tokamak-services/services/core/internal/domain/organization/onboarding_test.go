package organization

import (
	"context"
	"testing"
	"time"
)

func TestEnrollmentMatchesAllSharedOrganizationsAndPreservesRoles(t *testing.T) {
	svc, store, mirror := newTestService()
	archived := time.Now()
	for _, org := range []*Organization{
		{ID: 10, AllowedEmailDomains: []string{"example.invalid"}},
		{ID: 11, AllowedEmailDomains: []string{"EXAMPLE.INVALID"}},
		{ID: 12, AllowedEmailDomains: []string{"example.invalid"}, IsPersonal: true},
		{ID: 13, AllowedEmailDomains: []string{"example.invalid"}, ArchivedAt: &archived},
		{ID: 14, AllowedEmailDomains: []string{"sub.example.invalid"}},
	} {
		store.orgs[org.ID] = org
	}
	store.members[mkey(10, 42)] = &Member{OrganizationID: 10, UserID: 42, Role: RoleAdmin}
	for _, email := range []string{"user@otherexample.invalid", "user@sub.example.invalid.evil", "user@@example.invalid", "@example.invalid"} {
		if added, err := svc.AutoEnrollIfAllowed(context.Background(), 42, email); err != nil || added {
			t.Fatalf("enrolled %q: %v", email, err)
		}
	}
	added, err := svc.AutoEnrollIfAllowed(context.Background(), 42, "User@Example.Invalid")
	if err != nil || !added {
		t.Fatalf("enrollment: %v %v", added, err)
	}
	if len(store.members) != 2 || store.members[mkey(10, 42)].Role != RoleAdmin || store.members[mkey(11, 42)].Role != RoleMember {
		t.Fatalf("members: %+v", store.members)
	}
	if added, err = svc.AutoEnrollIfAllowed(context.Background(), 42, "user@example.invalid"); err != nil || added {
		t.Fatalf("repeat: %v %v", added, err)
	}
	if mirror.members != 1 {
		t.Fatalf("outbox events=%d", mirror.members)
	}
}
