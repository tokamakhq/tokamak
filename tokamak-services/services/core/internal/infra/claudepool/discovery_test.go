package claudepool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeDiscoveryUsesCountTokensWhenModelsAPIIsUnavailable(t *testing.T) {
	var probes []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(403)
			return
		}
		require.Equal(t, "/messages/count_tokens", r.URL.Path)
		require.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
		var body struct {
			Model string `json:"model"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		probes = append(probes, body.Model)
		if body.Model == "claude-unavailable" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"input_tokens":1}`)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	v, _ := NewValidator(server.URL, []string{u.Hostname()})
	v.client.Transport = server.Client().Transport
	models, err := v.ListModels(context.Background(), server.URL, "test-secret", "claude-opus-test", "claude-unavailable")
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, "claude-opus-test", models[0].ID)
	require.Equal(t, []string{"claude-opus-test", "claude-unavailable"}, probes)
}

func TestNativeAliasKeepsRequestedIDAfterUpstreamVerification(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"claude-haiku-test-20260101"}]}`)
		case "/models/claude-haiku-test":
			fmt.Fprint(w, `{"id":"claude-haiku-test-20260101","display_name":"Haiku"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	v, _ := NewValidator(server.URL, []string{u.Hostname()})
	v.client.Transport = server.Client().Transport
	models, err := v.ListModels(context.Background(), server.URL, "test-secret", "claude-haiku-test")
	require.NoError(t, err)
	require.Len(t, models, 2)
	require.Equal(t, "claude-haiku-test", models[1].ID)
}

func TestNativeDiscoveryPaginatesAndKeepsBearerServerSide(t *testing.T) {
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("X-API-Key"))
		if r.URL.Query().Get("after_id") == "" {
			fmt.Fprint(w, `{"data":[{"id":"claude-opus-test","max_tokens":100}],"has_more":true,"last_id":"claude-opus-test"}`)
		} else {
			require.Equal(t, "claude-opus-test", r.URL.Query().Get("after_id"))
			fmt.Fprint(w, `{"data":[{"id":"claude-sonnet-test"}],"has_more":false}`)
		}
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	v, err := NewValidator(server.URL, []string{u.Hostname()})
	require.NoError(t, err)
	v.client.Transport = server.Client().Transport
	models, err := v.ListModels(context.Background(), server.URL, "test-secret")
	require.NoError(t, err)
	require.Len(t, models, 2)
	require.Equal(t, 2, calls)
}

func TestNativeDiscoveryRejectsRedirectPartialAndMalformedInventories(t *testing.T) {
	for _, mode := range []string{"redirect", "second_page_failure", "loop", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch mode {
				case "redirect":
					w.Header().Set("Location", "https://elsewhere.example/models")
					w.WriteHeader(302)
				case "malformed":
					fmt.Fprint(w, "{")
				case "second_page_failure":
					if calls > 1 {
						w.WriteHeader(503)
						return
					}
					fmt.Fprint(w, `{"data":[{"id":"claude-opus-test"}],"has_more":true,"last_id":"claude-opus-test"}`)
				case "loop":
					fmt.Fprint(w, `{"data":[{"id":"claude-opus-test"}],"has_more":true,"last_id":"claude-opus-test"}`)
				}
			}))
			defer server.Close()
			u, _ := url.Parse(server.URL)
			v, _ := NewValidator(server.URL, []string{u.Hostname()})
			v.client.Transport = server.Client().Transport
			models, err := v.ListModels(context.Background(), server.URL, "test-secret")
			require.Error(t, err)
			require.Nil(t, models)
			require.LessOrEqual(t, calls, 2)
			require.NotContains(t, err.Error(), "test-secret")
		})
	}
}
