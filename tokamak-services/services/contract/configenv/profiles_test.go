package configenv

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestProfilesPreserveDeploymentAndLocalValues(t *testing.T) {
	for _, input := range []map[string]string{
		{"TOKAMAK_ENVIRONMENT": "dev"},
		{"TOKAMAK_ENVIRONMENT": "dev", SettingsProfile: ""},
	} {
		prepared, profile, err := Prepare("gateway", input)
		if err != nil || profile != "" || !reflect.DeepEqual(input, prepared) {
			t.Fatal("local configuration must not load cluster settings")
		}
	}
	for _, key := range []string{"TOKAMAK_GATEWAY_HTTP_PORT", "HTTP_PORT"} {
		for _, value := range []string{"", "9876"} {
			input := map[string]string{"TOKAMAK_ENVIRONMENT": "dev", SettingsProfile: "dev", key: value}
			prepared, _, err := Prepare("gateway", input)
			if err != nil || prepared[key] != value {
				t.Fatal("profile replaced an explicit deployment value")
			}
			if key == "HTTP_PORT" {
				if _, exists := prepared["TOKAMAK_GATEWAY_HTTP_PORT"]; exists {
					t.Fatal("profile introduced a conflict with a supplied alias")
				}
			}
		}
	}
}

func TestProfilesDoNotSupplyAuthorityOrMaintenance(t *testing.T) {
	for _, profile := range []string{"dev", "stag", "prod"} {
		for _, service := range []string{"auth", "core", "gateway", "billing"} {
			input := map[string]string{"TOKAMAK_ENVIRONMENT": profile, SettingsProfile: profile}
			prepared, _, err := Prepare(service, input)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range ReadCatalog().Entries {
				if entry.Service != service || !deploymentOnlyKeys[entry.Key] {
					continue
				}
				if _, exists := prepared[entry.Runtime]; exists {
					t.Fatalf("profile supplied deployment-owned key %s", entry.Runtime)
				}
				for _, key := range []string{entry.Key, entry.Runtime} {
					input[key] = "explicit-deployment-value"
					explicit, _, err := Prepare(service, input)
					if err != nil || explicit[key] != input[key] {
						t.Fatalf("deployment value not preserved for %s", key)
					}
					delete(input, key)
				}
			}
		}
	}
}

func TestProfileIdentityAndValidation(t *testing.T) {
	for _, profile := range []string{"new", "../prod", "dev"} {
		if _, _, err := Prepare("gateway", map[string]string{"TOKAMAK_ENVIRONMENT": "prod", SettingsProfile: profile}); err == nil {
			t.Fatal("invalid or mismatched profile accepted")
		}
	}
	for _, profile := range []string{"dev", "stag", "prod"} {
		for _, service := range []string{"core", "gateway", "auth", "billing"} {
			prepared, _, err := Prepare(service, map[string]string{"TOKAMAK_ENVIRONMENT": profile, SettingsProfile: profile})
			if err != nil {
				t.Fatal(err)
			}
			values, err := ReadProfile(service, profile)
			if err != nil || len(values) == 0 {
				t.Fatal("profile is missing")
			}
			for key, value := range values {
				if prepared[key] != value {
					t.Fatal("profile fallback missing")
				}
			}
		}
	}
	input := map[string]string{"TOKAMAK_ENVIRONMENT": "prod", SettingsProfile: "prod"}
	prepared, _, _ := Prepare("gateway", input)
	if _, _, err := Resolve("gateway", prepared); err == nil {
		t.Fatal("profile must not bypass production signing checks")
	}
}

func TestUnknownOwnKeysWarnWithoutValues(t *testing.T) {
	_, warnings, err := Resolve("gateway", map[string]string{"TOKAMAK_GATEWAY_FUTURE": "do-not-log"})
	if err != nil || len(warnings) != 1 || strings.Contains(warnings[0], "do-not-log") {
		t.Fatal("unknown own key should produce only a name diagnostic")
	}
}

func TestReportsRedactAndCompare(t *testing.T) {
	input := map[string]string{
		"TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLED": "false",
		"TOKAMAK_CORE_CLAUDE_POOL_ENABLED":         "false",
		"TOKAMAK_ENVIRONMENT":                      "dev", SettingsProfile: "dev",
		"TOKAMAK_CORE_DB_DSN":        "postgres://private-password",
		"TOKAMAK_CORE_AUTH_URL":      "https://user:private-password@example.invalid?token=private-password",
		"TOKAMAK_CORE_FUTURE_SECRET": "private-password",
	}
	prepared, profile, err := Prepare("core", input)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _, err := Resolve("core", prepared)
	if err != nil {
		t.Fatal(err)
	}
	report := BuildReport("core", input, prepared, resolved, profile)
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), "private-password") {
		t.Fatal("report exposed a secret")
	}
	for _, row := range report.Rows {
		if row.Name == "TOKAMAK_CORE_AUTH_URL" && row.Comparison != "overrides-repository" {
			t.Fatal("deployment drift missing")
		}
	}
	secret := "must-not-be-stored"
	report.Rows = append(report.Rows, ReportRow{Name: "TOKAMAK_CORE_NEW_SETTING", Value: &secret})
	for index := range report.Rows {
		if report.Rows[index].Name == "TOKAMAK_CORE_DB_DSN" {
			report.Rows[index].Value = &secret
			report.Rows[index].Sensitive = false
		}
	}
	if err := ValidateReport(&report, "core", "dev"); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(report)
	if strings.Contains(string(raw), secret) {
		t.Fatal("ingestion trusted peer sensitivity metadata")
	}
	if err := ValidateReport(&report, "gateway", "dev"); err == nil {
		t.Fatal("report spoofed another service")
	}
	if err := ValidateReport(&report, "core", "prod"); err == nil {
		t.Fatal("report crossed environments")
	}
}
