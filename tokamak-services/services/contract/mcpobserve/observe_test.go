package mcpobserve

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func TestAccessCoversRefusalsAndPanicsWithoutRequestContents(t *testing.T) {
	previous := log.Logger
	var output bytes.Buffer
	log.Logger = zerolog.New(zerolog.SyncWriter(&output))
	t.Cleanup(func() { log.Logger = previous })
	recorder := New("gateway")
	registry := prometheus.NewRegistry()
	registry.MustRegister(recorder.Collectors()...)
	engine := gin.New()
	engine.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(500) }), recorder.HTTP())
	engine.Any("/v1/mcp", func(c *gin.Context) {
		if c.Request.Method == "DELETE" {
			panic(http.ErrAbortHandler)
		}
		if c.Request.Method == "GET" {
			panic("synthetic panic")
		}
		c.AbortWithStatus(http.StatusUnauthorized)
	})
	for _, method := range []string{"POST", "GET", "DELETE"} {
		request := httptest.NewRequest(method, "/v1/mcp?secret=never-log-query", strings.NewReader(`{"secret":"never-log-body"}`))
		if method == "DELETE" {
			ctx, cancel := context.WithCancel(request.Context())
			cancel()
			request = request.WithContext(ctx)
		}
		request.Header.Set("Authorization", "Bearer never-log-token")
		request.Header.Set("Cookie", "never-log-cookie")
		response := httptest.NewRecorder()
		response.Header().Set("X-Request-ID", "never-log-request-id")
		engine.ServeHTTP(response, request)
	}
	if strings.Contains(output.String(), "never-log") {
		t.Fatal("access log contains request content")
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d access records, want 3", len(lines))
	}
	for i, line := range lines {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		want := []string{"denied", "panic", "cancelled"}[i]
		if event["message"] != "mcp_http_access" || event["outcome"] != want || event["actor_id"] != nil {
			t.Fatalf("bad event: %v", event)
		}
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "tokamak_mcp_http_inflight" {
			for _, metric := range family.Metric {
				if metric.GetGauge().GetValue() != 0 {
					t.Fatal("panic leaked in-flight gauge")
				}
			}
		}
	}
}

func TestLabelsAreBoundedAndPathsDoNotExposeGrantIDs(t *testing.T) {
	if Operation("/auth/mcp/register") != "register" || Operation("/api/auth/mcp/clients/tmcp_client_secret") != "client" {
		t.Fatal("registration operations are not labelled")
	}
	if Operation("/auth/mcp/connections/secret-id") != "revoke" || Operation("/unrelated") != "" {
		t.Fatal("wrong operation normalization")
	}
	for _, value := range []string{"secret-value", strings.Repeat("x", 10000)} {
		if Method(value) != "unknown" || Tool(value) != "unknown" || HTTPMethod(value) != "other" || Outcome(value) != "error" {
			t.Fatal("unbounded label")
		}
	}
}
