package httpapi

import (
	"testing"

	"tokamak/auth/internal/domain/servicetoken"
)

func TestServiceTokenIDFromPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
		ok   bool
	}{
		{"/api/auth/service-tokens/abc", "abc", true},
		{"/auth/service-tokens/abc", "abc", true},
		{"/api/auth/service-tokens/abc/", "abc", true},
		{"/api/auth/service-tokens", "", false},
		{"/api/auth/service-tokens/", "", false},
		{"/api/auth/service-tokens/validate", "", false},
		{"/api/auth/service-tokens/abc/def", "", false},
	} {
		got, ok := serviceTokenIDFromPath(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("serviceTokenIDFromPath(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

func TestServiceTokenHasScope(t *testing.T) {
	token := servicetoken.Token{Scopes: []string{"read", " api_keys:system:issue "}}
	if !serviceTokenHasScope(token, "api_keys:system:issue") {
		t.Fatal("expected exact scope to be accepted")
	}
	if serviceTokenHasScope(token, "admin") {
		t.Fatal("expected missing scope to be rejected")
	}
	if !serviceTokenHasScope(servicetoken.Token{Scopes: []string{"*"}}, "admin") {
		t.Fatal("expected wildcard scope to be accepted")
	}
}
