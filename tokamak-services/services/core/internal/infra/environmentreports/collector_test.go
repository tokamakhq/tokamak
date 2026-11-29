package environmentreports

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchRejectsOlderPeersOversizeAndRedirects(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable, http.StatusUnauthorized} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { writer.WriteHeader(status) }))
		collector := &Collector{Client: &http.Client{Timeout: time.Second}}
		if _, err := collector.Fetch(context.Background(), server.URL, "synthetic-token"); err == nil {
			t.Fatal("unavailable peer returned a report")
		}
		server.Close()
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Error("existing service token not forwarded")
		}
		fmt.Fprint(writer, strings.Repeat("x", MaxReportBytes+1))
	}))
	defer server.Close()
	collector := &Collector{Client: &http.Client{Timeout: time.Second}}
	if _, err := collector.Fetch(context.Background(), server.URL, "synthetic-token"); err == nil {
		t.Fatal("oversized report accepted")
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, server.URL, http.StatusFound)
	}))
	defer redirect.Close()
	collector.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if _, err := collector.Fetch(context.Background(), redirect.URL, "synthetic-token"); err == nil {
		t.Fatal("redirect followed")
	}
}
