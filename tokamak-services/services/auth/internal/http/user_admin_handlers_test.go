package httpapi

import (
	"reflect"
	"testing"
)

func TestInternalUserActionFromPath(t *testing.T) {
	for _, tc := range []struct {
		path       string
		wantID     int64
		wantAction string
		ok         bool
	}{
		{"/api/auth/internal/users/42/deactivate", 42, "deactivate", true},
		{"/auth/internal/users/42/deactivate", 42, "deactivate", true},
		{"/api/auth/internal/users/42/activate", 42, "activate", true},
		{"/api/auth/internal/users/42/activate/", 42, "activate", true},
		// The shared /internal/users/{id}/ prefix also carries system-key; the
		// parser returns it so the dispatcher can decline and let the api-key
		// route claim it.
		{"/api/auth/internal/users/42/system-key", 42, "system-key", true},
		{"/api/auth/internal/users/0/deactivate", 0, "", false},
		{"/api/auth/internal/users/nope/deactivate", 0, "", false},
		{"/api/auth/internal/users/42", 0, "", false},
		{"/api/auth/internal/users/42/roles/admin/x", 0, "", false},
		{"/api/auth/api-keys/42", 0, "", false},
	} {
		id, action, ok := internalUserActionFromPath(tc.path)
		if id != tc.wantID || action != tc.wantAction || ok != tc.ok {
			t.Fatalf("internalUserActionFromPath(%q) = (%d, %q, %v), want (%d, %q, %v)",
				tc.path, id, action, ok, tc.wantID, tc.wantAction, tc.ok)
		}
	}
}

func TestParseUserIDCSV(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []int64
	}{
		{"", nil},
		{"  ", nil},
		{"1,2,3", []int64{1, 2, 3}},
		{" 1 , 2 ,3 ", []int64{1, 2, 3}},
		{"1,bogus,0,-4,5", []int64{1, 5}},
	} {
		if got := parseUserIDCSV(tc.raw); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("parseUserIDCSV(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
