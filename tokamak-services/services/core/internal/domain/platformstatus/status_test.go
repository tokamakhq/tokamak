package platformstatus

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"tokamak/contract/configenv"
	"tokamak/core/internal/domain/adminconfig"
)

var now = time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

// report builds a service report the way configenv.BuildReport would: every
// catalog entry of the service, at its default, with the given settings
// applied. A sensitive setting carries no value, only its state.
func report(service, version string, settings map[string]string) configenv.Report {
	result := configenv.Report{Service: service, Environment: "prod", ImageVersion: version, Pod: service + "-0"}
	for _, entry := range configenv.ReadCatalog().Entries {
		if entry.Service != service {
			continue
		}
		next := configenv.ReportRow{Name: entry.Runtime, Sensitive: entry.Sensitive, State: "optional-unset", Source: "default"}
		if entry.Default != nil && !entry.Sensitive {
			value := *entry.Default
			next.State, next.Value = "default", &value
		}
		if value, ok := settings[entry.Runtime]; ok {
			next.State, next.Source = "set", "deployment"
			if entry.Sensitive {
				next.Value = nil
			} else {
				copied := value
				next.Value = &copied
			}
		}
		result.Rows = append(result.Rows, next)
	}
	return result
}

func observed(r configenv.Report) adminconfig.ObservedReport {
	return adminconfig.ObservedReport{Report: r, ObservedAt: now.Add(-30 * time.Second)}
}

const secret = "set"

// healthy is a fully wired production deployment.
func healthy() Inputs {
	open := int64(0)
	ok := Probe{OK: true, LatencyMS: 3}
	return Inputs{
		Environment: "prod", Now: now,
		Reports: []adminconfig.ObservedReport{
			observed(report("core", "v1.2.3", map[string]string{
				"TOKAMAK_CORE_DB_DSN": secret, "TOKAMAK_CORE_AUTH_SERVICE_TOKEN": secret,
				"TOKAMAK_CORE_BILLING_MODE": "AUTHORITY", "TOKAMAK_CORE_BILLING_URL": "http://billing:8093",
				"TOKAMAK_CORE_BILLING_SERVICE_TOKEN": secret, "TOKAMAK_CORE_MODEL_PROVIDER_SECRET": secret,
				"TOKAMAK_CORE_KEYCLOAK_ENABLED": "true", "TOKAMAK_CORE_OIDC_BASE_URL": "https://id.example",
				"TOKAMAK_CORE_OIDC_REALM": "jan", "TOKAMAK_CORE_DELEGATION_JWKS_URL": "http://gateway:8080/.well-known/jwks.json",
				"TOKAMAK_CORE_MEDIA_S3_BUCKET": "media", "TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET": secret,
				"TOKAMAK_CORE_ARCHIVE_S3_BUCKET": "archive",
			})),
			observed(report("auth", "v1.2.3", map[string]string{
				"TOKAMAK_AUTH_DB_DSN": secret, "TOKAMAK_AUTH_JWT_SIGNING_SECRET": secret,
				"TOKAMAK_AUTH_KEYCLOAK_ENABLED": "true", "TOKAMAK_AUTH_KEYCLOAK_ISSUER": "https://id.example/realms/tokamak",
				"TOKAMAK_AUTH_KEYCLOAK_JWKS_URL": "https://id.example/realms/tokamak/certs",
			})),
			observed(report("billing", "v1.2.3", map[string]string{
				"TOKAMAK_BILLING_INTERNAL_TOKENS": secret, "TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER": "stripe",
				"TOKAMAK_BILLING_STRIPE_SECRET_KEY": secret, "TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET": secret,
				"TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY": secret, "TOKAMAK_BILLING_DEPLOYMENT_BAND": "live",
				"TOKAMAK_BILLING_DELEGATION_JWKS_URL": "http://gateway:8080/.well-known/jwks.json",
			})),
			observed(report("gateway", "v1.2.3", map[string]string{
				"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY": secret, "TOKAMAK_GATEWAY_RATELIMIT_MODE": "enforce",
				"TOKAMAK_GATEWAY_BILLING_URL": "http://billing:8093",
			})),
		},
		Pairs: map[string]string{pairBillingService: "matches-observed-pods"},
		Probes: map[string]Probe{
			ProbeCoreDatabase: ok, ProbeAuthReady: ok, ProbeBillingReady: ok, ProbeGatewayJWKS: ok, ProbeOIDCJWKS: ok,
		},
		Catalog:      &CatalogCounts{ActiveProviders: 3, Providers: 3, ActiveProviderModels: 40},
		SignIn:       &SignIn{Effective: map[string]bool{}, Capable: map[string]bool{"password": true}},
		OpenBreakers: &open,
	}
}

func feature(t *testing.T, snapshot Snapshot, id string) Feature {
	t.Helper()
	for _, candidate := range snapshot.Features {
		if candidate.ID == id {
			return candidate
		}
	}
	t.Fatalf("feature %s missing", id)
	return Feature{}
}

func TestHealthyDeploymentIsOperational(t *testing.T) {
	snapshot := Evaluate(healthy())
	for _, candidate := range snapshot.Features {
		if candidate.Status != StatusOperational && candidate.Status != StatusDisabled {
			t.Errorf("%s: status %s (%s)", candidate.ID, candidate.Status, candidate.Summary)
		}
	}
	for _, service := range snapshot.Services {
		if service.Status != StatusOperational {
			t.Errorf("service %s: %s (%s)", service.Service, service.Status, service.Detail)
		}
	}
	if snapshot.Status != StatusOperational {
		t.Fatalf("overall %s", snapshot.Status)
	}
	payments := feature(t, snapshot, "payments")
	if payments.Enabled != Yes || payments.Configured != Yes || payments.Correct != Yes {
		t.Fatalf("payments triad: %+v", payments)
	}
	if feature(t, snapshot, "claude-pool").Status != StatusDisabled {
		t.Fatal("claude pool is off in this deployment")
	}
}

func TestMisconfigurationsAreNamed(t *testing.T) {
	in := healthy()
	in.Pairs[pairBillingService] = "mismatch"
	in.Reports[2] = observed(report("billing", "v1.2.3", map[string]string{
		"TOKAMAK_BILLING_INTERNAL_TOKENS": secret, "TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER": "stripe",
		"TOKAMAK_BILLING_STRIPE_SECRET_KEY": secret, "TOKAMAK_BILLING_DEPLOYMENT_BAND": "test",
		"TOKAMAK_BILLING_DELEGATION_JWKS_URL": "http://gateway:8080/jwks",
	}))
	in.Reports[1].Report.Rows = withValue(in.Reports[1].Report.Rows, "TOKAMAK_AUTH_PREVIEW_AUTH_MODE", "local")
	snapshot := Evaluate(in)

	ledger := feature(t, snapshot, "billing-ledger")
	if ledger.Status != StatusFailing || ledger.Configured != Yes || ledger.Correct != No {
		t.Fatalf("token mismatch is a live failure: %+v", ledger)
	}
	payments := feature(t, snapshot, "payments")
	if payments.Status != StatusMisconfigured || payments.Configured != No {
		t.Fatalf("missing webhook secret and a test band in prod: %+v", payments)
	}
	if !strings.Contains(payments.Summary, "webhook") {
		t.Fatalf("summary names the first failing check: %q", payments.Summary)
	}
	if preview := feature(t, snapshot, "preview-login"); preview.Status != StatusMisconfigured {
		t.Fatalf("preview login in prod: %+v", preview)
	}
	if !strings.Contains(ledger.Summary, "not one billing accepts") {
		t.Fatalf("token mismatch is described as a refused token: %q", ledger.Summary)
	}
	if snapshot.Status != StatusFailing {
		t.Fatalf("overall %s", snapshot.Status)
	}
}

func TestMissingEvidenceIsUnknownNotBroken(t *testing.T) {
	in := healthy()
	in.Reports = in.Reports[:1] // only core reported
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_BILLING_MODE", "DISABLED")
	in.Probes = map[string]Probe{ProbeCoreDatabase: {OK: true}, ProbeBillingReady: {Skipped: true, Detail: "no billing URL"}}
	in.SignIn, in.Catalog = nil, nil
	snapshot := Evaluate(in)

	if got := feature(t, snapshot, "password-login").Status; got != StatusUnknown {
		t.Fatalf("sign-in state unreadable: %s", got)
	}
	if got := feature(t, snapshot, "payments").Status; got != StatusDisabled {
		t.Fatalf("billing not observed and DISABLED: %s", got)
	}
	if got := feature(t, snapshot, "model-catalog").Correct; got != Unknown {
		t.Fatalf("catalog unreadable: %s", got)
	}
	for _, service := range snapshot.Services {
		switch service.Service {
		case "billing":
			if service.Status != StatusDisabled {
				t.Fatalf("billing not wired: %+v", service)
			}
		case "auth", "gateway":
			if service.Status != StatusUnknown {
				t.Fatalf("%s not observed: %+v", service.Service, service)
			}
		}
	}
}

func TestReplicaAndReleaseDrift(t *testing.T) {
	in := healthy()
	second := report("core", "v1.2.4", nil)
	second.Pod = "core-1"
	in.Reports = append(in.Reports, observed(second))
	snapshot := Evaluate(in)
	if got := feature(t, snapshot, "release-alignment"); got.Status != StatusDegraded || !strings.Contains(got.Summary, "v1.2.4") {
		t.Fatalf("release drift: %+v", got)
	}
	for _, service := range snapshot.Services {
		if service.Service == "core" && (service.Status != StatusDegraded || len(service.ImageVersions) != 2) {
			t.Fatalf("core replicas disagree: %+v", service)
		}
	}
}

// A pod a rolling deploy replaced is not drift once it stops reporting.
func TestReplacedPodsAreNotDrift(t *testing.T) {
	in := healthy()
	old := observed(report("core", "v1.2.2", map[string]string{"TOKAMAK_CORE_ARCHIVE_ENABLED": "true"}))
	old.Report.Pod, old.ObservedAt = "core-old", now.Add(-10*time.Minute)
	in.Reports = append(in.Reports, old)
	snapshot := Evaluate(in)
	if got := feature(t, snapshot, "release-alignment"); got.Status != StatusOperational {
		t.Fatalf("replaced pod counted as drift: %+v", got)
	}
	for _, service := range snapshot.Services {
		if service.Service == "core" && (service.Status != StatusOperational || service.Pods != 1 || service.StalePods != 1) {
			t.Fatalf("core: %+v", service)
		}
	}
}

func TestReportReadFailureIsSurfaced(t *testing.T) {
	in := healthy()
	in.Reports, in.ReportsError = nil, "database unavailable"
	snapshot := Evaluate(in)
	if len(snapshot.Notices) != 1 || !strings.Contains(snapshot.Notices[0], "database unavailable") {
		t.Fatalf("notices: %v", snapshot.Notices)
	}
	if got := feature(t, snapshot, "core-api"); !strings.Contains(got.Summary, "could not be read") {
		t.Fatalf("summary names the read failure: %q", got.Summary)
	}
}

func TestStaleReportsAreNotEvidence(t *testing.T) {
	in := healthy()
	for index := range in.Reports {
		in.Reports[index].Stale = true
	}
	snapshot := Evaluate(in)
	if got := feature(t, snapshot, "oidc").Status; got != StatusUnknown {
		t.Fatalf("stale reports: %s", got)
	}
}

func TestPublicSummaryCarriesNoDetail(t *testing.T) {
	in := healthy()
	in.Probes[ProbeCoreDatabase] = Probe{Detail: "dial tcp 10.0.0.5:5432: connection refused"}
	public := Public(Evaluate(in))
	if public.Status != PublicMajorOutage {
		t.Fatalf("database down: %s", public.Status)
	}
	raw, _ := json.Marshal(public)
	for _, leak := range []string{"10.0.0.5", "TOKAMAK_", "v1.2.3", "pod", "detail"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("public status leaks %q: %s", leak, raw)
		}
	}
	ids := []string{}
	for _, component := range public.Components {
		ids = append(ids, component.ID+"="+component.Status)
	}
	if got := strings.Join(ids, ","); got != "api=major_outage,auth=operational,billing=operational" {
		t.Fatalf("components: %s", got)
	}
}

func TestSingleSignOnFollowsCore(t *testing.T) {
	in := healthy()
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_KEYCLOAK_ENABLED", "false")
	if got := feature(t, Evaluate(in), "oidc"); got.Status != StatusDisabled || !strings.Contains(got.Checks[0].Detail, "auth still validates") {
		t.Fatalf("preview stack with auth validating: %+v", got)
	}
	in = healthy()
	in.Reports[1].Report.Rows = withValue(in.Reports[1].Report.Rows, "TOKAMAK_AUTH_KEYCLOAK_ENABLED", "false")
	if got := feature(t, Evaluate(in), "oidc"); got.Status != StatusMisconfigured {
		t.Fatalf("core offers SSO auth refuses: %+v", got)
	}
}

// Core upper-cases TOKAMAK_BILLING_MODE, but the report carries the raw value.
func TestBillingModeIgnoresCase(t *testing.T) {
	in := healthy()
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_BILLING_MODE", "disabled")
	snapshot := Evaluate(in)
	for _, id := range []string{"billing-ledger", "overage-breaker"} {
		if got := feature(t, snapshot, id).Status; got != StatusDisabled {
			t.Fatalf("%s with mode \"disabled\": %s", id, got)
		}
	}
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_BILLING_MODE", "shadow")
	if got := feature(t, Evaluate(in), "billing-ledger"); got.Enabled != Yes || got.Summary != "Mode SHADOW" {
		t.Fatalf("mode \"shadow\": %+v", got)
	}
}

func TestPreviewLoginFailsInStag(t *testing.T) {
	in := healthy()
	in.Environment = "stag"
	in.Reports[1].Report.Rows = withValue(in.Reports[1].Report.Rows, "TOKAMAK_AUTH_PREVIEW_AUTH_MODE", " Local ")
	if got := feature(t, Evaluate(in), "preview-login").Status; got != StatusMisconfigured {
		t.Fatalf("preview login in stag (auth matches the mode case-insensitively): %s", got)
	}
}

// Enum settings read the way their service parses them.
func TestEnumSettingsIgnoreCase(t *testing.T) {
	in := healthy()
	in.Reports[2].Report.Rows = withValue(in.Reports[2].Report.Rows, "TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER", "Stripe")
	in.Reports[2].Report.Rows = withValue(in.Reports[2].Report.Rows, "TOKAMAK_BILLING_DEPLOYMENT_BAND", "Live")
	in.Reports[3].Report.Rows = withValue(in.Reports[3].Report.Rows, "TOKAMAK_GATEWAY_RATELIMIT_MODE", "ENFORCE")
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_MEDIA_STORAGE_BACKEND", "S3")
	snapshot := Evaluate(in)
	for _, id := range []string{"payments", "gateway", "media-storage"} {
		if got := feature(t, snapshot, id); got.Status != StatusOperational {
			t.Errorf("%s: %s (%s)", id, got.Status, got.Summary)
		}
	}
}

// A rotation pair "mismatches" when the rotation key equals the current one.
func TestRotationMismatchSaysTheKeysAreEqual(t *testing.T) {
	in := healthy()
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_MODEL_PROVIDER_SECRET_PREVIOUS", secret)
	in.Pairs[pairProviderSecret] = "mismatch"
	got := feature(t, Evaluate(in), "model-catalog")
	if got.Status != StatusFailing || !strings.Contains(got.Summary, "same fingerprint as the current one") {
		t.Fatalf("rotation no-op: %+v", got)
	}
}

func TestBootstrapProviderNeedsItsURL(t *testing.T) {
	in := healthy()
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_REMOTE_LLM_ENABLED", "true")
	if got := feature(t, Evaluate(in), "remote-llm"); got.Status != StatusDisabled {
		t.Fatalf("switch without URL registers nothing: %+v", got)
	}
}

func TestPublicOmitsDisabledBilling(t *testing.T) {
	in := healthy()
	in.Probes[ProbeBillingReady] = Probe{OK: true} // billing runs, core does not use it
	in.Reports = in.Reports[:2]
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_BILLING_MODE", "DISABLED")
	for _, component := range Public(Evaluate(in)).Components {
		if component.ID == "billing" {
			t.Fatalf("billing is not part of this deployment: %+v", component)
		}
	}
}

// Every setting a rule reads must exist in the configuration catalog: a
// misspelt name would otherwise read as "unset" and report a false outage.
func TestEverySettingIsInTheCatalog(t *testing.T) {
	known := map[string]bool{}
	for _, entry := range configenv.ReadCatalog().Entries {
		known[entry.Runtime], known[entry.Key] = true, true
	}
	source, err := os.ReadFile("features.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`"(TOKAMAK_[A-Z0-9_]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(names) < 40 {
		t.Fatalf("found only %d setting names; did the pattern break?", len(names))
	}
	for _, match := range names {
		if !known[match[1]] {
			t.Errorf("%s is not a catalog setting", match[1])
		}
	}
	for _, service := range Services {
		for _, key := range []string{"OTEL_ENABLED", "PYROSCOPE_ENABLED"} {
			if name := "TOKAMAK_" + strings.ToUpper(service) + "_" + key; !known[name] {
				t.Errorf("%s is not a catalog setting", name)
			}
		}
	}
	if !known[poolEncryptionKey+"_PREVIOUS"] {
		t.Error("Claude Pool previous key is not a catalog setting")
	}
	for _, def := range definitions {
		if !contains(Groups, def.group) {
			t.Errorf("%s: unknown group %q", def.id, def.group)
		}
	}
}

func withValue(rows []configenv.ReportRow, name, value string) []configenv.ReportRow {
	result := append([]configenv.ReportRow(nil), rows...)
	for index := range result {
		if result[index].Name == name {
			copied := value
			result[index].Value, result[index].State = &copied, "set"
		}
	}
	return result
}

// The catalog sync mode is an enum setting: inbox is on, any other value is
// off, and an unreported value is unknown.
func TestCatalogSyncModeSetting(t *testing.T) {
	in := healthy()
	if got := feature(t, Evaluate(in), "catalog-sync-inbox"); got.Enabled != No || got.Status != StatusDisabled {
		t.Fatalf("default legacy: %+v", got)
	}
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_CATALOG_SYNC_MODE", " Inbox ")
	if got := feature(t, Evaluate(in), "catalog-sync-inbox"); got.Enabled != Yes {
		t.Fatalf("inbox: %+v", got)
	}
	in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_CATALOG_SYNC_MODE", "")
	if got := feature(t, Evaluate(in), "catalog-sync-inbox"); got.Enabled != Unknown {
		t.Fatalf("unset: %+v", got)
	}
}

// The price source is an enum setting: offerings is on, legacy and shadow are
// off, and an unreported value is unknown.
func TestPriceSourceSetting(t *testing.T) {
	in := healthy()
	for value, want := range map[string]Tri{"legacy": No, " Shadow ": No, "OFFERINGS": Yes, "": Unknown} {
		in.Reports[0].Report.Rows = withValue(in.Reports[0].Report.Rows, "TOKAMAK_CORE_PRICE_SOURCE", value)
		if got := feature(t, Evaluate(in), "price-source-offerings"); got.Enabled != want {
			t.Fatalf("%q: %+v, want %v", value, got, want)
		}
	}
}
