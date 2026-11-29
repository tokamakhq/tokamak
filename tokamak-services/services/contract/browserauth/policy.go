// Package browserauth defines deployment-owned refresh-cookie policy. It is
// shared by startup validation and auth HTTP handling; request headers never
// decide whether a cookie is Secure or which origins are trusted.
package browserauth

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

type Policy struct {
	secure  bool
	origins map[string]struct{}
}

// Origins splits configured CSV while retaining empty entries for validation.
func Origins(raw string) []string {
	if raw == "" {
		return nil
	}
	values := strings.Split(raw, ",")
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	return values
}

func NewPolicy(secure bool, origins []string) (*Policy, error) {
	p := &Policy{secure: secure, origins: make(map[string]struct{}, len(origins))}
	if !secure && len(origins) == 0 {
		return nil, errors.New("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE: insecure cookies require explicit local HTTP browser origins")
	}
	for _, origin := range origins {
		u, ok := parseOrigin(origin)
		if !ok {
			return nil, errors.New("TOKAMAK_AUTH_BROWSER_ORIGINS: invalid origin (expected exact scheme://host[:port])")
		}
		if !secure && (u.Scheme != "http" || !loopbackHost(u.Hostname())) {
			return nil, errors.New("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE: insecure cookies are restricted to local HTTP browser origins")
		}
		p.origins[origin] = struct{}{}
	}
	return p, nil
}

// A nil policy is safe for disabled services and direct handler callers.
func (p *Policy) Secure() bool { return p == nil || p.secure }

// Allows requires exactly one serialized Origin, not null, lists, paths,
// wildcards or a host inferred from the request. Comparison is exact.
func (p *Policy) Allows(values []string) bool {
	if p == nil || len(values) != 1 {
		return false
	}
	if _, ok := parseOrigin(values[0]); !ok {
		return false
	}
	_, ok := p.origins[values[0]]
	return ok
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseOrigin(raw string) (*url.URL, bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n,\\?#%*") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Host == "" || u.Path != "" || u.Opaque != "" {
		return nil, false
	}
	host := u.Hostname()
	if host == "" || len(host) > 253 || strings.HasSuffix(u.Host, ":") {
		return nil, false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		if !strings.Contains(host, ":") || net.ParseIP(host) == nil {
			return nil, false
		}
	} else if strings.Contains(host, ":") {
		return nil, false
	}
	if net.ParseIP(host) == nil {
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return nil, false
			}
			for _, ch := range label {
				if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '-' {
					return nil, false
				}
			}
		}
	}
	if u.Scheme == "http" && !loopbackHost(host) {
		return nil, false
	}
	return u, true
}
