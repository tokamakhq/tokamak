package configenv

import (
	"strings"
	"testing"
)

func TestLikelyTyposFailBeforeProfileDefaultsCanApply(t *testing.T) {
	for _, key := range []string{
		"TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLD",
		"TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABELD",
		"TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLEDX",
		"TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLEX",
	} {
		input := map[string]string{
			"TOKAMAK_ENVIRONMENT": "dev", SettingsProfile: "dev",
			"TOKAMAK_CORE_DB_DSN": "synthetic-dsn",
			key:                   "do-not-log",
		}
		prepared, _, err := Prepare("core", input)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = Resolve("core", prepared)
		if err == nil || !strings.Contains(err.Error(), "resembles TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLED") ||
			strings.Contains(err.Error(), "do-not-log") {
			t.Fatalf("unsafe typo handling for %s: %v", key, err)
		}
	}
}

func TestOneEditApart(t *testing.T) {
	for _, example := range []struct {
		first, second string
		want          bool
	}{
		{"PORT", "PORT", false}, {"HTP", "HTTP", true}, {"HTTP", "HTP", true},
		{"ENABLED", "ENABELD", true}, {"PORT", "PORX", true}, {"PORTX", "PORT", true},
		{"PORT", "FUTURE", false}, {"PORT", "P", false}, {"PORT", "POTX", false},
	} {
		if got := oneEditApart(example.first, example.second); got != example.want {
			t.Fatalf("%s / %s: %v", example.first, example.second, got)
		}
	}
}
