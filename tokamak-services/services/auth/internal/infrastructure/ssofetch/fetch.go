// Package ssofetch reads an identity provider's OIDC discovery document or
// SAML metadata on behalf of an organization admin, and checks the URLs the
// provider asks Keycloak to call later.
//
// The URL comes from a tenant, so fetching it is a server-side request on
// their behalf. Every connection is made only to a public address: the check
// runs on the address actually dialed (so a name that resolves differently on
// the second lookup cannot slip through) and again on every redirect. Hosts an
// operator lists in SSO_ALLOWED_PRIVATE_HOSTS are exempt, for identity
// providers on a private network (and the local stack's Keycloak).
package ssofetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	maxDocumentBytes = 1 << 20
	fetchTimeout     = 15 * time.Second
	maxRedirects     = 3
)

// ErrBlocked marks a destination the guard refuses.
var ErrBlocked = errors.New("destination not allowed")

// Guard decides which destinations identity-provider traffic may reach.
type Guard struct {
	allowed  map[string]bool
	resolver *net.Resolver
}

// NewGuard builds a guard; allowedPrivateHosts is a comma-separated host list.
func NewGuard(allowedPrivateHosts string) *Guard {
	g := &Guard{allowed: map[string]bool{}, resolver: net.DefaultResolver}
	for _, h := range strings.Split(allowedPrivateHosts, ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			g.allowed[h] = true
		}
	}
	return g
}

func (g *Guard) hostAllowed(host string) bool {
	return g.allowed[strings.ToLower(strings.TrimSuffix(host, "."))]
}

// publicAddr reports whether addr is a globally routable unicast address.
func publicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, p := range []string{"100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "0.0.0.0/8", "240.0.0.0/4", "64:ff9b::/96"} {
		if netip.MustParsePrefix(p).Contains(addr) {
			return false
		}
	}
	return true
}

// CheckURL validates a URL the provider configuration will make Keycloak
// call: https (http only for an allowed host), and a host whose every
// resolved address is public unless it is allowed.
func (g *Guard) CheckURL(ctx context.Context, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: %q is not an absolute URL", ErrBlocked, raw)
	}
	host := u.Hostname()
	if g.hostAllowed(host) {
		if u.Scheme != "https" && u.Scheme != "http" {
			return fmt.Errorf("%w: %s must use http(s)", ErrBlocked, raw)
		}
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%w: %s must use https", ErrBlocked, raw)
	}
	addrs, err := g.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("%w: %s does not resolve", ErrBlocked, host)
	}
	for _, a := range addrs {
		if !publicAddr(a) {
			return fmt.Errorf("%w: %s resolves to a non-public address", ErrBlocked, host)
		}
	}
	return nil
}

// dialContext connects to address, a host:port as the transport asks for it
// (no proxy is configured), refusing a private address unless that host is
// one the operator allowed. The exemption follows each connection's own host,
// so a redirect is dialed under its own target's rules, and the check runs on
// the address actually dialed.
func (g *Guard) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	allowPrivate := g.hostAllowed(host)
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ip, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrBlocked, address)
		}
		if !publicAddr(addr) && !allowPrivate {
			return fmt.Errorf("%w: %s is not a public address", ErrBlocked, address)
		}
		return nil
	}}
	return dialer.DialContext(ctx, network, address)
}

// Fetch downloads a provider document from rawURL under the guard.
func (g *Guard) Fetch(ctx context.Context, rawURL string) ([]byte, error) {
	if err := g.CheckURL(ctx, rawURL); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: fetchTimeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           g.dialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrBlocked)
			}
			return g.CheckURL(req.Context(), req.URL.String())
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, application/samlmetadata+xml, application/xml, text/xml")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metadata URL answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxDocumentBytes {
		return nil, fmt.Errorf("metadata document is larger than %d bytes", maxDocumentBytes)
	}
	return body, nil
}
