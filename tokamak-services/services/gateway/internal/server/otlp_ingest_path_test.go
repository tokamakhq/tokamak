package server

import (
	"net/http"
	"testing"
)

// TestIsOTLPIngestPath pins the bypass surface: only the task-scoped
// and user-scoped OTLP exporter endpoints qualify, and only on POST.
// Everything else (different method, similar-looking paths, partial
// matches) must still go through the normal identity-resolution path
// so we don't accidentally widen the unauthenticated surface.
func TestIsOTLPIngestPath(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"task-scoped logs", http.MethodPost, "/v1/metrics/iss_abc/v1/logs", true},
		{"task-scoped metrics", http.MethodPost, "/v1/metrics/iss_abc/v1/metrics", true},
		{"task-scoped traces", http.MethodPost, "/v1/metrics/iss_abc/v1/traces", true},
		{"user-scoped logs", http.MethodPost, "/v1/telemetry/users/42/v1/logs", true},
		{"user-scoped metrics", http.MethodPost, "/v1/telemetry/users/42/v1/metrics", true},
		{"user-scoped traces", http.MethodPost, "/v1/telemetry/users/42/v1/traces", true},
		{"GET method rejected", http.MethodGet, "/v1/metrics/iss_abc/v1/logs", false},
		{"PUT method rejected", http.MethodPut, "/v1/metrics/iss_abc/v1/logs", false},
		{"base metrics not bypassed", http.MethodPost, "/v1/metrics", false},
		{"unrelated logs path", http.MethodPost, "/v1/something/v1/logs", false},
		{"unrelated metrics path", http.MethodPost, "/v1/something/v1/metrics", false},
		{"prefix-only telemetry rejected", http.MethodPost, "/v1/telemetry/users/42", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOTLPIngestPath(tc.method, tc.path); got != tc.want {
				t.Fatalf("isOTLPIngestPath(%s, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
			}
		})
	}
}
