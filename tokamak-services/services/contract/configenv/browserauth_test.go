package configenv

import (
	"strings"
	"testing"

	"tokamak/contract/browserauth"
)

func TestAuthBrowserPolicyValidation(t *testing.T) {
	for _, tc := range []struct {
		secure, origins string
		valid           bool
	}{
		{"", "", true}, {"true", "https://app.example.com,https://admin.example.com", true},
		{"false", "http://localhost:3001,http://127.0.0.1:3003", true},
		{"maybe", "", false}, {"false", "", false}, {"false", "https://app.example.com", false},
		{"false", "http://app.example.com", false}, {"true", "https://app.example.com/", false},
		{"true", "null", false}, {"true", "https://app.example.com,", false},
	} {
		input := map[string]string{"TOKAMAK_AUTH_DB_DSN": "test-dsn", "TOKAMAK_AUTH_BROWSER_ORIGINS": tc.origins}
		if tc.secure != "" {
			input["TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"] = tc.secure
		}
		out, _, err := Resolve("auth", input)
		if (err == nil) != tc.valid {
			t.Errorf("secure=%q origins=%q: %v", tc.secure, tc.origins, err)
		}
		if err != nil && out != nil {
			t.Fatal("invalid policy partially resolved")
		}
	}
}

func TestProductionRejectsLocalInsecureCookieOptOut(t *testing.T) {
	input := map[string]string{
		"TOKAMAK_ENVIRONMENT": "prod", "TOKAMAK_AUTH_DB_DSN": "test-dsn",
		"TOKAMAK_AUTH_JWT_SIGNING_SECRET":    strings.Repeat("x", 32),
		"TOKAMAK_AUTH_ENCRYPTION_SECRET":     strings.Repeat("y", 32),
		"TOKAMAK_AUTH_REFRESH_COOKIE_SECURE": "false", "TOKAMAK_AUTH_BROWSER_ORIGINS": "http://localhost:3001",
	}
	if _, _, err := Resolve("auth", input); err == nil {
		t.Fatal("production accepted insecure opt-out")
	}
	input["TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"] = "true"
	input["TOKAMAK_AUTH_BROWSER_ORIGINS"] = "https://app.example.com"
	if _, _, err := Resolve("auth", input); err != nil {
		t.Fatal(err)
	}
}

func TestAuthCookieCatalogAndProfiles(t *testing.T) {
	found := false
	for _, e := range ReadCatalog().Entries {
		if e.Service == "auth" && e.Runtime == "TOKAMAK_AUTH_REFRESH_COOKIE_SECURE" {
			found = true
			if e.Type != "bool" || e.Default == nil || *e.Default != "true" || e.Sensitive {
				t.Fatal("cookie policy catalog drift")
			}
		}
	}
	if !found {
		t.Fatal("cookie policy absent from catalog")
	}
	for profile, origins := range map[string][]string{
		"dev":  {"https://dev.example.com", "https://admin-dev.example.com"},
		"stag": {"https://stag.example.com", "https://admin-stag.example.com"},
		"prod": {"https://app.example.com", "https://admin.example.com"},
	} {
		values, err := ReadProfile("auth", profile)
		if err != nil {
			t.Fatal(err)
		}
		if values["TOKAMAK_AUTH_REFRESH_COOKIE_SECURE"] != "true" {
			t.Fatal("profile relaxed Secure default")
		}
		policy, err := browserauth.NewPolicy(true, browserauth.Origins(values["TOKAMAK_AUTH_BROWSER_ORIGINS"]))
		if err != nil {
			t.Fatal(err)
		}
		for _, origin := range origins {
			if !policy.Allows([]string{origin}) {
				t.Fatal("profile omitted frontend origin")
			}
		}
	}
}
