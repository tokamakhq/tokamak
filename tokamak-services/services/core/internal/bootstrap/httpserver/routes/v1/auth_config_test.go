package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/config"
)

func getAuthConfig(t *testing.T, cfg *config.Config) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/auth-config", nil)
	(&V1Route{cfg: cfg}).GetAuthConfig(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAuthConfigAdvertisesProviderButtons(t *testing.T) {
	body := getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth"})
	if !reflect.DeepEqual(body["login_methods"], []any{"google"}) {
		t.Fatalf("an unconfigured deployment keeps the Google-only page: %v", body)
	}
	if _, present := body["self_signup"]; present {
		t.Fatal("self sign-up belongs to the auth service, not this response")
	}

	body = getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth", LoginMethods: []string{"microsoft", "google"}})
	if !reflect.DeepEqual(body["login_methods"], []any{"microsoft", "google"}) {
		t.Fatalf("configured buttons keep their order: %v", body)
	}

	// "none" is how an admin hides every provider button.
	body = getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth", LoginMethods: []string{"none"}})
	if !reflect.DeepEqual(body["login_methods"], []any{}) {
		t.Fatalf("none means no buttons, not the default: %v", body["login_methods"])
	}
}

func TestAuthConfigReadsTheLiveSnapshot(t *testing.T) {
	boot := &config.Config{PreviewAuthMode: "oauth", LoginMethods: []string{"google"}}
	live := boot.Clone()
	live.LoginMethods = []string{"microsoft"}
	config.PublishRuntime(live)
	t.Cleanup(func() { config.PublishRuntime(nil) })

	body := getAuthConfig(t, boot)
	if !reflect.DeepEqual(body["login_methods"], []any{"microsoft"}) {
		t.Fatalf("a console change applies without a restart: %v", body["login_methods"])
	}
}

func TestAuthConfigAdvertisesPublicIdentityProviderURL(t *testing.T) {
	body := getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth", KeycloakBaseURL: "http://keycloak:8080"})
	if body["auth_url"] != "http://keycloak:8080" {
		t.Fatalf("without a public URL the base URL is advertised: %v", body["auth_url"])
	}
	body = getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth", KeycloakBaseURL: "http://keycloak:8080", KeycloakPublicURL: "https://id.example.com/"})
	if body["auth_url"] != "https://id.example.com" {
		t.Fatalf("browsers must be sent to the public URL: %v", body["auth_url"])
	}
}

func TestAuthConfigAdvertisesWhetherBillingShips(t *testing.T) {
	body := getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth"})
	if body["billing_enabled"] != true {
		t.Fatalf("billing stays visible unless the deployment says otherwise: %v", body["billing_enabled"])
	}
	body = getAuthConfig(t, &config.Config{PreviewAuthMode: "oauth", BillingUIDisabled: true})
	if body["billing_enabled"] != false {
		t.Fatalf("a deployment without billing hides it: %v", body["billing_enabled"])
	}
}
