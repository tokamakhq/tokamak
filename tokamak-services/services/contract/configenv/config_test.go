package configenv

import (
	"strings"
	"testing"
)

func TestScopedResolutionAndDiagnosticLabels(t *testing.T) {
	resolved, warnings, err := Resolve("gateway", map[string]string{"TOKAMAK_ENVIRONMENT": "stag", "TOKAMAK_GATEWAY_HTTP_PORT": "8080"})
	if err != nil || len(warnings) != 0 || resolved["HTTP_PORT"] != "8080" {
		t.Fatalf("resolution failed: %v", err)
	}
	_, _, err = Resolve("gateway", map[string]string{"TOKAMAK_ENVIRONMENT": "stag", "TOKAMAK_GATEWAY_HTTP_PORT": "private-accidental-paste"})
	if err == nil || !strings.Contains(err.Error(), "STAG_GATEWAY_HTTP_PORT") || strings.Contains(err.Error(), "private-accidental-paste") {
		t.Fatal("diagnostic must identify environment/service/key, never value")
	}
}

func TestLegacyConflictAndWrongServiceAreRefused(t *testing.T) {
	for _, env := range []map[string]string{
		{"TOKAMAK_GATEWAY_HTTP_PORT": "8080", "HTTP_PORT": "8090"},
		{"TOKAMAK_AUTH_JWT_SIGNING_SECRET": "private-token"},
		{"TOKAMAK_GATEWAY_HTP_PORT": "8080"},
		{"PROD_GATEWAY_HTTP_PORT": "8080"},
		{"DB_POSTGRESQL_WRITE_DSN": "private-dsn"},
	} {
		out, _, err := Resolve("gateway", env)
		if err == nil || out != nil {
			t.Fatal("unsafe input accepted")
		}
		if strings.Contains(err.Error(), "private-token") || strings.Contains(err.Error(), "private-dsn") {
			t.Fatal("secret in diagnostic")
		}
	}
	_, warnings, err := Resolve("gateway", map[string]string{"HTTP_PORT": "8080"})
	if err != nil || len(warnings) != 1 {
		t.Fatal("legacy alias must warn and remain compatible")
	}
}

func TestCoreRejectsSharedSecretsAndRequiresImpersonationCredential(t *testing.T) {
	base := map[string]string{"TOKAMAK_CORE_DB_DSN": "test-dsn"}
	if _, _, err := Resolve("core", base); err != nil {
		t.Fatal(err)
	}
	base["TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLED"] = "true"
	if _, _, err := Resolve("core", base); err == nil {
		t.Fatal("impersonation must not silently use a fallback signing key")
	}
	base["TOKAMAK_CORE_IMPERSONATION_SIGNING_SECRET"] = strings.Repeat("x", 32)
	if _, _, err := Resolve("core", base); err != nil {
		t.Fatal(err)
	}
	base["JWT_SIGNING_SECRET"] = "shared-secret"
	if _, _, err := Resolve("core", base); err == nil {
		t.Fatal("shared legacy signing secret accepted")
	}
}

func TestProductionAndEnvironmentConflicts(t *testing.T) {
	_, _, err := Resolve("gateway", map[string]string{"TOKAMAK_ENVIRONMENT": "prod"})
	if err == nil {
		t.Fatal("production gateway accepted ephemeral signing")
	}
	_, _, err = Resolve("gateway", map[string]string{"TOKAMAK_ENVIRONMENT": "stag", "ENVIRONMENT": "production"})
	if err == nil {
		t.Fatal("conflicting environment identity accepted")
	}
}

func TestNonFiniteFeatureTuningIsRejected(t *testing.T) {
	for _, value := range []string{"NaN", "nan", "+Inf", "-Infinity"} {
		_, _, err := Resolve("core", map[string]string{
			"TOKAMAK_CORE_DB_DSN":                          "test-dsn",
			"TOKAMAK_CORE_CLAUDE_POOL_UTILIZATION_CEILING": value,
		})
		if err == nil {
			t.Fatal("non-finite feature tuning accepted")
		}
	}
}

func TestCatalogNamesAreUniqueAndServiceScoped(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range ReadCatalog().Entries {
		key := e.Service + "/" + e.Runtime
		if seen[key] {
			t.Errorf("ambiguous mapping %s", key)
		}
		seen[key] = true
		if e.Runtime != "TOKAMAK_ENVIRONMENT" && !strings.HasPrefix(e.Runtime, "TOKAMAK_"+strings.ToUpper(e.Service)+"_") {
			t.Errorf("unscoped runtime name %s", e.Runtime)
		}
		if e.Sensitive && e.Default != nil {
			t.Errorf("secret default in generated catalog: %s", e.Runtime)
		}
	}
}

// prodCoreBase is the minimum a production core has to supply. Every field is a
// production check in its own right (32-char non-default secrets, an explicit
// JWKS URL), so a test that wants to assert ONE thing has to satisfy the rest.
func prodCoreBase() map[string]string {
	return map[string]string{
		"TOKAMAK_ENVIRONMENT":                "prod",
		"TOKAMAK_CORE_DB_DSN":                "postgres://u:p@db:5432/tokamak?sslmode=require",
		"TOKAMAK_CORE_MODEL_PROVIDER_SECRET": "a-real-production-model-provider-key",
		"TOKAMAK_CORE_AUTH_SERVICE_TOKEN":    "a-real-production-auth-service-token",
		"TOKAMAK_CORE_DELEGATION_JWKS_URL":   "http://tokamak-gateway:80/.well-known/tokamak-authz-jwks.json",
	}
}

// The gate this replaces was unconditional: production core could not start at
// all, whatever it was configured with, because the strict checker was not
// wired. It is wired now, so a correctly configured
// production core must resolve.
func TestProductionCoreResolvesOnceRevocationIsStrict(t *testing.T) {
	if _, _, err := Resolve("core", prodCoreBase()); err != nil {
		t.Fatalf("production core rejected with a strict checker wired: %v", err)
	}
}

// The escape hatch is what production must still forbid. Without this, the new
// gate would be strictly weaker than the blanket refusal it replaced: a core
// running the permissive stub would carry a production label while holding a
// checker that structurally cannot refuse anything.
func TestProductionCoreRejectsPermissiveRevocation(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "t"} {
		env := prodCoreBase()
		env["TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION"] = v
		if _, _, err := Resolve("core", env); err == nil {
			t.Fatalf("production core accepted permissive revocation %q", v)
		}
	}
}

// …and the values that mean "off" must not trip it, or an operator who writes
// the flag out explicitly to document that it is disabled gets a refusal for
// doing the clearer thing.
func TestProductionCoreAcceptsExplicitlyDisabledPermissiveRevocation(t *testing.T) {
	for _, v := range []string{"", "0", "false", "FALSE", "f"} {
		env := prodCoreBase()
		env["TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION"] = v
		if _, _, err := Resolve("core", env); err != nil {
			t.Fatalf("production core rejected permissive=%q, which means off: %v", v, err)
		}
	}
}

// A value that is neither must be REFUSED, not quietly read as off. The two
// services disagreed about this before the policy override: billing's reader
// made the generator infer `bool`, so "yes" was an invalid-bool error, while
// core's os.Getenv made it infer `string`, so the same "yes" was normalized to
// "0" and accepted. Same key, same meaning — an operator should not get a
// different answer depending on which binary reads it.
func TestAmbiguousPermissiveRevocationIsRefusedByBoth(t *testing.T) {
	for _, v := range []string{"yes", "on", "maybe"} {
		core := prodCoreBase()
		core["TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION"] = v
		if _, _, err := Resolve("core", core); err == nil {
			t.Fatalf("core accepted an unparseable permissive value %q", v)
		}
		billing := map[string]string{
			"TOKAMAK_ENVIRONMENT":                      "prod",
			"TOKAMAK_BILLING_DB_DSN":                   "postgres://u:p@db:5432/tokamak?sslmode=require",
			"TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION": v,
		}
		if _, _, err := Resolve("billing", billing); err == nil {
			t.Fatalf("billing accepted an unparseable permissive value %q", v)
		}
	}
}

// Billing had this rule already; it now shares the same predicate, so pin that
// the shared helper did not narrow it. "TRUE" slipped through the old
// three-way string comparison against "", "0" and "false".
func TestProductionBillingRejectsPermissiveRevocation(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "t"} {
		env := map[string]string{
			"TOKAMAK_ENVIRONMENT":                      "prod",
			"TOKAMAK_BILLING_DB_DSN":                   "postgres://u:p@db:5432/tokamak?sslmode=require",
			"TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION": v,
		}
		if _, _, err := Resolve("billing", env); err == nil {
			t.Fatalf("production billing accepted permissive revocation %q", v)
		}
	}
}

// The default payment provider is the payments switch. Production loads its
// secret item whole, so a staged provider key on its own must not demand the
// live band; naming a provider does.
func TestProductionBillingBandFollowsDefaultProvider(t *testing.T) {
	env := map[string]string{
		"TOKAMAK_ENVIRONMENT":               "prod",
		"TOKAMAK_BILLING_DB_DSN":            "postgres://u:p@db:5432/tokamak?sslmode=require",
		"TOKAMAK_BILLING_DEPLOYMENT_BAND":   "test",
		"TOKAMAK_BILLING_STRIPE_SECRET_KEY": "sk_live_staged",
		"TOKAMAK_BILLING_AIRWALLEX_API_KEY": "staged",
	}
	if _, _, err := Resolve("billing", env); err != nil {
		t.Fatalf("payments-off production billing refused a staged key: %v", err)
	}
	env["TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER"] = "stripe"
	if _, _, err := Resolve("billing", env); err == nil || !strings.Contains(err.Error(), "PROD_BILLING_DEPLOYMENT_BAND") {
		t.Fatalf("a named provider on the test band must be refused, got %v", err)
	}
	env["TOKAMAK_BILLING_DEPLOYMENT_BAND"] = "live"
	if _, _, err := Resolve("billing", env); err != nil {
		t.Fatalf("a named provider on the live band must resolve: %v", err)
	}
}
