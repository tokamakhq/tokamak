package inference

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tokamak/core/internal/domain/inferencemetrics"
)

func TestStreamLifetimeCountsTheExchangeDeadline(t *testing.T) {
	upstream := slowUpstream(t, time.Hour, http.StatusOK, sse, eventStart)
	provider := commitProvider(testCommitAfter, testKeepAlive, time.Hour)
	provider.streamTimeout = 400 * time.Millisecond
	before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndMaxLifetime)
	result := forwardStream(provider, upstream, httptest.NewRecorder(), "/messages", true, nil)
	if result.err == nil {
		t.Fatal("expected a terminated stream")
	}
	if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndMaxLifetime); got != before+1 {
		t.Fatalf("max_lifetime delta = %v, want 1", got-before)
	}
}

func TestStreamEndReasonPrecedence(t *testing.T) {
	for _, test := range []struct {
		name               string
		gone, failed, idle bool
		err                error
		want               string
	}{
		{"client", true, true, true, context.DeadlineExceeded, inferencemetrics.StreamEndClientGone},
		{"idle", false, true, true, context.Canceled, inferencemetrics.StreamEndIdleTimeout},
		{"lifetime", false, true, false, context.DeadlineExceeded, inferencemetrics.StreamEndMaxLifetime},
		{"lease", false, true, false, context.Canceled, inferencemetrics.StreamEndUpstreamError},
		{"complete", false, false, false, nil, inferencemetrics.StreamEndComplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := streamEndReason(test.gone, test.failed, test.idle, test.err); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestUpstreamTransportIsBoundedAndDoesNotTimeOutStreams(t *testing.T) {
	transport := upstreamClient.Transport.(*http.Transport)
	if upstreamClient.Timeout != 0 || !transport.ForceAttemptHTTP2 || transport.MaxIdleConnsPerHost < 64 || transport.MaxIdleConns < 1024 || transport.TLSHandshakeTimeout <= 0 || transport.DialContext == nil {
		t.Fatal("upstream transport lost its pooling or lifetime contract")
	}
}

func TestUpstreamTransportNegotiatesHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	transport := upstreamClient.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.ProtoMajor != 2 {
		t.Fatalf("negotiated %s, want HTTP/2", response.Proto)
	}
}
