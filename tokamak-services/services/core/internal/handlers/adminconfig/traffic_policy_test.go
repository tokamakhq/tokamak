package adminconfig

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/trafficlimit"
)

func ptr(v int64) *int64 { return &v }

func completeDTO() policyDTO {
	full := limitDTO{Concurrent: ptr(1), RPM: ptr(2), TPM: ptr(3)}
	return policyDTO{
		Organization: full,
		User:         full,
		Team:         full,
		Key:          full,
		Provider:     full,
		Account:      full,
	}
}

func TestToPolicyRequiresEveryField(t *testing.T) {
	// Zero means UNLIMITED, so an omitted field must not be read as zero: that
	// would let a truncated request remove a limit and return 200.
	for _, tc := range []struct {
		name  string
		mutis func(*policyDTO)
		want  string
	}{
		{"organization concurrent", func(p *policyDTO) { p.Organization.Concurrent = nil }, "organization.concurrent is required"},
		{"user rpm", func(p *policyDTO) { p.User.RPM = nil }, "user.rpm is required"},
		{"team tpm", func(p *policyDTO) { p.Team.TPM = nil }, "team.tpm is required"},
		{"key concurrent", func(p *policyDTO) { p.Key.Concurrent = nil }, "key.concurrent is required"},
		{"provider rpm", func(p *policyDTO) { p.Provider.RPM = nil }, "provider.rpm is required"},
		{"account tpm", func(p *policyDTO) { p.Account.TPM = nil }, "account.tpm is required"},
		{"override field", func(p *policyDTO) {
			p.Overrides = map[string]limitDTO{"organization:9": {Concurrent: ptr(1), RPM: ptr(2)}}
		}, "overrides.organization:9.tpm is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dto := completeDTO()
			tc.mutis(&dto)
			_, err := dto.toPolicy()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("toPolicy() error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestToPolicyKeepsAnExplicitZero(t *testing.T) {
	// Unlimited must still be expressible — the requirement is that it be
	// DELIBERATE, not that it be impossible.
	dto := completeDTO()
	dto.Team = limitDTO{Concurrent: ptr(0), RPM: ptr(0), TPM: ptr(0)}
	policy, err := dto.toPolicy()
	if err != nil {
		t.Fatalf("explicit zeros rejected: %v", err)
	}
	if policy.Team != (trafficlimit.Limit{}) {
		t.Fatalf("team = %+v, want all zero", policy.Team)
	}
}

func TestToPolicyMapsEveryScope(t *testing.T) {
	// A copy-paste slip in the scope table would silently leave one scope at
	// its zero value, i.e. unlimited, with nothing else failing.
	dto := policyDTO{
		Organization: limitDTO{ptr(1), ptr(2), ptr(3)},
		User:         limitDTO{ptr(4), ptr(5), ptr(6)},
		Team:         limitDTO{ptr(7), ptr(8), ptr(9)},
		Key:          limitDTO{ptr(10), ptr(11), ptr(12)},
		Provider:     limitDTO{ptr(13), ptr(14), ptr(15)},
		Account:      limitDTO{ptr(16), ptr(17), ptr(18)},
	}
	got, err := dto.toPolicy()
	if err != nil {
		t.Fatal(err)
	}
	want := trafficlimit.Policy{
		Organization: trafficlimit.Limit{Concurrent: 1, RPM: 2, TPM: 3},
		User:         trafficlimit.Limit{Concurrent: 4, RPM: 5, TPM: 6},
		Team:         trafficlimit.Limit{Concurrent: 7, RPM: 8, TPM: 9},
		Key:          trafficlimit.Limit{Concurrent: 10, RPM: 11, TPM: 12},
		Provider:     trafficlimit.Limit{Concurrent: 13, RPM: 14, TPM: 15},
		Account:      trafficlimit.Limit{Concurrent: 16, RPM: 17, TPM: 18},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("toPolicy() =\n %+v\nwant\n %+v", got, want)
	}
}

func TestToPolicyCarriesOverrides(t *testing.T) {
	dto := completeDTO()
	dto.Overrides = map[string]limitDTO{
		"organization:42": {Concurrent: ptr(99), RPM: ptr(98), TPM: ptr(97)},
	}
	got, err := dto.toPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if got.Overrides["organization:42"] != (trafficlimit.Limit{Concurrent: 99, RPM: 98, TPM: 97}) {
		t.Fatalf("overrides = %+v", got.Overrides)
	}
}

func TestPolicySurvivesTheStorageRoundTrip(t *testing.T) {
	// The write path is: DTO -> Policy -> JSON -> override store -> ParsePolicy
	// on the admission path. Anything the page can submit must come back out of
	// that unchanged, or the numbers shown after saving are not the numbers in
	// force.
	dto := completeDTO()
	dto.Organization = limitDTO{ptr(320), ptr(6000), ptr(0)}
	dto.Overrides = map[string]limitDTO{"key:abc": {ptr(1), ptr(1), ptr(1)}}

	policy, err := dto.toPolicy()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := trafficlimit.ParsePolicy(string(encoded))
	if err != nil {
		t.Fatalf("a policy built from a valid request was rejected by the parser: %v", err)
	}
	if !reflect.DeepEqual(parsed, policy) {
		t.Fatalf("round trip changed the policy:\n got %+v\nwant %+v", parsed, policy)
	}
}

func TestOutOfBoundsPolicyIsRefusedBeforeStorage(t *testing.T) {
	// The handler validates by round-tripping through the same parser the
	// admission path uses, so the ceiling applies to the typed endpoint too.
	dto := completeDTO()
	dto.Organization = limitDTO{ptr(trafficlimit.MaxConcurrent + 1), ptr(1), ptr(0)}
	policy, err := dto.toPolicy()
	if err != nil {
		t.Fatalf("toPolicy is a shape check, not a bounds check: %v", err)
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trafficlimit.ParsePolicy(string(encoded)); err == nil {
		t.Fatal("a concurrent limit above the ceiling was accepted")
	}
}

func TestBoundsReportTheDomainNumbers(t *testing.T) {
	// The form disables submission using these; hard-coding them in the
	// response would let the two drift and show a bound the server ignores.
	b := bounds()
	if b.MaxConcurrent != trafficlimit.MaxConcurrent || b.MaxRPM != trafficlimit.MaxRPM ||
		b.MaxTPM != trafficlimit.MaxTPM || b.MaxOverrides != trafficlimit.MaxOverrides {
		t.Fatalf("bounds() = %+v, does not match the domain constants", b)
	}
}

func TestIsHotReadsTheRegistry(t *testing.T) {
	// Regression: this was read from the entry returned by GetEntry, where
	// Reload is a COMPUTED field only the list path decorates. It came back as
	// the zero value, so the page told every operator their save needed a core
	// restart when it applies on the next request.
	entry, ok := adminconfig.RegistryMap[trafficPolicyKey]
	if !ok {
		t.Fatalf("%s is not in the editable registry — the typed endpoint cannot write it", trafficPolicyKey)
	}
	if !entry.Editable {
		t.Fatalf("%s is not editable", trafficPolicyKey)
	}
	if entry.Reload != adminconfig.ReloadHot {
		t.Fatalf("%s reload class = %q, want hot", trafficPolicyKey, entry.Reload)
	}
	if !isHot() {
		t.Fatal("isHot() disagrees with the registry")
	}
}

func TestRegistryValidatorRejectsAnInvalidPolicy(t *testing.T) {
	// The generic /config path writes this key through the overlay validator.
	// Both paths must refuse the same values, or the typed page is only as safe
	// as whichever endpoint the operator happened to use.
	validate := adminconfig.RegistryMap[trafficPolicyKey].Validate
	if validate == nil {
		t.Fatal("no validator on the traffic policy registry entry")
	}
	if err := validate(`{"organization":{"concurrent":-1}}`); err == nil {
		t.Fatal("a negative limit was accepted")
	}
	if err := validate(`{"organization":{"nope":1}}`); err == nil {
		t.Fatal("an unknown field was accepted")
	}
	if err := validate(""); err != nil {
		t.Fatalf("an empty value means the defaults and must be allowed: %v", err)
	}
	if err := validate(`{"organization":{"concurrent":320,"rpm":6000,"tpm":0}}`); err != nil {
		t.Fatalf("a valid policy was rejected: %v", err)
	}
}

func TestLimitDTOUnmarshalDistinguishesMissingFromZero(t *testing.T) {
	var missing limitDTO
	if err := json.Unmarshal([]byte(`{"concurrent":5,"rpm":6}`), &missing); err != nil {
		t.Fatal(err)
	}
	if missing.TPM != nil {
		t.Fatalf("tpm = %v, want nil for an absent field", *missing.TPM)
	}

	var zero limitDTO
	if err := json.Unmarshal([]byte(`{"concurrent":5,"rpm":6,"tpm":0}`), &zero); err != nil {
		t.Fatal(err)
	}
	if zero.TPM == nil || *zero.TPM != 0 {
		t.Fatalf("tpm = %v, want an explicit 0", zero.TPM)
	}
}

func TestCooldownMaxIsEditableAndHot(t *testing.T) {
	// The whole point of moving this onto the page is that a stale cooldown can
	// be shortened WHILE it is holding traffic down. If the key ever slips back
	// to editable-restart, the page would still save it and the operator would
	// still be parked until the next deploy.
	entry, ok := adminconfig.RegistryMap[cooldownMaxKey]
	if !ok {
		t.Fatalf("%s is not in the editable registry — the typed endpoint cannot write it", cooldownMaxKey)
	}
	if !entry.Editable {
		t.Fatalf("%s is not editable", cooldownMaxKey)
	}
	if entry.Reload != adminconfig.ReloadHot {
		t.Fatalf("%s reload class = %q, want hot", cooldownMaxKey, entry.Reload)
	}
	if !isHot() {
		t.Fatal("isHot() disagrees with the registry")
	}
}

func TestCooldownDefaultMatchesTheCatalog(t *testing.T) {
	// "Restore defaults" must put back what the deployment actually ships. The
	// catalog is the source of truth for the default; a hand-written 900 here
	// would keep reporting 15m after someone changed the envDefault.
	raw := adminconfig.RegistryMap[cooldownMaxKey].DefaultValue
	got, err := parseCooldownSeconds(raw)
	if err != nil {
		t.Fatalf("catalog default %q is not a duration: %v", raw, err)
	}
	if got != defaultCooldownMaxSeconds {
		t.Fatalf("catalog default = %ds, handler default = %ds", got, defaultCooldownMaxSeconds)
	}
}

func TestParseCooldownSeconds(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{"", defaultCooldownMaxSeconds, false}, // unset means the shipped default
		{"  ", defaultCooldownMaxSeconds, false},
		{"15m", 900, false},
		{"90s", 90, false},
		{"1h30m", 5400, false},
		{"0s", 0, false},
		{"900", 0, true}, // a bare number is not a duration
		{"soon", 0, true},
	} {
		got, err := parseCooldownSeconds(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseCooldownSeconds(%q) = %d, want an error", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseCooldownSeconds(%q) error = %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseCooldownSeconds(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestValidateCooldownSecondsMatchesWhatTheRouterHonours(t *testing.T) {
	// The endpoint may only accept values trafficlimit.Cooldown will actually
	// apply. It clamps to [MinCooldown, MaxCooldown], so anything outside that
	// would be stored, echoed back to the operator, and then ignored.
	if err := validateCooldownSeconds(-1); err == nil {
		t.Error("a negative cooldown was accepted")
	}
	if err := validateCooldownSeconds(0); err == nil {
		t.Error("zero was accepted, but the router parks a refused scope for at least a second")
	}
	if err := validateCooldownSeconds(maxCooldownSeconds + 1); err == nil {
		t.Error("a cooldown above the ceiling was accepted")
	}
	for _, ok := range []int64{minCooldownSeconds, 60, maxCooldownSeconds} {
		if err := validateCooldownSeconds(ok); err != nil {
			t.Errorf("%ds rejected: %v", ok, err)
		}
	}

	if minCooldownSeconds != int64(trafficlimit.MinCooldown/time.Second) ||
		maxCooldownSeconds != int64(trafficlimit.MaxCooldown/time.Second) {
		t.Fatalf("the endpoint bounds [%d, %d] are not the domain clamps [%s, %s]",
			minCooldownSeconds, maxCooldownSeconds, trafficlimit.MinCooldown, trafficlimit.MaxCooldown)
	}
}

func TestCooldownSurvivesTheStorageRoundTrip(t *testing.T) {
	// The form edits seconds; the store holds the duration string config parses
	// off the environment. A value that does not come back out as itself would
	// show one number after saving and enforce another.
	for _, seconds := range []int64{minCooldownSeconds, 1, 90, 900, maxCooldownSeconds} {
		stored := fmt.Sprintf("%ds", seconds)
		got, err := parseCooldownSeconds(stored)
		if err != nil {
			t.Fatalf("stored %q could not be read back: %v", stored, err)
		}
		if got != seconds {
			t.Fatalf("round trip of %d gave %d (stored as %q)", seconds, got, stored)
		}
		// And the generic /config editor must accept what the typed page writes.
		if err := adminconfig.RegistryMap[cooldownMaxKey].Validate(stored); err != nil {
			t.Fatalf("the registry validator refused %q, which this endpoint stores: %v", stored, err)
		}
	}
}

func TestRegistryValidatorRejectsAnInvalidCooldown(t *testing.T) {
	// Both write paths must refuse the same values, or the typed page is only
	// as safe as whichever endpoint the operator happened to use.
	validate := adminconfig.RegistryMap[cooldownMaxKey].Validate
	if validate == nil {
		t.Fatal("no validator on the cooldown registry entry")
	}
	// "16m" is the interesting one: it is a perfectly good duration that the
	// router would silently clamp back to 15m, so storing it would mean the
	// configured value and the enforced value disagree.
	for _, bad := range []string{"", "900", "-5m", "0s", "16m", "24h", "forever"} {
		if err := validate(bad); err == nil {
			t.Errorf("validator accepted %q", bad)
		}
	}
	for _, good := range []string{"15m", "1s", "90s", "5m"} {
		if err := validate(good); err != nil {
			t.Errorf("validator rejected %q: %v", good, err)
		}
	}
}

func TestBoundsReportTheCooldownRange(t *testing.T) {
	b := bounds()
	if b.MinCooldownSeconds != int64(adminconfig.MinInferenceCooldown/time.Second) ||
		b.MaxCooldownSeconds != int64(adminconfig.MaxInferenceCooldown/time.Second) {
		t.Fatalf("bounds() cooldown range = [%d, %d], does not match the domain clamps",
			b.MinCooldownSeconds, b.MaxCooldownSeconds)
	}
}

func TestCooldownIsOptionalOnTheWire(t *testing.T) {
	// Unlike a limit, an omitted cooldown is NOT an error: it means "leave the
	// stored one alone", which keeps a client that predates this field working
	// and makes a truncated request safe rather than destructive.
	var absent policyDTO
	if err := json.Unmarshal([]byte(`{"organization":{"concurrent":1,"rpm":1,"tpm":1}}`), &absent); err != nil {
		t.Fatal(err)
	}
	if absent.CooldownMaxSeconds != nil {
		t.Fatalf("cooldown_max_seconds = %d, want nil for an absent field", *absent.CooldownMaxSeconds)
	}

	// An out-of-range value must reach the handler as a value, not as silence:
	// it has to be REFUSED, and an absent field cannot be told from a zero one
	// without the pointer.
	var zero policyDTO
	if err := json.Unmarshal([]byte(`{"cooldown_max_seconds":0}`), &zero); err != nil {
		t.Fatal(err)
	}
	if zero.CooldownMaxSeconds == nil || *zero.CooldownMaxSeconds != 0 {
		t.Fatalf("cooldown_max_seconds = %v, want an explicit 0", zero.CooldownMaxSeconds)
	}
	if err := validateCooldownSeconds(*zero.CooldownMaxSeconds); err == nil {
		t.Fatal("an explicit zero reached validation and was accepted")
	}
}

func TestEnforcementSwitchesTravelThroughTheTypedEndpoint(t *testing.T) {
	// The switches are only useful if they survive DTO -> Policy -> JSON ->
	// override store -> ParsePolicy. A switch lost anywhere on that path would
	// be saved, echoed back, and enforce anyway.
	dto := completeDTO()
	dto.Enforce = trafficlimit.Enforcement{DisableCooldown: true, DisableRate: true}

	policy, err := dto.toPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if policy.Enforce != dto.Enforce {
		t.Fatalf("toPolicy dropped the switches: %+v", policy.Enforce)
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := trafficlimit.ParsePolicy(string(encoded))
	if err != nil {
		t.Fatalf("a policy with switches was rejected by the parser: %v", err)
	}
	if stored.Enforce != dto.Enforce {
		t.Fatalf("the round trip changed the switches: %+v, want %+v", stored.Enforce, dto.Enforce)
	}
}

func TestAnOmittedEnforceBlockEnforcesEverything(t *testing.T) {
	// This is the shape that must not be able to turn a safety control off: a
	// body with no "enforce" at all — an older client, a hand-written curl, a
	// truncated request. Plain bools named as DISABLES make the zero value the
	// safe one.
	var req policyDTO
	if err := json.Unmarshal([]byte(`{"organization":{"concurrent":1,"rpm":1,"tpm":1}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Enforce != (trafficlimit.Enforcement{}) {
		t.Fatalf("an absent enforce block decoded to %+v", req.Enforce)
	}

	dto := completeDTO()
	policy, err := dto.toPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if policy.Enforce != (trafficlimit.Enforcement{}) {
		t.Fatalf("a request with no switches produced %+v, want everything enforced", policy.Enforce)
	}
}

func TestTheRegistryValidatorAcceptsTheSwitches(t *testing.T) {
	// The generic /config editor writes the same key. A validator that did not
	// know the field would refuse the value the typed page stores.
	validate := adminconfig.RegistryMap[trafficPolicyKey].Validate
	if err := validate(`{"enforce":{"disable_cooldown":true}}`); err != nil {
		t.Fatalf("a policy naming a switch was rejected: %v", err)
	}
	if err := validate(`{"enforce":{"disable_nothing":true}}`); err == nil {
		t.Fatal("an unknown switch was accepted")
	}
}
