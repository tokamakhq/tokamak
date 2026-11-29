package server

import (
	"reflect"
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

func TestPrincipalType(t *testing.T) {
	cases := []struct {
		in   string
		want pkgdelegation.PrincipalType
	}{
		{"api_key", pkgdelegation.PrincipalAPIKey},
		{"APIKEY", pkgdelegation.PrincipalAPIKey},
		{" apikey ", pkgdelegation.PrincipalAPIKey},
		{"service", pkgdelegation.PrincipalService},
		{"Service", pkgdelegation.PrincipalService},
		{"jwt", pkgdelegation.PrincipalUser},
		{"", pkgdelegation.PrincipalUser},
		{"oidc", pkgdelegation.PrincipalUser},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got := principalType(c.in)
			if got != c.want {
				t.Fatalf("principalType(%q) = %q want %q", c.in, got, c.want)
			}
		})
	}
}

func TestDelegationPermissions_PrefersResponsePermissionsArray(t *testing.T) {
	req := contract.AuthorizationCheckRequest{Permission: "req.perm"}
	resp := contract.AuthorizationCheckResponse{
		Permissions: []string{"a", "", "b", "  ", "c"},
		Permission:  "resp.single",
	}
	got := delegationPermissions(req, resp)
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDelegationPermissions_FallsBackToResponsePermissionSingle(t *testing.T) {
	req := contract.AuthorizationCheckRequest{Permission: "req.perm"}
	resp := contract.AuthorizationCheckResponse{Permission: "resp.single"}
	got := delegationPermissions(req, resp)
	if !reflect.DeepEqual(got, []string{"resp.single"}) {
		t.Fatalf("got %v", got)
	}
}

func TestDelegationPermissions_FallsBackToRequestPermission(t *testing.T) {
	req := contract.AuthorizationCheckRequest{Permission: "req.perm"}
	resp := contract.AuthorizationCheckResponse{}
	got := delegationPermissions(req, resp)
	if !reflect.DeepEqual(got, []string{"req.perm"}) {
		t.Fatalf("got %v", got)
	}
}

func TestDelegationPermissions_DefaultAuthenticated(t *testing.T) {
	got := delegationPermissions(
		contract.AuthorizationCheckRequest{},
		contract.AuthorizationCheckResponse{},
	)
	if !reflect.DeepEqual(got, []string{permissionAuthenticated}) {
		t.Fatalf("got %v want default", got)
	}
}

func TestCompactNonEmpty(t *testing.T) {
	got := compactNonEmpty([]string{"", "  ", "a", "b ", " c"})
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestIsReadMethod(t *testing.T) {
	for _, m := range []string{"GET", "head", " options ", "Get"} {
		if !isReadMethod(m) {
			t.Fatalf("expected %q to be read method", m)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", ""} {
		if isReadMethod(m) {
			t.Fatalf("expected %q to NOT be read method", m)
		}
	}
}
