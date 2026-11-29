package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

func TestCORSExposesTrafficAndExecutionHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(corsMiddlewareWithMode([]string{"http://localhost:3001"}, true))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodOptions, "/v1/models", nil)
	request.Header.Set("Origin", "http://localhost:3001")
	router.ServeHTTP(response, request)
	for _, header := range []string{
		"X-Tokamak-Execution-Id", "RateLimit-Limit", "RateLimit-Remaining",
		"RateLimit-Reset", "RateLimit-Policy", "Retry-After", contract.ActingOrganizationHeader,
	} {
		if !strings.Contains(response.Header().Get("Access-Control-Expose-Headers"), header) {
			t.Errorf("missing exposed header %s", header)
		}
	}
	// Matched as whole list entries: a substring check would let "X-Tokamak-Tag"
	// stand in for its unprefixed alias.
	allowed := map[string]bool{}
	for _, entry := range strings.Split(response.Header().Get("Access-Control-Allow-Headers"), ",") {
		allowed[strings.TrimSpace(entry)] = true
	}
	for _, header := range []string{"X-Tokamak-Run-Id", "X-Tokamak-Workload-Class", "X-Tokamak-Tag", "Tokamak-Tag", "X-Tokamak-Capture"} {
		if !allowed[header] {
			t.Errorf("missing allowed header %s", header)
		}
	}
}

func TestDialErrorClassificationDoesNotDependOnOSMessage(t *testing.T) {
	failure := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("localized connection failure")}
	reason := classifyUpstreamError(failure)
	status, _ := upstreamErrorStatus(reason)
	if reason != "connect_error" || status != http.StatusServiceUnavailable {
		t.Fatalf("dial failure classified as %s / %d", reason, status)
	}
}

func TestSlowChunkedBodyIsRefusedOverTCP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		response.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	config := Config{TimeoutControl: 100 * time.Millisecond}.normalize()
	proxy, err := serviceProxy(config, upstream.URL, "auth")
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(limitRequestBody(config))
	router.POST("/*path", proxy)
	front := httptest.NewServer(router)
	defer front.Close()
	connection, err := net.DialTimeout("tcp", front.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(connection, "POST /api/auth/test HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("slow body returned %d, want 408", response.StatusCode)
	}
}

func TestBodyDeadlineDoesNotTruncateResponseStream(t *testing.T) {
	config := Config{TimeoutControl: 50 * time.Millisecond}.normalize()
	router := gin.New()
	router.Use(limitRequestBody(config))
	router.POST("/*path", func(context *gin.Context) {
		if _, err := io.Copy(io.Discard, context.Request.Body); err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		context.Header("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(context.Writer, "data: first\n\n")
		context.Writer.Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = fmt.Fprint(context.Writer, "data: last\n\n")
	})
	front := httptest.NewServer(router)
	defer front.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Post(front.URL+"/test", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "data: first\n\ndata: last\n\n" {
		t.Fatalf("stream truncated: %q, %v", body, err)
	}
}

func TestGatewayToCoreStreamOutlivesHeaderAndBodyDeadlines(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		response.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(response, "data: first\n\n")
		response.(http.Flusher).Flush()
		select {
		case <-request.Context().Done():
			t.Error("core context canceled after request body completed")
			return
		case <-time.After(200 * time.Millisecond):
		}
		_, _ = fmt.Fprint(response, "data: terminal-usage\n\n")
	}))
	defer core.Close()
	cfg := Config{TimeoutInference: 50 * time.Millisecond}.normalize()
	proxy, err := serviceProxy(cfg, core.URL, "core")
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(func(current *gin.Context) {
		current.Request = withRouteClass(current.Request, classInference)
		current.Next()
	}, limitRequestBody(cfg))
	router.POST("/v1/messages", proxy)
	gateway := httptest.NewUnstartedServer(router)
	gateway.Config.ReadTimeout = 50 * time.Millisecond
	gateway.Config.ReadHeaderTimeout = 50 * time.Millisecond
	gateway.Start()
	defer gateway.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "data: first\n\ndata: terminal-usage\n\n" {
		t.Fatalf("gateway truncated core stream: %q, %v", body, err)
	}
}

func TestCompletedBodyDoesNotTurnLaterCancellationInto408(t *testing.T) {
	router := gin.New()
	router.POST("/test", func(current *gin.Context) {
		ctx, cancel := context.WithCancel(current.Request.Context())
		defer cancel()
		current.Request = current.Request.WithContext(ctx)
		stop := setBodyReadDeadline(current, 20*time.Millisecond)
		defer stop()
		_, _ = io.Copy(io.Discard, current.Request.Body)
		time.Sleep(50 * time.Millisecond)
		cancel()
		if bodyDeadlineFired(current.Request) {
			t.Error("completed body was classified as a timeout")
		}
	})
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/test", strings.NewReader("{}")))
}

func TestEarlyResponseDisarmsUnreadBodyDeadline(t *testing.T) {
	for _, start := range []string{"header", "write", "string", "flush", "header-now"} {
		t.Run(start, func(t *testing.T) {
			router := gin.New()
			router.POST("/test", func(current *gin.Context) {
				stop := setBodyReadDeadline(current, 30*time.Millisecond)
				defer stop()
				switch start {
				case "header":
					current.Writer.WriteHeader(http.StatusOK)
				case "write":
					_, _ = current.Writer.Write([]byte("first"))
				case "string":
					_, _ = current.Writer.WriteString("first")
				case "flush":
					current.Writer.Flush()
				case "header-now":
					current.Writer.WriteHeaderNow()
				}
				select {
				case <-current.Request.Context().Done():
					t.Error("unread upload canceled an already started response")
				case <-time.After(90 * time.Millisecond):
				}
				if bodyDeadlineFired(current.Request) {
					t.Error("body deadline fired after response start")
				}
				_, _ = current.Writer.WriteString("last")
			})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/test", strings.NewReader("unread body")))
		})
	}
}

func TestEarlyResponseWithIncompleteUploadOverTCP(t *testing.T) {
	router := gin.New()
	router.Use(limitRequestBody(Config{TimeoutControl: 50 * time.Millisecond}.normalize()))
	router.POST("/test", func(current *gin.Context) {
		if err := http.NewResponseController(current.Writer).EnableFullDuplex(); err != nil {
			t.Error(err)
			return
		}
		current.Header("Content-Type", "text/event-stream")
		_, _ = current.Writer.WriteString("data: first\n\n")
		current.Writer.Flush()
		select {
		case <-current.Request.Context().Done():
			t.Error("incomplete upload truncated an early response")
			return
		case <-time.After(150 * time.Millisecond):
		}
		_, _ = current.Writer.WriteString("data: last\n\n")
	})
	front := httptest.NewServer(router)
	defer front.Close()
	connection, err := net.DialTimeout("tcp", front.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(connection, "POST /test HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "data: first\n\ndata: last\n\n" {
		t.Fatalf("early stream truncated: %q, %v", body, err)
	}
}

func TestExpiredBodyTimerDoesNotHideUpstreamFailures(t *testing.T) {
	for _, responder := range []struct {
		name   string
		handle func(http.ResponseWriter, *http.Request, error)
	}{
		{name: "service", handle: upstreamErrorResponder("auth")},
		{name: "core", handle: (&coreProxy{upstream: &url.URL{Scheme: "http", Host: "core.invalid"}}).errorHandler},
	} {
		for _, failure := range []error{
			errors.New("connection refused"),
			&net.DNSError{Err: "no such host", Name: "core.invalid"},
			context.DeadlineExceeded,
			context.Canceled,
			errors.Join(errRequestBodyDeadline, &net.DNSError{IsTimeout: true}),
		} {
			t.Run(responder.name+"/"+failure.Error(), func(t *testing.T) {
				body := &bodyDeadline{}
				body.state.Store(1)
				request := httptest.NewRequest(http.MethodPost, "/test", nil)
				request = request.WithContext(context.WithValue(request.Context(), bodyDeadlineKey, body))
				recorder := httptest.NewRecorder()
				responder.handle(recorder, request, failure)
				want, _ := upstreamErrorStatus(classifyUpstreamError(failure))
				if errors.Is(failure, context.Canceled) || errors.Is(failure, errRequestBodyDeadline) {
					want = http.StatusRequestTimeout
				}
				if recorder.Code != want {
					t.Fatalf("upstream fault returned %d, want %d", recorder.Code, want)
				}
			})
		}
	}
}
