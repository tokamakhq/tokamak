package main

import (
	"strings"
	"testing"

	"tokamak/auth/internal/domain/servicetoken"
)

func TestExistingServiceTokenMustMatchTheRequestedGrant(t *testing.T) {
	existing := servicetoken.Token{ServiceName: "tokamak-core", Audience: "tokamak-auth", Scopes: []string{"provider:write", "provider:read"}}

	if err := matchExistingServiceToken(existing, " tokamak-core ", "tokamak-auth", []string{"provider:read", "provider:write", "provider:read"}); err != nil {
		t.Fatalf("same grant in another order, with a duplicate, is a match: %v", err)
	}
	for name, tc := range map[string]struct {
		service, audience string
		scopes            []string
	}{
		"narrower scopes": {"tokamak-core", "tokamak-auth", []string{"provider:read"}},
		"broader scopes":  {"tokamak-core", "tokamak-auth", []string{"provider:read", "provider:write", "admin"}},
		"other service":   {"tokamak-billing", "tokamak-auth", []string{"provider:read", "provider:write"}},
		"other audience":  {"tokamak-core", "tokamak-core", []string{"provider:read", "provider:write"}},
	} {
		err := matchExistingServiceToken(existing, tc.service, tc.audience, tc.scopes)
		if err == nil || !strings.Contains(err.Error(), "supply a new token") {
			t.Errorf("%s: a mismatched grant must be refused with guidance: %v", name, err)
		}
	}
}

func TestUsageDocumentsTheBootstrapFlag(t *testing.T) {
	if u := usage().Error(); !strings.Contains(u, "bootstrap-admin") || !strings.Contains(u, "bootstrap-status") || !strings.Contains(u, "install-status") || !strings.Contains(u, "claim-keyring") || !strings.Contains(u, "check-keyring") || !strings.Contains(u, "migrate-and-claim") {
		t.Fatal("usage must document every subcommand")
	}
}
