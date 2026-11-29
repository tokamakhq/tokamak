package serviceruntime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// TestNewReverseProxy_ModifyResponseRuns proves that ProxyOptions's
// new ModifyResponse hook actually fires on the response path. The
// gateway depends on this to strip duplicate CORS headers from
// upstreams that have their own CORS middleware (a proxy in front of Core,
// for example) — without it, browsers see two Access-Control-Allow-
// Origin lines and refuse the response. The previous bare-proxy
// pattern shipped no such hook, which is what we're explicitly
// covering here.
func TestNewReverseProxy_ModifyResponseRuns(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Header", "should-be-stripped")
		w.Header().Set("X-Other-Header", "should-survive")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	called := false
	stripper := func(resp *http.Response) error {
		called = true
		resp.Header.Del("X-Upstream-Header")
		return nil
	}

	handler, err := NewReverseProxy(ProxyOptions{
		TargetURL:      upstream.URL,
		TargetName:     "upstream-under-test",
		ModifyResponse: stripper,
	})
	if err != nil {
		t.Fatalf("NewReverseProxy: %v", err)
	}

	front := newFrontend(handler)
	defer front.Close()

	resp, err := http.Get(front.URL + "/probe")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if !called {
		t.Fatal("ModifyResponse was not invoked")
	}
	if got := resp.Header.Get("X-Upstream-Header"); got != "" {
		t.Errorf("X-Upstream-Header should be stripped, got %q", got)
	}
	if got := resp.Header.Get("X-Other-Header"); got != "should-survive" {
		t.Errorf("X-Other-Header should be preserved, got %q", got)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if s := strings.TrimSpace(string(body)); s != `{"ok":true}` {
		t.Errorf("body = %q, want %q", s, `{"ok":true}`)
	}
}

// TestNewReverseProxy_ModifyResponseNilIsNoop confirms back-compat:
// callers that don't supply ModifyResponse get the same behaviour as
// before this field was added.
func TestNewReverseProxy_ModifyResponseNilIsNoop(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Pass-Through", "intact")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	handler, err := NewReverseProxy(ProxyOptions{
		TargetURL:  upstream.URL,
		TargetName: "no-modify",
	})
	if err != nil {
		t.Fatalf("NewReverseProxy: %v", err)
	}

	front := newFrontend(handler)
	defer front.Close()

	resp, err := http.Get(front.URL + "/probe")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("X-Pass-Through"); got != "intact" {
		t.Errorf("upstream header should pass through, got %q", got)
	}
}

// newFrontend stands up a real httptest.Server so the proxy's
// streaming-mode dependency on http.CloseNotifier is satisfied —
// httptest.ResponseRecorder doesn't implement it (gin's response
// writer panics when proxy.ServeHTTP reaches FlushInterval=-1), so
// we need a live socket.
func newFrontend(handler gin.HandlerFunc) *httptest.Server {
	router := gin.New()
	router.GET("/probe", handler)
	return httptest.NewServer(router)
}

// A caller that installs its own limits on a request is the only party that
// can translate the resulting failure into a status the client should see.
// Without this hook the default handler answered 502 to every transport
// failure, including a body that the CALLER's own ceiling rejected.
func TestNewReverseProxy_ErrorHandlerOverride(t *testing.T) {
	proxy, err := NewReverseProxy(ProxyOptions{
		// Unroutable target: the transport fails before any response.
		TargetURL:  "http://127.0.0.1:1",
		TargetName: "test",
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusTeapot)
		},
	})
	if err != nil {
		t.Fatalf("NewReverseProxy: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/*path", proxy)
	front := httptest.NewServer(router)
	defer front.Close()

	resp, err := http.Get(front.URL + "/anything")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("got %d; the custom error handler did not run", resp.StatusCode)
	}
}

func TestNewReverseProxy_DefaultErrorHandlerStill502(t *testing.T) {
	proxy, err := NewReverseProxy(ProxyOptions{
		TargetURL:  "http://127.0.0.1:1",
		TargetName: "test",
	})
	if err != nil {
		t.Fatalf("NewReverseProxy: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/*path", proxy)
	front := httptest.NewServer(router)
	defer front.Close()

	resp, err := http.Get(front.URL + "/anything")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got %d want 502 — existing callers must be unaffected", resp.StatusCode)
	}
}
