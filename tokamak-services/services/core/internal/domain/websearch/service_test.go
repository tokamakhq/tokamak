package websearch

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
)

type fakeSource struct {
	providers []*domainmodel.Provider
}

func (f fakeSource) FindAllActiveProvidersByCategory(_ context.Context, category domainmodel.ProviderCategory) ([]*domainmodel.Provider, error) {
	var out []*domainmodel.Provider
	for _, p := range f.providers {
		if p.Category == category && p.Active {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f fakeSource) DecryptProviderAPIKey(context.Context, *domainmodel.Provider) (string, error) {
	return "key", nil
}

type nopClient struct{}

func (nopClient) Search(context.Context, Endpoint, SearchRequest) (*SearchResponse, error) {
	return &SearchResponse{}, nil
}
func (nopClient) Fetch(context.Context, Endpoint, FetchRequest) (*FetchResponse, error) {
	return &FetchResponse{}, nil
}

type allClients struct{}

func (allClients) ClientFor(domainmodel.ProviderKind) (Client, bool) { return nopClient{}, true }

func provider(id string, kind domainmodel.ProviderKind, meta map[string]string) *domainmodel.Provider {
	m := map[string]string{
		domainmodel.MetadataWebSearchPricePer1KSearch: "1",
		domainmodel.MetadataWebSearchPricePer1KFetch:  "1",
	}
	if kind == domainmodel.ProviderSerper {
		delete(m, domainmodel.MetadataWebSearchPricePer1KFetch)
	}
	for k, v := range meta {
		m[k] = v
	}
	return &domainmodel.Provider{PublicID: id, Kind: kind, Category: domainmodel.ProviderCategoryWebSearch,
		Active: true, BaseURL: "https://example.test/", Metadata: m}
}

func TestSelect_DefaultPerCapability(t *testing.T) {
	svc := NewService(fakeSource{providers: []*domainmodel.Provider{
		provider("prov_exa", domainmodel.ProviderExa, map[string]string{domainmodel.MetadataWebSearchDefaultFetch: "true"}),
		provider("prov_ds", domainmodel.ProviderDeepSeekSearch, map[string]string{domainmodel.MetadataWebSearchDefaultSearch: "true"}),
	}}, allClients{})
	sel, err := svc.Select(context.Background(), domainmodel.WebCapabilitySearch, "")
	if err != nil || sel.PublicName() != "prov_ds" {
		t.Fatalf("the default search provider answers an unnamed search: %v %v", sel, err)
	}
	if sel.Endpoint.BaseURL != "https://example.test" {
		t.Fatalf("the base URL loses its trailing slash: %q", sel.Endpoint.BaseURL)
	}
	if got := sel.ModelKey(domainmodel.WebCapabilitySearch); got != "deepseek/web_search" {
		t.Fatalf("model key: %q", got)
	}
	sel, err = svc.Select(context.Background(), domainmodel.WebCapabilityFetch, "")
	if err != nil || sel.PublicName() != "prov_exa" {
		t.Fatalf("the default fetch provider answers an unnamed fetch: %v %v", sel, err)
	}
}

func TestSelect_NoDefaultIsUnavailable(t *testing.T) {
	svc := NewService(fakeSource{providers: []*domainmodel.Provider{provider("prov_exa", domainmodel.ProviderExa, nil)}}, allClients{})
	if _, err := svc.Select(context.Background(), domainmodel.WebCapabilitySearch, ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no default means unavailable, got %v", err)
	}
}

func TestSelect_ByIDAndByEngine(t *testing.T) {
	svc := NewService(fakeSource{providers: []*domainmodel.Provider{
		provider("prov_exa_fast", domainmodel.ProviderExa, map[string]string{domainmodel.MetadataWebSearchMode: "lite"}),
		provider("prov_exa_deep", domainmodel.ProviderExa, map[string]string{domainmodel.MetadataWebSearchMode: "deep"}),
		provider("prov_serper", domainmodel.ProviderSerper, nil),
	}}, allClients{})
	ctx := context.Background()

	sel, err := svc.Select(ctx, domainmodel.WebCapabilitySearch, "prov_exa_deep")
	if err != nil || sel.Settings.Mode != "deep" {
		t.Fatalf("a public id picks that provider and its mode: %v %v", sel, err)
	}
	sel, err = svc.Select(ctx, domainmodel.WebCapabilitySearch, "serper")
	if err != nil || sel.PublicName() != "prov_serper" {
		t.Fatalf("a unique engine name picks it: %v %v", sel, err)
	}
	var named *ProviderError
	if _, err := svc.Select(ctx, domainmodel.WebCapabilitySearch, "exa"); !errors.As(err, &named) ||
		!strings.Contains(named.Message, "prov_exa_deep") || !strings.Contains(named.Message, "prov_exa_fast") {
		t.Fatalf("an ambiguous engine name lists the ids: %v", err)
	}
	if _, err := svc.Select(ctx, domainmodel.WebCapabilityFetch, "serper"); !errors.As(err, &named) {
		t.Fatalf("Serper does not fetch by default, so naming it for a fetch is refused: %v", err)
	}
	if _, err := svc.Select(ctx, domainmodel.WebCapabilitySearch, "tavily"); !errors.As(err, &named) {
		t.Fatalf("an unknown name is refused: %v", err)
	}
}

func TestSelect_SkipsInactiveAndBrokenRows(t *testing.T) {
	inactive := provider("prov_off", domainmodel.ProviderDeepSeekSearch, map[string]string{domainmodel.MetadataWebSearchDefaultSearch: "true"})
	inactive.Active = false
	broken := provider("prov_broken", domainmodel.ProviderDeepSeekSearch, map[string]string{
		domainmodel.MetadataWebSearchDefaultSearch: "true", domainmodel.MetadataWebSearchPricePer1KSearch: "not-a-price"})
	svc := NewService(fakeSource{providers: []*domainmodel.Provider{inactive, broken}}, allClients{})
	if _, err := svc.Select(context.Background(), domainmodel.WebCapabilitySearch, ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an inactive or unpriceable provider is never served: %v", err)
	}
}

func TestNormalizeDomain(t *testing.T) {
	for in, want := range map[string]string{
		"GitHub.com": "github.com", "https://docs.exa.ai/": "docs.exa.ai", "*.example.org": "example.org",
		"github.com/janhq": "github.com/janhq",
	} {
		got, err := NormalizeDomain(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "localhost", "not a domain", "-bad.com", "a..b"} {
		if _, err := NormalizeDomain(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestParseDate(t *testing.T) {
	if d, err := ParseDate("2026-01-31"); err != nil || d.Format("2006-01-02") != "2026-01-31" {
		t.Fatalf("date: %v %v", d, err)
	}
	if _, err := ParseDate("2026-01-31T10:00:00+07:00"); err != nil {
		t.Fatalf("RFC 3339: %v", err)
	}
	if _, err := ParseDate("last week"); err == nil {
		t.Fatal("free text is refused")
	}
}

func TestValidateFetchURL(t *testing.T) {
	for _, ok := range []string{"https://example.com/a?b=c", "http://example.com", "https://8.8.8.8/x"} {
		if _, err := ValidateFetchURL(ok); err != nil {
			t.Errorf("%q should be allowed: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "ftp://example.com", "file:///etc/passwd", "https://user:pw@example.com", "https://localhost/",
		"http://127.0.0.1/", "http://10.0.0.5/", "http://169.254.169.254/latest/meta-data", "http://[::1]/",
		"http://100.64.1.1/", "http://intranet/", "http://core.tokamak.svc.cluster.local/", "http://printer.local/",
		"https://example.com:8443/", "https://" + strings.Repeat("a", MaxFetchURLLen) + ".com",
	} {
		if _, err := ValidateFetchURL(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestIsPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true, "127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false,
		"192.168.1.1": false, "169.254.169.254": false, "100.100.0.1": false, "0.0.0.0": false, "::1": false,
		"fd00::1": false, "fe80::1": false, "224.0.0.1": false,
	} {
		if got := IsPublicIP(net.ParseIP(ip)); got != want {
			t.Errorf("%s: got %v want %v", ip, got, want)
		}
	}
}
