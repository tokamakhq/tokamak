package ssofetch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fc00::1": false, "::ffff:127.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestCheckURL(t *testing.T) {
	g := NewGuard(" Keycloak ,idp.internal")
	ctx := context.Background()
	for _, raw := range []string{"http://keycloak:8080/realms/x/protocol/saml/descriptor", "https://idp.internal/md"} {
		if err := g.CheckURL(ctx, raw); err != nil {
			t.Errorf("allowed host %s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"http://example.com/md",           // public but not https
		"https://127.0.0.1/md",            // loopback literal
		"https://169.254.169.254/latest/", // metadata service
		"https://localhost/md",            // resolves to loopback
		"ftp://keycloak/md",               // allowed host, wrong scheme
		"not a url",
	} {
		if err := g.CheckURL(ctx, raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: err = %v, want ErrBlocked", raw, err)
		}
	}
}

func TestFetchRefusesLoopbackAndItsRedirects(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("secret")) }))
	defer inner.Close()
	if _, err := NewGuard("").Fetch(context.Background(), inner.URL); !errors.Is(err, ErrBlocked) {
		t.Fatalf("loopback fetch: %v", err)
	}
	// An allowed host may be fetched over http on a private address...
	g := NewGuard("127.0.0.1")
	body, err := g.Fetch(context.Background(), inner.URL)
	if err != nil || string(body) != "secret" {
		t.Fatalf("allowed fetch: %q %v", body, err)
	}
	// ...but its redirect to a host that is not allowed is refused.
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://localhost:1/private", http.StatusFound)
	}))
	defer redirect.Close()
	if _, err := g.Fetch(context.Background(), redirect.URL); !errors.Is(err, ErrBlocked) {
		t.Fatalf("redirect to a non-allowed private host: %v", err)
	}
}

// The private-host exemption belongs to the host being dialed, not to the URL
// a fetch started from: a redirect hop is dialed under its own host's rules.
func TestDialExemptionFollowsTheDialedHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx := context.Background()
	g := NewGuard("127.0.0.1")
	if c, err := g.dialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port)); err != nil {
		t.Fatalf("allowed host: %v", err)
	} else {
		_ = c.Close()
	}
	// localhost resolves to the same private address but was not allowed.
	if _, err := g.dialContext(ctx, "tcp", net.JoinHostPort("localhost", port)); !errors.Is(err, ErrBlocked) {
		t.Fatalf("non-allowed host dialing a private address: %v", err)
	}
	if c, err := NewGuard("localhost").dialContext(ctx, "tcp", net.JoinHostPort("localhost", port)); err != nil {
		t.Fatalf("allowed private host reached after a redirect: %v", err)
	} else {
		_ = c.Close()
	}
}
