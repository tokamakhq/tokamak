package inference

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/contract/utils/crypto"
	"tokamak/core/internal/config"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/utils/httpclients"
	chatclient "tokamak/core/internal/utils/httpclients/chat"
)

// Keep the original response available to Resty callers, rather than turning a
// redirect into a transport error or replaying credentials at its destination.
func TestRestyProviderClientPreservesResponsesWithoutFollowing(t *testing.T) {
	for _, status := range []int{200, 301, 302, 303, 307, 308, 401, 500} {
		for _, header := range []string{"Authorization", "X-API-Key", "api-key"} {
			for _, differentHost := range []bool{false, true} {
				t.Run(strconv.Itoa(status)+"/"+header+"/different-host="+strconv.FormatBool(differentHost), func(t *testing.T) {
					var originHits, targetHits atomic.Int32
					target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
					defer target.Close()
					location := target.URL + "/redirect-target"
					if differentHost {
						location = strings.Replace(location, "127.0.0.1", "localhost", 1)
					}
					const body = "provider response"
					origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						originHits.Add(1)
						if r.Method != http.MethodGet || r.URL.Path != "/models" || r.Header.Get(header) != "fixture-key" {
							t.Error("initial provider request changed")
						}
						w.Header().Set("Location", location)
						w.Header().Set("Content-Type", "text/plain")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, body)
					}))
					defer origin.Close()

					client := httpclients.NewClient("redirect-test")
					response, err := client.R().SetContext(t.Context()).SetHeader(header, "fixture-key").Get(origin.URL + "/models")
					if err != nil {
						t.Fatal(err)
					}
					if response.StatusCode() != status || response.Header().Get("Location") != location || response.String() != body {
						t.Errorf("provider response changed: status=%d location=%q body=%q", response.StatusCode(), response.Header().Get("Location"), response.String())
					}
					if originHits.Load() != 1 || targetHits.Load() != 0 {
						t.Errorf("provider request hits: origin=%d target=%d; want 1 and 0", originHits.Load(), targetHits.Load())
					}
				})
			}
		}
	}
}

func TestProviderModelListingDoesNotFollowRedirects(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	ciphertext, err := crypto.EncryptString(secret, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []struct {
		kind   domainmodel.ProviderKind
		header string
		value  string
	}{
		{domainmodel.ProviderOpenAI, "Authorization", "Bearer fixture-key"},
		{domainmodel.ProviderAnthropic, "X-API-Key", "fixture-key"},
		{domainmodel.ProviderAzureOpenAI, "api-key", "fixture-key"},
	} {
		for _, explicitKey := range []bool{false, true} {
			for _, status := range []int{200, 301, 302, 303, 307, 308, 401, 500} {
				t.Run(auth.header+"/explicit-key="+strconv.FormatBool(explicitKey)+"/"+strconv.Itoa(status), func(t *testing.T) {
					var originHits, targetHits atomic.Int32
					target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						targetHits.Add(1)
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"data":[{"id":"redirected-model"}]}`)
					}))
					defer target.Close()
					origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						originHits.Add(1)
						if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get(auth.header) != auth.value {
							t.Error("initial model-listing request changed")
						}
						w.Header().Set("Location", target.URL+"/models")
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, `{"data":[{"id":"fixture-model"}]}`)
					}))
					defer origin.Close()

					ip := NewInferenceProvider(&config.Config{ModelProviderSecret: secret})
					provider := &domainmodel.Provider{PublicID: "redirect-test", Kind: auth.kind, BaseURL: origin.URL + "/v1", EncryptedAPIKey: ciphertext}
					var models []chatclient.Model
					var err error
					if explicitKey {
						// A different stored key proves the preview uses its supplied key.
						provider.EncryptedAPIKey = "not-used-by-preview"
						models, err = ip.ListModelsWithAPIKey(t.Context(), provider, "fixture-key")
					} else {
						models, err = ip.ListModels(t.Context(), provider)
					}
					if status == http.StatusOK {
						if err != nil {
							t.Errorf("ordinary listing failed: %v", err)
						}
					} else if err == nil || !strings.Contains(err.Error(), "status "+strconv.Itoa(status)) {
						t.Errorf("listing status %d must fail with its original status, got %v", status, err)
					}
					if status == http.StatusOK {
						if len(models) != 1 || models[0].ID != "fixture-model" {
							t.Errorf("ordinary model listing changed: %v", models)
						}
					} else if len(models) != 0 {
						t.Errorf("non-success response returned models: %v", models)
					}
					if originHits.Load() != 1 || targetHits.Load() != 0 {
						t.Errorf("model-listing request hits: origin=%d target=%d; want 1 and 0", originHits.Load(), targetHits.Load())
					}
				})
			}
		}
	}
}

func TestForwardPassthroughRelaysRedirectWithoutFollowing(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
			defer target.Close()
			location := target.URL + "/redirect-target"
			const body = "provider redirect response"
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", location)
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}))
			defer origin.Close()

			recorder := httptest.NewRecorder()
			ip := NewInferenceProvider(nil)
			gotStatus, _, err := ip.ForwardPassthrough(context.Background(), recorder, PassthroughRequest{
				Provider: newPassthroughProvider(origin.URL),
				Path:     "/messages",
				Method:   http.MethodPost,
				Body:     []byte(`{"model":"fixture","messages":[]}`),
			})
			if err != nil {
				t.Fatalf("forward: %v", err)
			}
			if gotStatus != status || recorder.Code != status || recorder.Header().Get("Location") != location || recorder.Body.String() != body {
				t.Fatalf("redirect response changed: returned=%d recorded=%d location=%q body=%q", gotStatus, recorder.Code, recorder.Header().Get("Location"), recorder.Body.String())
			}
			if targetHits.Load() != 0 {
				t.Fatal("passthrough followed the redirect")
			}
		})
	}
}

func TestUpstreamClientDoesNotForwardCredentialsOrBodyOnRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, header := range []string{"Authorization", "X-API-Key", "api-key"} {
			t.Run(strconv.Itoa(status)+"/"+header, func(t *testing.T) {
				var targetHits atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { targetHits.Add(1) }))
				defer target.Close()
				origin := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					body, _ := io.ReadAll(request.Body)
					if request.Header.Get(header) != "fixture-key" || string(body) != "fixture-prompt" {
						t.Error("initial upstream request changed")
					}
					http.Redirect(writer, request, strings.Replace(target.URL, "127.0.0.1", "localhost", 1), status)
				}))
				defer origin.Close()
				request, err := http.NewRequest(http.MethodPost, origin.URL, bytes.NewBufferString("fixture-prompt"))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set(header, "fixture-key")
				response, err := upstreamClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != status || targetHits.Load() != 0 {
					t.Fatal("followed upstream redirect")
				}
			})
		}
	}
}
