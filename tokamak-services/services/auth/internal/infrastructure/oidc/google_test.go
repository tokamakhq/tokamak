package oidc

import (
	"testing"
	"time"
)

func TestGoogleRequiresVerifiedWorkspaceIdentity(t *testing.T) {
	google := Google{clientID: "test-client", domain: "example.com"}
	valid := Claims{
		Email: "admin@example.com", HostedDomain: "example.com", EmailVerified: true,
		Subject: "google-subject", Nonce: "request-nonce", Audience: []string{"test-client"},
		ExpiresAt: time.Now().Add(time.Hour), IssuedAt: time.Now(),
	}
	got, err := google.identity(valid, "request-nonce")
	if err != nil || got.Email != valid.Email || got.Subject != valid.Subject {
		t.Fatalf("eligible identity rejected: %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Claims)
	}{
		{"consumer account", func(c *Claims) { c.HostedDomain = "" }},
		{"other workspace", func(c *Claims) { c.HostedDomain = "other.example" }},
		{"lookalike address", func(c *Claims) { c.Email = "admin@example.com.example" }},
		{"unverified address", func(c *Claims) { c.EmailVerified = false }},
		{"different challenge", func(c *Claims) { c.Nonce = "other-nonce" }},
		{"different audience", func(c *Claims) { c.Audience = []string{"other-client"} }},
		{"different authorized party", func(c *Claims) { c.AuthorizedParty = "other-client" }},
		{"missing expiry", func(c *Claims) { c.ExpiresAt = time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := valid
			tc.change(&claims)
			if _, err := google.identity(claims, "request-nonce"); err == nil {
				t.Fatal("ineligible Google identity accepted")
			}
		})
	}
}
