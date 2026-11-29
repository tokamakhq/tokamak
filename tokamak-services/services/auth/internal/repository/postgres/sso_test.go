package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"

	"tokamak/auth/internal/domain/sso"
)

func TestSSOConnectionStore(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	acme := &sso.Connection{PublicID: "sso_acme", OrganizationID: 7, Alias: sso.AliasFor(7), Protocol: sso.ProtocolOIDC,
		DisplayName: "Acme", MetadataURL: "https://idp.acme.test/.well-known/openid-configuration", ClientID: "tokamak",
		Domains: []string{"acme.test", "acme-corp.test"}, Enabled: true}
	if err := store.SaveSSOConnection(ctx, acme); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSSOConnectionByDomain(ctx, "acme-corp.test")
	if err != nil || got == nil || got.Alias != "tokamak-org-7" || len(got.Domains) != 2 || got.Domains[0] != "acme-corp.test" {
		t.Fatalf("by domain = %+v, %v", got, err)
	}
	if got, _ := store.GetSSOConnectionByAlias(ctx, "tokamak-org-7"); got == nil || got.OrganizationID != 7 {
		t.Fatalf("by alias = %+v", got)
	}
	if got, err := store.GetSSOConnectionByDomain(ctx, "nobody.test"); err != nil || got != nil {
		t.Fatalf("unknown domain = %+v, %v", got, err)
	}

	// Update in place: same row, new domain set, enforcement on.
	acme.Domains, acme.Enforced, acme.PublicID = []string{"acme.test"}, true, "sso_ignored_on_update"
	if err := store.SaveSSOConnection(ctx, acme); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetSSOConnectionByOrganization(ctx, 7)
	if got.PublicID != "sso_acme" || !got.Enforced || len(got.Domains) != 1 {
		t.Fatalf("after update = %+v", got)
	}
	if got, _ := store.GetSSOConnectionByDomain(ctx, "acme-corp.test"); got != nil {
		t.Fatalf("dropped domain still served: %+v", got)
	}

	// One domain, one connection.
	other := &sso.Connection{PublicID: "sso_other", OrganizationID: 8, Alias: sso.AliasFor(8), Protocol: sso.ProtocolSAML,
		DisplayName: "Other", MetadataURL: "https://idp.other.test/metadata", Domains: []string{"acme.test"}, Enabled: true}
	if err := store.SaveSSOConnection(ctx, other); !errors.Is(err, sso.ErrDomainTaken) {
		t.Fatalf("shared domain: %v", err)
	}
	if got, _ := store.GetSSOConnectionByOrganization(ctx, 8); got != nil {
		t.Fatalf("refused save left a row: %+v", got)
	}

	// The policy check against the real store.
	if err := sso.CheckLogin(ctx, store, "alice@acme.test", ""); !errors.Is(err, sso.ErrRequired) {
		t.Fatalf("enforced password sign-in: %v", err)
	}
	if err := sso.CheckLogin(ctx, store, "ceo@victim.test", "tokamak-org-7"); !errors.Is(err, sso.ErrDomainMismatch) {
		t.Fatalf("foreign assertion: %v", err)
	}
	if err := sso.CheckLogin(ctx, store, "alice@acme.test", "tokamak-org-7"); err != nil {
		t.Fatalf("own assertion: %v", err)
	}

	// Removing the last domain disables the connection.
	if err := store.RemoveSSODomain(ctx, 7, "acme.test"); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetSSOConnectionByOrganization(ctx, 7)
	if got == nil || got.Enabled || len(got.Domains) != 0 {
		t.Fatalf("after last domain removed = %+v", got)
	}
	if err := sso.CheckLogin(ctx, store, "alice@acme.test", ""); err != nil {
		t.Fatalf("disabled connection still enforces: %v", err)
	}
	if err := store.DeleteSSOConnection(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetSSOConnectionByOrganization(ctx, 7); got != nil {
		t.Fatalf("deleted = %+v", got)
	}
	// The alias keeps every domain it ever covered, after removal and deletion.
	if any, err := store.AnySSOProvenance(ctx); err != nil || !any {
		t.Fatalf("provenance after delete = %v, %v", any, err)
	}
	if hist, err := store.SSOAliasDomains(ctx, sso.AliasFor(7)); err != nil || !slices.Contains(hist, "acme.test") {
		t.Fatalf("alias history = %v, %v", hist, err)
	}
	if hist, _ := store.SSOAliasDomains(ctx, sso.AliasFor(99)); len(hist) != 0 {
		t.Fatalf("unknown alias history = %v", hist)
	}
	// History can be recorded ahead of any connection, and only grows.
	if err := store.RecordSSOAliasDomains(ctx, sso.AliasFor(99), []string{"pending.test", "pending.test"}); err != nil {
		t.Fatal(err)
	}
	if hist, _ := store.SSOAliasDomains(ctx, sso.AliasFor(99)); !slices.Equal(hist, []string{"pending.test"}) {
		t.Fatalf("recorded alias history = %v", hist)
	}
}
