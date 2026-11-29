package capturestore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/capture"
)

func TestGuardedControlRejectsNonPublicAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "169.254.169.254:80", "[::1]:443", "10.0.0.8:9000",
		"[fd00:ec2::254]:80", "100.64.1.1:443", "[::ffff:127.0.0.1]:443", "0.0.0.0:80"} {
		require.ErrorIs(t, GuardedControl("tcp", addr, nil), capture.ErrEndpointBlocked, addr)
	}
	for _, addr := range []string{"52.216.8.10:443", "[2600:1f18::1]:443"} {
		require.NoError(t, GuardedControl("tcp", addr, nil), addr)
	}
}

// fakeS3 answers every request with status and body.
func fakeS3(t *testing.T, status int, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGuardedClientRefusesLoopbackAtDialTime(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++ }))
	t.Cleanup(srv.Close)
	// Constructed directly, past the save-time endpoint check: the dial guard
	// alone must refuse (DNS rebinding reaches exactly this point).
	s, err := New(Config{Endpoint: srv.URL, Bucket: "org-capture", AccessKeyID: "k", SecretKey: "s", UsePathStyle: true,
		HTTPClient: GuardedHTTPClient()})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = s.Put(ctx, "probe", []byte("x"), "text/plain", "")
	require.ErrorIs(t, err, capture.ErrEndpointBlocked)
	require.Zero(t, hits, "the request never reached the server")
}

func TestFactoryEndpointRules(t *testing.T) {
	srv := fakeS3(t, http.StatusOK, "")
	d := capture.Destination{OrganizationID: 5, Bucket: "org-capture", Endpoint: srv.URL, PathStyle: true,
		AccessKeyID: "k", SecretAccessKey: "s"}

	_, err := NewFactory(nil, false).ForDestination(context.Background(), d)
	require.ErrorIs(t, err, capture.ErrInvalid, "a stored private endpoint is refused once the flag is off")

	store, err := NewFactory(nil, true).ForDestination(context.Background(), d)
	require.NoError(t, err, "CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS admits the local MinIO shape")
	require.NoError(t, store.Put(context.Background(), "probe", []byte("x"), "text/plain", ""),
		"and turns the dial guard off")
}

func TestDeleteMapsNotFound(t *testing.T) {
	srv := fakeS3(t, http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>gone</Message></Error>`)
	s, err := New(Config{Endpoint: srv.URL, Bucket: "b", AccessKeyID: "k", SecretKey: "s", UsePathStyle: true})
	require.NoError(t, err)
	err = s.Delete(context.Background(), "missing")
	require.ErrorIs(t, err, capture.ErrNotFound)

	denied := fakeS3(t, http.StatusForbidden, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>no</Message></Error>`)
	s, err = New(Config{Endpoint: denied.URL, Bucket: "b", AccessKeyID: "k", SecretKey: "s", UsePathStyle: true})
	require.NoError(t, err)
	err = s.Delete(context.Background(), "k")
	require.Error(t, err)
	require.False(t, errors.Is(err, capture.ErrNotFound))
	require.Equal(t, "AccessDenied", capture.ProbeErrorCode(err), "the S3 error code survives for the probe classification")
}

func TestMetadataControlAllowsPrivateButNotLinkLocal(t *testing.T) {
	require.NoError(t, MetadataControl("tcp", "10.0.0.7:9000", nil))
	require.NoError(t, MetadataControl("tcp", "127.0.0.1:9000", nil))
	require.ErrorIs(t, MetadataControl("tcp", "169.254.169.254:80", nil), capture.ErrEndpointBlocked)
	require.ErrorIs(t, MetadataControl("tcp", "[fe80::1]:80", nil), capture.ErrEndpointBlocked)
}
