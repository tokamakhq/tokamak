package application

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/sso"
	"tokamak/auth/internal/infrastructure/keycloakdir"
)

type ssoMemStore struct {
	byOrg   map[int64]*sso.Connection
	history map[string][]string
	saveErr error
}

func (m *ssoMemStore) GetSSOConnectionByOrganization(_ context.Context, org int64) (*sso.Connection, error) {
	if c, ok := m.byOrg[org]; ok {
		cp := *c
		return &cp, nil
	}
	return nil, nil
}
func (m *ssoMemStore) GetSSOConnectionByAlias(_ context.Context, alias string) (*sso.Connection, error) {
	for _, c := range m.byOrg {
		if c.Alias == alias {
			return c, nil
		}
	}
	return nil, nil
}
func (m *ssoMemStore) GetSSOConnectionByDomain(_ context.Context, d string) (*sso.Connection, error) {
	for _, c := range m.byOrg {
		if c.HasDomain(d) {
			return c, nil
		}
	}
	return nil, nil
}
func (m *ssoMemStore) SaveSSOConnection(ctx context.Context, c *sso.Connection) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	cp := *c
	m.byOrg[c.OrganizationID] = &cp
	return m.RecordSSOAliasDomains(ctx, c.Alias, c.Domains)
}
func (m *ssoMemStore) RecordSSOAliasDomains(_ context.Context, alias string, domains []string) error {
	if m.history == nil {
		m.history = map[string][]string{}
	}
	for _, d := range domains {
		if !slices.Contains(m.history[alias], d) {
			m.history[alias] = append(m.history[alias], d)
		}
	}
	return nil
}
func (m *ssoMemStore) DeleteSSOConnection(_ context.Context, org int64) error {
	delete(m.byOrg, org)
	return nil
}
func (m *ssoMemStore) AnySSOProvenance(context.Context) (bool, error) {
	return len(m.history) > 0, nil
}
func (m *ssoMemStore) SSOAliasDomains(_ context.Context, alias string) ([]string, error) {
	return m.history[alias], nil
}
func (m *ssoMemStore) RemoveSSODomain(_ context.Context, org int64, d string) error {
	c := m.byOrg[org]
	var keep []string
	for _, x := range c.Domains {
		if x != d {
			keep = append(keep, x)
		}
	}
	c.Domains = keep
	if len(keep) == 0 {
		c.Enabled = false
	}
	return nil
}

type fakeKeycloak struct {
	links     map[string][]string
	linkErr   error
	origin    map[string]string
	profile   *keycloakdir.UserProfileAttribute
	idps      map[string]keycloakdir.IdentityProvider
	mappers   []keycloakdir.IdentityProviderMapper
	claim     int
	importErr error
}

func (f *fakeKeycloak) ImportProviderDocument(_ context.Context, providerID string, document []byte) (map[string]string, error) {
	if f.importErr != nil {
		return nil, f.importErr
	}
	base := string(document)
	if providerID == "saml" {
		return map[string]string{"singleSignOnServiceUrl": base + "/sso", "metadataDescriptorUrl": base}, nil
	}
	return map[string]string{"authorizationUrl": base + "/auth", "tokenUrl": base + "/token"}, nil
}

// fakeFetcher returns the URL as the document, and refuses any URL on a
// blocked host.
type fakeFetcher struct{ blocked string }

func (f fakeFetcher) Fetch(ctx context.Context, raw string) ([]byte, error) {
	if err := f.CheckURL(ctx, raw); err != nil {
		return nil, err
	}
	return []byte(raw), nil
}
func (f fakeFetcher) CheckURL(_ context.Context, raw string) error {
	if f.blocked != "" && strings.Contains(raw, f.blocked) {
		return errors.New("blocked destination")
	}
	return nil
}
func (f *fakeKeycloak) GetIdentityProvider(_ context.Context, alias string) (*keycloakdir.IdentityProvider, error) {
	if idp, ok := f.idps[alias]; ok {
		return &idp, nil
	}
	return nil, nil
}
func (f *fakeKeycloak) SaveIdentityProvider(_ context.Context, idp keycloakdir.IdentityProvider) error {
	if existing, ok := f.idps[idp.Alias]; ok && existing.ProviderID != idp.ProviderID {
		return errors.New("keycloak keeps the provider type on update")
	}
	if idp.Config["clientSecret"] == "" && idp.ProviderID == "oidc" {
		return errors.New("blank secret written")
	}
	stored := idp
	if stored.Config["clientSecret"] != "" {
		stored.Config = map[string]string{}
		for k, v := range idp.Config {
			stored.Config[k] = v
		}
		stored.Config["clientSecret"] = "**********"
	}
	f.idps[idp.Alias] = stored
	return nil
}
func (f *fakeKeycloak) DeleteIdentityProvider(_ context.Context, alias string) error {
	delete(f.idps, alias)
	return nil
}
func (f *fakeKeycloak) EnsureIdentityProviderMapper(_ context.Context, m keycloakdir.IdentityProviderMapper) error {
	f.mappers = append(f.mappers, m)
	return nil
}
func (f *fakeKeycloak) EnsureIdentityProviderClaim(context.Context) error { f.claim++; return nil }
func (f *fakeKeycloak) FederatedIdentities(_ context.Context, userID string) ([]string, error) {
	return f.links[userID], f.linkErr
}
func (f *fakeKeycloak) UserAttribute(_ context.Context, userID, name string) ([]string, error) {
	if name != sso.ProvenanceAttribute || f.origin[userID] == "" {
		return nil, f.linkErr
	}
	return []string{f.origin[userID]}, f.linkErr
}
func (f *fakeKeycloak) UserProfileAttribute(context.Context, string) (*keycloakdir.UserProfileAttribute, error) {
	return f.profile, nil
}

// declaredProvenance is the user-profile declaration Save requires.
func declaredProvenance() *keycloakdir.UserProfileAttribute {
	a := &keycloakdir.UserProfileAttribute{Name: sso.ProvenanceAttribute}
	a.Permissions.View = []string{"admin"}
	a.Permissions.Edit = []string{"admin"}
	return a
}

func TestSSOServiceSaveOIDCThenSAML(t *testing.T) {
	ctx := context.Background()
	store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}}
	kc := &fakeKeycloak{profile: declaredProvenance(), idps: map[string]keycloakdir.IdentityProvider{}}
	svc := NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak/")

	in := SSOInput{Protocol: "OIDC", MetadataURL: "https://idp.acme.test/.well-known/openid-configuration", ClientID: "tokamak",
		Domains: []string{" ACME.test ", "acme.test"}, Enabled: true}
	if _, err := svc.Save(ctx, 7, in); !errors.Is(err, sso.ErrInvalid) || !strings.Contains(err.Error(), "client secret") {
		t.Fatalf("new OIDC without secret: %v", err)
	}
	in.ClientSecret = "s3cret"
	conn, err := svc.Save(ctx, 7, in)
	if err != nil {
		t.Fatal(err)
	}
	if conn.Alias != "tokamak-org-7" || len(conn.Domains) != 1 || conn.Domains[0] != "acme.test" || conn.DisplayName != "Single sign-on" {
		t.Fatalf("conn = %+v", conn)
	}
	idp := kc.idps["tokamak-org-7"]
	if !idp.TrustEmail || !idp.HideOnLogin || idp.Config["clientId"] != "tokamak" || idp.Config["pkceEnabled"] != "true" || kc.claim != 1 {
		t.Fatalf("keycloak idp = %+v claim=%d", idp, kc.claim)
	}

	// Editing without re-entering the secret keeps Keycloak's stored one.
	in.ClientSecret, in.Enforced = "", true
	if _, err := svc.Save(ctx, 7, in); err != nil {
		t.Fatalf("edit without secret: %v", err)
	}
	if kc.idps["tokamak-org-7"].Config["clientSecret"] != "**********" {
		t.Fatalf("secret not preserved: %+v", kc.idps["tokamak-org-7"].Config)
	}

	// Another org cannot take the domain.
	if _, err := svc.Save(ctx, 8, SSOInput{Protocol: "saml", MetadataURL: "https://idp.other.test/md", Domains: []string{"acme.test"}, Enabled: true}); !errors.Is(err, sso.ErrDomainTaken) {
		t.Fatalf("taken domain: %v", err)
	}
	// SAML gets attribute mappers, and every provider the provenance stamp.
	kc.mappers = nil
	if _, err := svc.Save(ctx, 8, SSOInput{Protocol: "saml", MetadataURL: "https://idp.other.test/md", Domains: []string{"other.test"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if len(kc.mappers) != 4 || kc.idps["tokamak-org-8"].Config["principalType"] != "SUBJECT" {
		t.Fatalf("saml mappers = %+v", kc.mappers)
	}

	// Switching protocol replaces the Keycloak provider (its type cannot change).
	if _, err := svc.Save(ctx, 8, SSOInput{Protocol: "oidc", MetadataURL: "https://idp.other.test/oidc", ClientID: "c", ClientSecret: "s", Domains: []string{"other.test"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if kc.idps["tokamak-org-8"].ProviderID != "oidc" {
		t.Fatalf("protocol switch kept provider type %q", kc.idps["tokamak-org-8"].ProviderID)
	}
	if _, err := svc.Save(ctx, 8, SSOInput{Protocol: "saml", MetadataURL: "https://idp.other.test/md", Domains: []string{"other.test"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	sp := svc.ServiceProvider(8)
	if sp.ACSURL != "http://kc.test/realms/tokamak/broker/tokamak-org-8/endpoint" || sp.MetadataURL != sp.ACSURL+"/descriptor" || sp.EntityID != "http://kc.test/realms/tokamak" {
		t.Fatalf("service provider = %+v", sp)
	}

	// Discovery and policy.
	if c, _ := svc.Discover(ctx, "bob@ACME.test"); c == nil || c.Alias != "tokamak-org-7" {
		t.Fatalf("discover = %+v", c)
	}
	if err := svc.CheckLogin(ctx, "bob@acme.test", "google"); !errors.Is(err, sso.ErrRequired) {
		t.Fatalf("enforced google login: %v", err)
	}

	// Losing the last domain disables the connection in Keycloak as well.
	if err := svc.RemoveDomain(ctx, 8, "other.test"); err != nil {
		t.Fatal(err)
	}
	if kc.idps["tokamak-org-8"].Enabled {
		t.Fatal("keycloak provider still enabled after last domain removed")
	}
	if err := svc.Delete(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, ok := kc.idps["tokamak-org-7"]; ok {
		t.Fatal("keycloak provider left behind")
	}
}

func TestSSOServiceMetadataFailureWritesNothing(t *testing.T) {
	store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}}
	kc := &fakeKeycloak{profile: declaredProvenance(), idps: map[string]keycloakdir.IdentityProvider{}, importErr: errors.New("connection refused")}
	svc := NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak")
	_, err := svc.Save(context.Background(), 7, SSOInput{Protocol: "saml", MetadataURL: "https://idp.acme.test/md", Domains: []string{"acme.test"}, Enabled: true})
	if !errors.Is(err, sso.ErrProvider) || len(kc.idps) != 0 || len(store.byOrg) != 0 {
		t.Fatalf("err=%v idps=%d rows=%d", err, len(kc.idps), len(store.byOrg))
	}
}

func TestSSOServiceRefusesInternalDestinations(t *testing.T) {
	ctx := context.Background()
	store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}}
	kc := &fakeKeycloak{profile: declaredProvenance(), idps: map[string]keycloakdir.IdentityProvider{}}
	svc := NewSSOService(store, kc, fakeFetcher{blocked: "169.254.169.254"}, "http://kc.test/realms/tokamak")
	// The metadata URL itself.
	if _, err := svc.Save(ctx, 7, SSOInput{Protocol: "saml", MetadataURL: "https://169.254.169.254/latest", Domains: []string{"acme.test"}, Enabled: true}); !errors.Is(err, sso.ErrProvider) {
		t.Fatalf("internal metadata URL: %v", err)
	}
	// A public document whose token endpoint points inside.
	svc = NewSSOService(store, kc, fakeFetcher{blocked: "/token"}, "http://kc.test/realms/tokamak")
	if _, err := svc.Save(ctx, 7, SSOInput{Protocol: "oidc", MetadataURL: "https://idp.acme.test/x", ClientID: "c", ClientSecret: "s", Domains: []string{"acme.test"}, Enabled: true}); !errors.Is(err, sso.ErrInvalid) {
		t.Fatalf("internal token endpoint: %v", err)
	}
	if len(kc.idps) != 0 || len(store.byOrg) != 0 {
		t.Fatalf("refused saves wrote state: idps=%d rows=%d", len(kc.idps), len(store.byOrg))
	}
	// SAML: Keycloak is told never to re-fetch metadata on its own.
	svc = NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak")
	if _, err := svc.Save(ctx, 8, SSOInput{Protocol: "saml", MetadataURL: "https://idp.other.test/md", Domains: []string{"other.test"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	cfg := kc.idps["tokamak-org-8"].Config
	if _, ok := cfg["metadataDescriptorUrl"]; ok || cfg["useMetadataDescriptorUrl"] != "false" ||
		cfg["backchannelSupported"] != "false" || cfg["artifactBindingResponse"] != "false" {
		t.Fatalf("server-side provider calls left on: %+v", cfg)
	}
}

func TestSSOServiceCheckAccountProvenance(t *testing.T) {
	ctx := context.Background()
	store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}}
	kc := &fakeKeycloak{profile: declaredProvenance(), idps: map[string]keycloakdir.IdentityProvider{},
		links: map[string][]string{"kc-mallory": {"tokamak-org-7"}}, origin: map[string]string{"kc-mallory": "tokamak-org-7"}}
	svc := NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak")
	// No connection has ever existed: no Keycloak call, nothing refused.
	kc.linkErr = errors.New("must not be called")
	if err := svc.CheckAccountProvenance(ctx, "kc-mallory", "mallory@victim.test"); err != nil {
		t.Fatalf("without connections: %v", err)
	}
	kc.linkErr = nil
	if _, err := svc.Save(ctx, 7, SSOInput{Protocol: "saml", MetadataURL: "https://idp.acme.test/md", Domains: []string{"acme.test"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	var stamped bool
	for _, m := range kc.mappers {
		if m.IdentityProviderMapper == "hardcoded-attribute-idp-mapper" && m.Config["attribute"] == sso.ProvenanceAttribute &&
			m.Config["attribute.value"] == "tokamak-org-7" && m.Config["syncMode"] == "IMPORT" {
			stamped = true
		}
	}
	if !stamped {
		t.Fatalf("no provenance mapper: %+v", kc.mappers)
	}
	// An account the org provider created for a foreign address, now signing
	// in with a password (no identity_provider claim): refused.
	if err := svc.CheckAccountProvenance(ctx, "kc-mallory", "mallory@victim.test"); !errors.Is(err, sso.ErrDomainMismatch) {
		t.Fatalf("foreign address on an org-linked account: %v", err)
	}
	// Unlinked, and the connection deleted: the account's origin still holds.
	delete(kc.links, "kc-mallory")
	if err := svc.Delete(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckAccountProvenance(ctx, "kc-mallory", "mallory@victim.test"); !errors.Is(err, sso.ErrDomainMismatch) {
		t.Fatalf("foreign address after unlink and delete: %v", err)
	}
	if err := svc.CheckAccountProvenance(ctx, "kc-alice", "alice@acme.test"); err != nil {
		t.Fatalf("unlinked account: %v", err)
	}
	// Keycloak unavailable: refuse rather than trust.
	kc.linkErr = errors.New("keycloak down")
	if err := svc.CheckAccountProvenance(ctx, "kc-new", "new@acme.test"); !errors.Is(err, sso.ErrProvider) {
		t.Fatalf("keycloak outage: %v", err)
	}
}

func TestSSOServiceSaveNeedsProvenanceAttribute(t *testing.T) {
	ctx := context.Background()
	in := SSOInput{Protocol: "saml", MetadataURL: "https://idp.acme.test/md", Domains: []string{"acme.test"}, Enabled: true}
	userEditable := declaredProvenance()
	userEditable.Permissions.Edit = []string{"admin", "user"}
	for name, profile := range map[string]*keycloakdir.UserProfileAttribute{"undeclared": nil, "user-editable": userEditable} {
		store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}}
		kc := &fakeKeycloak{profile: profile, idps: map[string]keycloakdir.IdentityProvider{}}
		svc := NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak")
		if _, err := svc.Save(ctx, 7, in); !errors.Is(err, sso.ErrProvider) {
			t.Errorf("%s: err = %v, want ErrProvider", name, err)
		}
		if len(kc.idps) != 0 || len(store.byOrg) != 0 {
			t.Errorf("%s: wrote a provider or connection anyway", name)
		}
	}
}

// A first save that dies after Keycloak has the provider but before the policy
// is written must still leave history behind, or the orphan provider's
// accounts would skip the provenance check entirely.
func TestSSOServiceCanceledFirstSaveKeepsProvenance(t *testing.T) {
	ctx := context.Background()
	store := &ssoMemStore{byOrg: map[int64]*sso.Connection{}, saveErr: context.Canceled}
	kc := &fakeKeycloak{profile: declaredProvenance(), idps: map[string]keycloakdir.IdentityProvider{},
		origin: map[string]string{"kc-mallory": "tokamak-org-7"}}
	svc := NewSSOService(store, kc, fakeFetcher{}, "http://kc.test/realms/tokamak")
	if _, err := svc.Save(ctx, 7, SSOInput{Protocol: "saml", MetadataURL: "https://idp.acme.test/md", Domains: []string{"acme.test"}, Enabled: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("save: %v", err)
	}
	if _, ok := kc.idps["tokamak-org-7"]; !ok {
		t.Fatal("test premise: the canceled save should leave the provider behind")
	}
	if c, _ := store.GetSSOConnectionByOrganization(ctx, 7); c != nil {
		t.Fatalf("policy written: %+v", c)
	}
	if err := svc.CheckAccountProvenance(ctx, "kc-mallory", "mallory@victim.test"); !errors.Is(err, sso.ErrDomainMismatch) {
		t.Fatalf("orphan provider's foreign account: %v", err)
	}
	if err := svc.CheckAccountProvenance(ctx, "kc-mallory", "mallory@acme.test"); err != nil {
		t.Fatalf("orphan provider's in-domain account: %v", err)
	}
}
