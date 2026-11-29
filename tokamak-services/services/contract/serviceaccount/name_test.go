package serviceaccount

import "testing"

func TestValidName(t *testing.T) {
	for _, ok := range []string{"invoice-reader", "ci-bot", "a1b", "x0123456789012345678901234567890123456z"} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "ab", "-bot", "bot-", "Bot", "sa bot", "bot\n", "a.b.c", "x01234567890123456789012345678901234567890z"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true, want false", bad)
		}
	}
}
