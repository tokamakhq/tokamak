package trafficlimit

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The limits became an admin-editable runtime setting. These cover the two
// properties that makes true: the service must READ the policy per decision
// rather than capture it, and the parser must refuse a value no operator
// could have meant.

func TestNewLiveReadsThePolicyPerBucket(t *testing.T) {
	current := DefaultPolicy()
	svc := NewLive(nil, func() Policy { return current }, func() string { return "id" })

	if got := svc.Bucket("organization", "1").Limit.Concurrent; got != 32 {
		t.Fatalf("seed organization concurrent = %d, want 32", got)
	}

	// The edit an administrator makes on the settings page: no reconstruction,
	// no restart. A value copy taken in the constructor would keep answering 32.
	current.Organization = Limit{Concurrent: 320, RPM: 6000}
	if got := svc.Bucket("organization", "1").Limit.Concurrent; got != 320 {
		t.Fatalf("after edit organization concurrent = %d, want 320 — the policy was captured, not read", got)
	}
	if got := svc.Bucket("organization", "1").Limit.RPM; got != 6000 {
		t.Fatalf("after edit organization rpm = %d, want 6000", got)
	}
}

func TestNewLiveWithoutSourceServesDefaults(t *testing.T) {
	// An unwired source must not panic on the admission path; the defaults are
	// the safe answer because they are the tightest.
	svc := NewLive(nil, nil, func() string { return "id" })
	if got := svc.Bucket("user", "7").Limit; got != (Limit{8, 120, 0}) {
		t.Fatalf("user limit = %+v, want the default %+v", got, Limit{8, 120, 0})
	}
}

func TestNewKeepsAFixedPolicy(t *testing.T) {
	// The static constructor still exists for callers that genuinely have one
	// policy; it must not observe later mutation of the value passed in.
	p := DefaultPolicy()
	svc := New(nil, p, func() string { return "id" })
	p.Team = Limit{Concurrent: 999}
	if got := svc.Bucket("team", "3").Limit.Concurrent; got != 16 {
		t.Fatalf("team concurrent = %d, want the captured 16", got)
	}
}

func TestOverridesBeatTheScopeDefault(t *testing.T) {
	policy := DefaultPolicy()
	policy.Overrides = map[string]Limit{"organization:42": {Concurrent: 1, RPM: 2, TPM: 3}}
	svc := NewLive(nil, func() Policy { return policy }, func() string { return "id" })

	if got := svc.Bucket("organization", "42").Limit; got != (Limit{1, 2, 3}) {
		t.Fatalf("override not applied: %+v", got)
	}
	if got := svc.Bucket("organization", "43").Limit.Concurrent; got != 32 {
		t.Fatalf("unrelated scope took the override: %d", got)
	}
}

func TestParsePolicyRejectsValuesAboveTheCeiling(t *testing.T) {
	// The ceiling exists because the setting is now editable online: a mistyped
	// extra zero would otherwise lift admission control the moment it saved.
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"concurrent", fmt.Sprintf(`{"organization":{"concurrent":%d}}`, MaxConcurrent+1), "concurrent limit"},
		{"rpm", fmt.Sprintf(`{"user":{"rpm":%d}}`, MaxRPM+1), "rpm limit"},
		{"tpm", fmt.Sprintf(`{"team":{"tpm":%d}}`, MaxTPM+1), "tpm limit"},
		{"override", fmt.Sprintf(`{"overrides":{"organization:1":{"concurrent":%d}}}`, MaxConcurrent+1), "concurrent limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePolicy(tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParsePolicy(%s) error = %v, want one mentioning %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestParsePolicyAcceptsTheCeilingItself(t *testing.T) {
	raw := fmt.Sprintf(`{"organization":{"concurrent":%d,"rpm":%d,"tpm":%d}}`, MaxConcurrent, MaxRPM, MaxTPM)
	if _, err := ParsePolicy(raw); err != nil {
		t.Fatalf("the bound itself must be allowed: %v", err)
	}
}

func TestParsePolicyRejectsTooManyOverrides(t *testing.T) {
	overrides := make(map[string]Limit, MaxOverrides+1)
	for i := 0; i <= MaxOverrides; i++ {
		overrides[fmt.Sprintf("organization:%d", i)] = Limit{Concurrent: 1}
	}
	raw, err := json.Marshal(Policy{Overrides: overrides})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePolicy(string(raw)); err == nil || !strings.Contains(err.Error(), "overrides") {
		t.Fatalf("error = %v, want one mentioning overrides", err)
	}
}

func TestParsePolicyEmptyMeansDefaults(t *testing.T) {
	// The setting being unset is not "no limits": it is the shipped policy.
	got, err := ParsePolicy("")
	if err != nil {
		t.Fatal(err)
	}
	if got.Organization != (Limit{32, 600, 0}) || got.Key != (Limit{4, 60, 0}) {
		t.Fatalf("empty policy = %+v, want the defaults", got)
	}
}

func TestParsePolicyRoundTripsTheProductionShape(t *testing.T) {
	// The value deployed today, so a save from the admin page cannot produce
	// something the parser then refuses.
	raw := `{"organization":{"concurrent":320,"rpm":6000,"tpm":0},"user":{"concurrent":80,"rpm":1200,"tpm":0},` +
		`"team":{"concurrent":160,"rpm":3000,"tpm":0},"key":{"concurrent":320,"rpm":4800,"tpm":0},` +
		`"provider":{"concurrent":160,"rpm":6000,"tpm":0},"account":{"concurrent":320,"rpm":4800,"tpm":0}}`
	parsed, err := ParsePolicy(raw)
	if err != nil {
		t.Fatalf("production policy rejected: %v", err)
	}
	if parsed.Organization != (Limit{320, 6000, 0}) || parsed.Provider != (Limit{160, 6000, 0}) {
		t.Fatalf("parsed = %+v", parsed)
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParsePolicy(string(encoded))
	if err != nil {
		t.Fatalf("re-encoded policy rejected: %v", err)
	}
	if !reflect.DeepEqual(again, parsed) {
		t.Fatalf("round trip changed the policy:\n got %+v\nwant %+v", again, parsed)
	}
}
