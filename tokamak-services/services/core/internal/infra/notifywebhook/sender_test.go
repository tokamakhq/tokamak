package notifywebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDestinationRejectsSSRFAndSecretLeakShapes(t *testing.T) {
	for _, destination := range []string{
		"http://example.com", "https://127.0.0.1", "https://[::1]", "https://10.0.0.1", "https://169.254.169.254",
		"https://100.100.100.200", "https://[::ffff:127.0.0.1]", "https://localhost.", "https://user:pass@example.com",
		"https://example.com:8443", "https://example.com?token=secret", "https://example.com#secret", "https://example.com?",
		"https://[64:ff9b::7f00:1]", "https://[2002:7f00:1::]", "://bad",
	} {
		t.Run(destination, func(t *testing.T) { require.Error(t, New().Validate(destination)) })
	}
	for _, address := range []string{"0.0.0.0", "127.2.3.4", "172.16.1.1", "192.168.1.1", "100.64.0.1", "198.18.0.1", "224.0.0.1", "240.0.0.1", "::", "fe80::1", "fc00::1", "ff00::1", "2001:db8::1"} {
		require.False(t, publicIP(netip.MustParseAddr(address)), address)
	}
	require.True(t, publicIP(netip.MustParseAddr("1.1.1.1")))
	require.True(t, publicIP(netip.MustParseAddr("2606:4700:4700::1111")))
	require.NoError(t, New().Validate("https://webhook.example.com:443/receive"))
	connection, err := publicDial(context.Background(), "tcp", "localhost:443")
	require.Error(t, err)
	require.Nil(t, connection)
}

func TestSignedWebhookLocalTLSReceiverAndRetries(t *testing.T) {
	secret := strings.Repeat("synthetic-signing-key", 2)
	payload := []byte(`{"type":"budget.threshold","used":"0.123456789012"}`)
	timestamps := []string{}
	ids := []string{}
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)
		require.Equal(t, payload, body)
		require.Equal(t, http.MethodPost, request.Method)
		require.Empty(t, request.Header.Get("Authorization"))
		id, timestamp := request.Header.Get("Webhook-Id"), request.Header.Get("Webhook-Timestamp")
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = io.WriteString(mac, id+"."+timestamp+".")
		_, _ = mac.Write(body)
		require.Equal(t, "v1="+hex.EncodeToString(mac.Sum(nil)), request.Header.Get("Webhook-Signature"))
		ids = append(ids, id)
		timestamps = append(timestamps, timestamp)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	sender := localSender(receiver)
	for _, now := range []time.Time{time.Unix(1800000000, 0), time.Unix(1800000060, 0)} {
		require.NoError(t, sender.Send(context.Background(), "https://webhook.example.com/receive", secret, "event-123", payload, now))
	}
	require.Equal(t, []string{"event-123", "event-123"}, ids)
	require.Equal(t, []string{"1800000000", "1800000060"}, timestamps)
}

func localSender(receiver *httptest.Server) *Sender {
	sender := New()
	transport := receiver.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, receiver.Listener.Addr().String())
	}
	sender.client.Transport = transport
	return sender
}

func TestRedirectsFailuresAndCancellationDoNotLeak(t *testing.T) {
	for _, code := range []int{301, 302, 307, 308, 400, 429, 500} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			calls := 0
			receiver := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls++
				writer.Header().Set("Location", "https://other.example.com/secret")
				writer.WriteHeader(code)
				_, _ = writer.Write([]byte("sensitive receiver response"))
			}))
			defer receiver.Close()
			sender := localSender(receiver)
			err := sender.Send(context.Background(), "https://webhook.example.com", strings.Repeat("key", 12), "event", []byte(`{}`), time.Now())
			require.Error(t, err)
			require.NotContains(t, err.Error(), "sensitive")
			require.Equal(t, 1, calls)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.Error(t, sender.Send(ctx, "https://webhook.example.com", "key", "event", nil, time.Now()))
		})
	}
}
