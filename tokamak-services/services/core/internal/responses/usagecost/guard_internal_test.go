package usagecost

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestValidNumberRefusesEverythingEncodingJSONWouldRefuse is the guard's whole
// contract: whatever it accepts, [encoding/json] must be able to marshal as a
// [json.Number] without erroring — because an error there fails the entire
// response for a generation that already happened.
//
// It lives inside the package because the only public door into the guard takes a
// decimal.Decimal, and today's decimal library cannot produce these literals. The
// guard is defence against a future String(), so it is asserted against the
// grammar rather than against the library.
func TestValidNumberRefusesEverythingEncodingJSONWouldRefuse(t *testing.T) {
	refused := []string{
		"", "-", "NaN", "Inf", "-Inf", "null",
		"1e5", "1E5", "1e-5", // exponents: never emitted, so never accepted
		"1.2.3", "--1", "0x10", "1 000", "1,000",
		".5", "1.", "+1", " 1", "1 ", "1_000",
	}
	for _, s := range refused {
		require.False(t, validNumber(s), "%q must be refused", s)
	}

	accepted := []string{
		"0", "-0", "1", "-1", "1.5", "-1.5",
		"0.000000000001", "1234567890123456789012.123456789012",
		"9223372036854775807", "-9223372036854775808",
	}
	for _, s := range accepted {
		require.True(t, validNumber(s), "%q must be accepted", s)
		// And the acceptance must be sound: encoding/json has to agree.
		_, err := json.Marshal(struct {
			N json.Number `json:"n"`
		}{N: json.Number(s)})
		require.NoError(t, err, "the guard accepted %q but encoding/json refuses it", s)
	}
}
