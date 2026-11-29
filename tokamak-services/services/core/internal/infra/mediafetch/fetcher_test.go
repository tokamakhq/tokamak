package mediafetch

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/contract/utils/platformerrors"
)

type failingTransport func(*http.Request) (*http.Response, error)

func (f failingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("sensitive-media-canary") }
func (failingBody) Close() error             { return nil }

func TestFetchOperationalErrorsAreTypedAndSanitized(t *testing.T) {
	for _, test := range []struct {
		name      string
		transport failingTransport
	}{
		{name: "network", transport: func(*http.Request) (*http.Response, error) { return nil, errors.New("sensitive-media-canary") }},
		{name: "timeout", transport: func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
		{name: "upstream", transport: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("sensitive-media-canary"))}, nil
		}},
		{name: "read", transport: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: failingBody{}}, nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fetcher := New(time.Second)
			fetcher.client.Transport = test.transport
			_, err := fetcher.Fetch(context.Background(), "https://example.invalid/?token=sensitive-media-canary", 16)
			assertFetchError(t, err, platformerrors.ErrorTypeExternal)
			if strings.Contains(err.Error(), "sensitive-media-canary") {
				t.Fatal("remote input or cause leaked")
			}
		})
	}
}

func assertFetchError(t *testing.T, err error, kind platformerrors.ErrorType) {
	t.Helper()
	var failure *platformerrors.PlatformError
	if !errors.As(err, &failure) || failure.Type != kind {
		t.Fatalf("error %v, want %s", err, kind)
	}
	if _, err := uuid.Parse(failure.UUID); err != nil {
		t.Fatalf("error has no UUID: %v", failure)
	}
}

func TestPublicConnectionRejectsPrivateDestinations(t *testing.T) {
	for _, address := range []string{"192.0.2.1:80", "198.51.100.1:80", "203.0.113.1:80", "[2001:db8::1]:80", "[2001::1]:80"} {
		if err := publicConnection("tcp", address, nil); err == nil {
			t.Errorf("accepted reserved %s", address)
		}
	}
	for _, address := range []string{"127.0.0.1:80", "10.0.0.1:80", "172.16.0.1:80", "192.168.1.1:80", "169.254.169.254:80", "[::1]:80", "[::ffff:127.0.0.1]:80", "[fc00::1]:80", "[fe80::1]:80", "[64:ff9b::a9fe:a9fe]:80", "[2002:7f00:1::]:80", "100.64.0.1:80"} {
		if err := publicConnection("tcp", address, nil); err == nil {
			t.Errorf("accepted %s", address)
		}
	}
	if err := publicConnection("tcp", "8.8.8.8:443", nil); err != nil {
		t.Fatal(err)
	}
}

func TestFetchRefusesLoopbackAndEnvironmentProxy(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { hits++; io.WriteString(writer, "private") }))
	defer server.Close()
	t.Setenv("HTTP_PROXY", server.URL)
	fetcher := New(time.Second)
	for _, target := range []string{server.URL, strings.Replace(server.URL, "127.0.0.1", "localhost", 1), "file:///etc/passwd", "http://user:password@example.com"} {
		_, err := fetcher.Fetch(context.Background(), target, 16)
		assertFetchError(t, err, platformerrors.ErrorTypeValidation)
	}
	if hits != 0 {
		t.Fatal("private destination was contacted")
	}
	if fetcher.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("environment proxy enabled")
	}
}

func TestFetchRedirectsAndSizeLimits(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		targetHits++
		io.WriteString(writer, "secret")
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/gzip" {
			writer.Header().Set("Content-Encoding", "gzip")
			compressed := gzip.NewWriter(writer)
			_, _ = io.WriteString(compressed, strings.Repeat("x", 4096))
			_ = compressed.Close()
			return
		}
		if request.URL.Path == "/redirect" {
			http.Redirect(writer, request, target.URL, http.StatusTemporaryRedirect)
			return
		}
		io.WriteString(writer, "fixture")
	}))
	defer server.Close()
	fetcher := New(time.Second)
	transport := fetcher.client.Transport.(*http.Transport)
	transport.DialContext = (&net.Dialer{Timeout: time.Second}).DialContext
	_, err := fetcher.Fetch(context.Background(), server.URL+"/redirect", 16)
	assertFetchError(t, err, platformerrors.ErrorTypeValidation)
	if targetHits != 0 {
		t.Fatal("redirect destination contacted")
	}
	_, err = fetcher.Fetch(context.Background(), server.URL, 3)
	assertFetchError(t, err, platformerrors.ErrorTypeValidation)
	_, err = fetcher.Fetch(context.Background(), server.URL+"/gzip", 256)
	assertFetchError(t, err, platformerrors.ErrorTypeValidation)
	data, err := fetcher.Fetch(context.Background(), server.URL, 7)
	if err != nil || string(data) != "fixture" {
		t.Fatalf("valid fixture: %q %v", data, err)
	}
}
