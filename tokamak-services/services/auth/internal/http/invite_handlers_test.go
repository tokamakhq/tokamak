package httpapi

import (
	"testing"
)

func TestPublicInviteTokenFromPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
		ok   bool
	}{
		{"/api/auth/invites/tok_abc", "tok_abc", true},
		{"/auth/invites/tok_xyz", "tok_xyz", true},
		{"/api/auth/invites/tok_abc/", "tok_abc", true},
		{"/api/auth/invites/request", "", false},
		{"/api/auth/invites/use", "", false},
		{"/api/auth/invites", "", false},
		{"/api/auth/invites/tok/abc", "", false},
	} {
		got, ok := publicInviteTokenFromPath(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("publicInviteTokenFromPath(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAdminInviteIDFromPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		id   string
		sub  string
		ok   bool
	}{
		{"/api/auth/admin/invites/inv_1", "inv_1", "", true},
		{"/api/auth/admin/invites/inv_1/approve", "inv_1", "approve", true},
		{"/api/auth/admin/invites/inv_1/reject", "inv_1", "reject", true},
		{"/auth/admin/invites/inv_2/approve", "inv_2", "approve", true},
		{"/api/auth/admin/invites/pending-count", "", "", false},
		{"/api/auth/admin/invites/inv_1/delete", "", "", false},
		{"/api/auth/admin/invites/", "", "", false},
	} {
		id, sub, ok := adminInviteIDFromPath(tc.path)
		if id != tc.id || sub != tc.sub || ok != tc.ok {
			t.Fatalf("adminInviteIDFromPath(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.path, id, sub, ok, tc.id, tc.sub, tc.ok)
		}
	}
}
