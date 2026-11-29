package billinggeneration_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billinggeneration"
)

// TestDeriveStatus pins the branch ORDER, which is where the rule lives.
//
// Each case names the reading it rules out. The two that matter most:
//
//   - a SHADOW attempt answers `not_billed` even with a resolution present,
//     because AT-4 makes "never debited" permanent and a SHADOW_OBSERVATION also
//     carries customer_charge = 0 — so a check that looked only at the charge
//     would report an unenrolled org as billed-and-charged-nothing;
//   - CANCELLED is answered before admission kind, because AT-8 makes it a
//     STRUCTURAL claim that no provider was contacted, which is a stronger and
//     more useful statement than "not billed".
func TestDeriveStatus(t *testing.T) {
	cases := []struct {
		name          string
		hasAttempt    bool
		state         string
		admissionKind string
		hasResolution bool
		want          billinggeneration.Status
	}{
		{
			name: "no attempt at all is a request billing never admitted",
			want: billinggeneration.StatusNotBilled,
		},
		{
			name:          "a settled credit-authorized attempt is final",
			hasAttempt:    true,
			state:         "SETTLED",
			admissionKind: "CREDIT_AUTHORIZED",
			hasResolution: true,
			want:          billinggeneration.StatusFinal,
		},
		{
			name:          "a released credit-authorized attempt is ALSO final: zero is a decided charge",
			hasAttempt:    true,
			state:         "SETTLED",
			admissionKind: "CREDIT_AUTHORIZED",
			hasResolution: true,
			want:          billinggeneration.StatusFinal,
		},
		{
			name:          "an in-flight credit-authorized attempt is pending, not zero",
			hasAttempt:    true,
			state:         "PROVIDER_ACCEPTED",
			admissionKind: "CREDIT_AUTHORIZED",
			want:          billinggeneration.StatusPending,
		},
		{
			name:          "an UNCERTAIN attempt is pending: the finalizer has not resolved it",
			hasAttempt:    true,
			state:         "UNCERTAIN",
			admissionKind: "CREDIT_AUTHORIZED",
			want:          billinggeneration.StatusPending,
		},
		{
			name:          "a shadow attempt is not billed, resolution or not",
			hasAttempt:    true,
			state:         "SETTLED",
			admissionKind: "SHADOW",
			hasResolution: true,
			want:          billinggeneration.StatusNotBilled,
		},
		{
			name:          "an unsettled shadow attempt is ALREADY not billed: the answer cannot change",
			hasAttempt:    true,
			state:         "PROVIDER_ACCEPTED",
			admissionKind: "SHADOW",
			want:          billinggeneration.StatusNotBilled,
		},
		{
			name:          "a free-status admission is not billed",
			hasAttempt:    true,
			state:         "SETTLED",
			admissionKind: "FREE_STATUS_APPROVED",
			hasResolution: true,
			want:          billinggeneration.StatusNotBilled,
		},
		{
			name:          "CANCELLED outranks admission kind: no provider was ever contacted",
			hasAttempt:    true,
			state:         "CANCELLED",
			admissionKind: "CREDIT_AUTHORIZED",
			want:          billinggeneration.StatusCancelled,
		},
		{
			name:          "a cancelled shadow attempt is cancelled too",
			hasAttempt:    true,
			state:         "CANCELLED",
			admissionKind: "SHADOW",
			want:          billinggeneration.StatusCancelled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := billinggeneration.DeriveStatus(tc.hasAttempt, tc.state, tc.admissionKind, tc.hasResolution)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestScopeValidity — an unbound principal owns no generations, and an empty
// scope must never reach a WHERE clause where `billing_subject_id = ''` would
// match whatever a future bug writes there.
func TestScopeValidity(t *testing.T) {
	require.False(t, billinggeneration.Scope{}.Valid())
	require.True(t, billinggeneration.Scope{OrganizationID: 1}.Valid())
	require.True(t, billinggeneration.Scope{BillingSubjectID: "org_0000000000000001"}.Valid())
}
