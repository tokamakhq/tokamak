package websearch

import (
	"context"
	"fmt"
	"net"
	"time"

	domain "tokamak/core/internal/domain/websearch"
)

// DNSHostGuard implements domain.HostGuard by resolving the host and
// refusing it when any address it resolves to is not public. The provider
// resolves the name again on its side; this check exists so that a fetch
// cannot name an internal host and learn from the answer whether it exists.
type DNSHostGuard struct {
	Resolver *net.Resolver
}

// NewHostGuard is the DI constructor.
func NewHostGuard() *DNSHostGuard { return &DNSHostGuard{Resolver: net.DefaultResolver} }

// CheckHost implements domain.HostGuard.
func (g *DNSHostGuard) CheckHost(ctx context.Context, host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if !domain.IsPublicIP(ip) {
			return fmt.Errorf("url must name a public host")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := g.Resolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("the url's host could not be resolved")
	}
	for _, a := range addrs {
		if !domain.IsPublicIP(a.IP) {
			return fmt.Errorf("url must name a public host")
		}
	}
	return nil
}
