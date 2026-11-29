package delegation

import (
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/contract/billingcontract"
)

// TestBillingClaimWireNamesMatchContract pins the JSON names of the A2b
// claims against the contract projection. The two are edited in different
// packages by different PRs; without this, a rename in one place would ship a
// claim nobody reads and a reader looking for a claim nobody mints — a
// failure mode that is invisible to every unit test on either side.
func TestBillingClaimWireNamesMatchContract(t *testing.T) {
	raw, err := json.Marshal(Claims{
		TokamakPrincipalAPIKeyID:        "key-1",
		TokamakPrincipalCredentialClass: "inference",
		TokamakBillingSubjectID:         "org_0123456789abcdef",
	})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	for name, want := range map[string]string{
		billingcontract.ClaimCredentialID:     "key-1",
		billingcontract.ClaimCredentialClass:  "inference",
		billingcontract.ClaimBillingSubjectID: "org_0123456789abcdef",
	} {
		got, ok := decoded[name]
		if !ok {
			t.Errorf("claim %q absent from the marshaled payload", name)
			continue
		}
		if got != want {
			t.Errorf("claim %q = %v, want %q", name, got, want)
		}
	}
}

// TestBillingClaimsAreOmittedWhenEmpty keeps the additions additive: an
// unbound principal, or a session bearer, must produce a payload with NO
// billing claim rather than one carrying an empty string. A present-but-empty
// claim and an absent claim decode identically in Go but not in every
// consumer, and PB-3 keys "free-models-only" on absence.
func TestBillingClaimsAreOmittedWhenEmpty(t *testing.T) {
	raw, err := json.Marshal(Claims{TokamakPrincipalType: PrincipalUser})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	for _, name := range []string{
		billingcontract.ClaimBillingSubjectID,
		billingcontract.ClaimCredentialClass,
		billingcontract.ClaimCredentialID,
	} {
		if _, present := decoded[name]; present {
			t.Errorf("claim %q must be omitted when empty", name)
		}
	}
}

// TestBillingClaimsDoNotRelaxTheTTLCap is PB-11 as a test: the additions are
// data, not policy, and must not move MaxTTLSeconds.
func TestBillingClaimsDoNotRelaxTheTTLCap(t *testing.T) {
	if MaxTTLSeconds != 300 {
		t.Fatalf("MaxTTLSeconds = %d, want 300 (PB-11: claim additions may not relax the cap)", MaxTTLSeconds)
	}
	var claims Claims
	claims.RegisteredClaims = jwt.RegisteredClaims{}
	if claims.TokamakBillingSubjectID != "" {
		t.Fatal("zero-value Claims must carry no billing subject")
	}
}
