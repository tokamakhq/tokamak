package usagelimits

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestSubjectKeyUsesSharedUnlessPolicyOrAllocationIsPerUser(t *testing.T) {
	subject := Subject{UserID: 42}

	if got := SubjectKey(Policy{ScopeKind: ScopePlatform, Allocation: AllocationShared}, subject); got != SharedSubjectKey {
		t.Fatalf("expected shared platform subject key, got %q", got)
	}

	if got := SubjectKey(Policy{ScopeKind: ScopeOrganization, Allocation: AllocationPerUser}, subject); got != "user:42" {
		t.Fatalf("expected per-user org subject key, got %q", got)
	}

	if got := SubjectKey(Policy{ScopeKind: ScopeUser, Allocation: AllocationShared}, subject); got != "user:42" {
		t.Fatalf("expected user policy subject key, got %q", got)
	}
}

func TestAmountNormalizeDefaultsToOneRequestAndNonNegativeUsage(t *testing.T) {
	got := Amount{
		Requests:    0,
		TotalTokens: -10,
		CostUSD:     decimal.NewFromInt(-5),
	}.Normalize()

	if got.Requests != 1 {
		t.Fatalf("expected default request count 1, got %d", got.Requests)
	}
	if got.TotalTokens != 0 {
		t.Fatalf("expected negative tokens to clamp to zero, got %d", got.TotalTokens)
	}
	if !got.CostUSD.Equal(decimal.Zero) {
		t.Fatalf("expected negative cost to clamp to zero, got %s", got.CostUSD.String())
	}
}

func TestNormalizeStringPtrTrimsAndClearsEmptyValues(t *testing.T) {
	raw := "  anthropic  "
	got := NormalizeStringPtr(&raw)
	if got == nil || *got != "anthropic" {
		t.Fatalf("expected trimmed value, got %#v", got)
	}

	empty := "   "
	if got := NormalizeStringPtr(&empty); got != nil {
		t.Fatalf("expected empty value to normalize to nil, got %#v", got)
	}
}

func TestSubjectUserIDParsesOnlyUserSubjects(t *testing.T) {
	for key, want := range map[string]uint{"user:194361": 194361, "user:1": 1} {
		if got, ok := SubjectUserID(key); !ok || got != want {
			t.Fatalf("SubjectUserID(%q) = %d, %v; want %d", key, got, ok, want)
		}
	}
	for _, key := range []string{"shared", "user:", "user:0", "user:-1", "user:+5", "user:12a", "user: 12", "tag:user:5", "user:99999999999999999999999"} {
		if got, ok := SubjectUserID(key); ok {
			t.Fatalf("SubjectUserID(%q) = %d, true; want false", key, got)
		}
	}
	// Round-trips what admission writes for a per-member budget.
	key := SubjectKey(Policy{ScopeKind: ScopeOrganization, Allocation: AllocationPerUser}, Subject{UserID: 194361})
	if got, ok := SubjectUserID(key); !ok || got != 194361 {
		t.Fatalf("round trip %q = %d, %v", key, got, ok)
	}
}
