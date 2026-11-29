package websearch

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Request bounds that hold whatever the provider.
const (
	MaxQueryChars   = 2000
	MaxDomains      = 20
	MaxFetchURLLen  = 8192
	maxDomainLength = 253
)

var domainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// NormalizeDomain checks one include/exclude domain and returns it lower-case.
// It takes a bare host ("github.com"), optionally with a leading "*." or a
// path ("github.com/janhq"); a scheme is stripped. Anything else is refused.
func NormalizeDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	d = strings.TrimSuffix(d, "/")
	if d == "" {
		return "", fmt.Errorf("a domain must not be empty")
	}
	host, path, _ := strings.Cut(d, "/")
	host = strings.TrimPrefix(host, "*.")
	if len(host) > maxDomainLength || !strings.Contains(host, ".") {
		return "", fmt.Errorf("%q is not a domain name", raw)
	}
	for _, label := range strings.Split(host, ".") {
		if !domainLabel.MatchString(label) {
			return "", fmt.Errorf("%q is not a domain name", raw)
		}
	}
	if strings.ContainsAny(path, " \t\"'") {
		return "", fmt.Errorf("%q is not a domain name", raw)
	}
	if path != "" {
		return host + "/" + path, nil
	}
	return host, nil
}

// ParseDate reads a published_after / published_before value: a date
// (2026-01-31) or an RFC 3339 time. The result is in UTC.
func ParseDate(raw string) (time.Time, error) {
	v := strings.TrimSpace(raw)
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("%q is not a date (use YYYY-MM-DD or RFC 3339)", raw)
}

// blockedHostSuffixes are names that only mean something inside a network.
var blockedHostSuffixes = []string{".local", ".localhost", ".internal", ".intranet", ".lan", ".home.arpa", ".svc", ".cluster.local"}

// ValidateFetchURL checks a fetch target before any lookup: an absolute HTTP
// or HTTPS URL with a public-looking host and no credentials. The DNS half of
// the check is HostGuard's.
func ValidateFetchURL(raw string) (*url.URL, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, fmt.Errorf("url is required")
	}
	if len(v) > MaxFetchURLLen {
		return nil, fmt.Errorf("url must be at most %d characters", MaxFetchURLLen)
	}
	u, err := url.Parse(v)
	if err != nil {
		return nil, fmt.Errorf("url is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("url must use http or https")
	}
	if u.User != nil {
		return nil, fmt.Errorf("url must not contain credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return nil, fmt.Errorf("url must name a host")
	}
	if host == "localhost" || !strings.Contains(host, ".") && net.ParseIP(host) == nil {
		return nil, fmt.Errorf("url must name a public host")
	}
	for _, suffix := range blockedHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return nil, fmt.Errorf("url must name a public host")
		}
	}
	if ip := net.ParseIP(host); ip != nil && !IsPublicIP(ip) {
		return nil, fmt.Errorf("url must name a public host")
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return nil, fmt.Errorf("url must use the default port")
	}
	return u, nil
}

// cgnat is RFC 6598 shared address space, which net.IP.IsPrivate omits.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// IsPublicIP reports whether ip is a globally routable unicast address.
func IsPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if cgnat.Contains(v4) || v4[0] == 0 || v4.Equal(net.IPv4bcast) {
			return false
		}
	}
	return true
}
