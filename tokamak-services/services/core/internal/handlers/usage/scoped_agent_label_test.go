package usage

import (
	"testing"

	"tokamak/core/internal/domain/tokenusage"
)

// The scoped member listing (the platform console's organization usage tab)
// carries an agent's name and kind: an agent has no email, so without them it
// reads as a nameless "User <id>".
func TestScopedMemberRowCarriesAgentLabel(t *testing.T) {
	got := toAdminUserUsageDetailValue(tokenusage.UserUsageDetail{UserID: "50", Name: "invoice-reader", PrincipalKind: tokenusage.PrincipalKindAgent})
	if got.Name != "invoice-reader" || got.PrincipalKind != "agent" || got.Email != "" {
		t.Fatalf("agent row: %+v", got)
	}
	person := toAdminUserUsageDetailValue(tokenusage.UserUsageDetail{UserID: "9", Email: "ada@acme.test", Name: "Ada"})
	if person.PrincipalKind != "" || person.Email != "ada@acme.test" {
		t.Fatalf("person row: %+v", person)
	}
}
