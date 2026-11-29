package stripegw

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// durationSeconds keeps the TTL table below readable as plain seconds.
func durationSeconds(s int) time.Duration { return time.Duration(s) * time.Second }

// TestBandMismatchRefusesBoot is plan §5 B3's boot-check gate.
//
// Both directions are fatal, and the test asserts the MESSAGE names the
// consequence rather than merely saying "mismatch": an operator woken by this
// needs to know which way round the danger runs, because the two remedies are
// opposite (roll back the deployment vs rotate the key immediately).
func TestBandMismatchRefusesBoot(t *testing.T) {
	cases := []struct {
		name        string
		band        Band
		key         string
		wantErr     bool
		wantMention string
	}{
		{"test band, test key", BandTest, "sk_test_abc123", false, ""},
		{"live band, live key", BandLive, "sk_live_abc123", false, ""},
		{"test band, restricted test key", BandTest, "rk_test_abc123", false, ""},
		{"live band, restricted live key", BandLive, "rk_live_abc123", false, ""},
		{
			"live band, TEST key: revenue that does not exist",
			BandLive, "sk_test_abc123", true, "does not exist",
		},
		{
			"test band, LIVE key: real customers charged",
			BandTest, "sk_live_abc123", true, "real customers",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyBandAgainstKey(tc.band, tc.key)
			if tc.wantErr && err == nil {
				t.Fatal("expected a boot refusal")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected refusal: %v", err)
			}
			if err == nil {
				return
			}
			if !errors.Is(err, ErrBandMismatch) {
				t.Errorf("error does not wrap ErrBandMismatch: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantMention) {
				t.Errorf("message should explain the consequence (%q): %v", tc.wantMention, err)
			}
		})
	}
}

// TestUnreadableKeyRefusesBoot pins the ONE place this diverges from the donor.
//
// The donor returned nil for an unreadable key prefix, because its key came from
// an encrypted database column through a FAIL-OPEN decryptor, so "unreadable"
// usually meant ciphertext and it had a separate warning for that. Ours comes
// from the environment: an env var that does not look like a Stripe key has no
// other explanation, and passing it through would mean discovering it when a
// customer tries to pay.
func TestUnreadableKeyRefusesBoot(t *testing.T) {
	for _, key := range []string{"", "not-a-key", "pk_live_abc", "AQIDBAUGBwgJ=="} {
		if err := VerifyBandAgainstKey(BandLive, key); err == nil {
			t.Errorf("key %q has no readable band and must be refused", key)
		}
	}
	if BandOfKey("pk_test_abc") != "" {
		t.Error("a publishable key is not a secret key and must not read as a band")
	}
}

// TestUndeclaredBandRefusesBoot pins that there is NO default in either
// direction. Guessing "test" lets a live key into a test deployment; guessing
// "live" does the reverse.
func TestUndeclaredBandRefusesBoot(t *testing.T) {
	if _, err := ParseBand(""); err == nil {
		t.Fatal("an undeclared band must be an error, never a default")
	}
	if _, err := ParseBand("staging"); err == nil {
		t.Fatal("an unknown band must be refused rather than mapped")
	}
	for raw, want := range map[string]Band{
		"test": BandTest, "TEST": BandTest, " live ": BandLive, "Live": BandLive,
	} {
		got, err := ParseBand(raw)
		if err != nil || got != want {
			t.Errorf("ParseBand(%q) = (%q, %v), want %q", raw, got, err, want)
		}
	}
	// An empty band reaching the verifier is refused too, so a caller that
	// skipped ParseBand cannot slip past.
	if err := VerifyBandAgainstKey("", "sk_live_abc"); err == nil {
		t.Fatal("VerifyBandAgainstKey must refuse an undeclared band")
	}
}

// TestNewRefusesAMismatchedGateway pins that the check is inside the
// constructor, so there is no way to build a gateway that skipped it.
func TestNewRefusesAMismatchedGateway(t *testing.T) {
	if _, err := New(Config{SecretKey: "sk_test_abc", Band: BandLive}); err == nil {
		t.Fatal("New must refuse a band/key mismatch")
	}
	if _, err := New(Config{SecretKey: "", Band: BandTest}); err == nil {
		t.Fatal("New must refuse an empty secret key")
	}
	gw, err := New(Config{SecretKey: "sk_test_abc", Band: BandTest})
	if err != nil {
		t.Fatalf("a matching band and key must build: %v", err)
	}
	if gw.Livemode() {
		t.Error("a test-band gateway must report livemode=false")
	}
	live, err := New(Config{SecretKey: "sk_live_abc", Band: BandLive})
	if err != nil {
		t.Fatal(err)
	}
	if !live.Livemode() {
		t.Error("a live-band gateway must report livemode=true")
	}
}

// TestSessionTTLIsBoundedByStripesWindow pins that a misconfigured TTL is a boot
// failure rather than a per-purchase 400 from the provider.
func TestSessionTTLIsBoundedByStripesWindow(t *testing.T) {
	for _, ttl := range []int{1, 60, 29 * 60, 25 * 3600} {
		_, err := New(Config{
			SecretKey:  "sk_test_abc",
			Band:       BandTest,
			SessionTTL: durationSeconds(ttl),
		})
		if err == nil {
			t.Errorf("a %ds session TTL is outside Stripe's window and must be refused", ttl)
		}
	}
	for _, ttl := range []int{30 * 60, 3600, 24 * 3600} {
		if _, err := New(Config{
			SecretKey:  "sk_test_abc",
			Band:       BandTest,
			SessionTTL: durationSeconds(ttl),
		}); err != nil {
			t.Errorf("a %ds session TTL is inside Stripe's window: %v", ttl, err)
		}
	}
}

// TestWebhookBandGuardIsIndependentOfTheBootCheck pins that the two checks
// answer different questions.
//
// The boot check proves the CREDENTIAL matches the deployment. This proves each
// EVENT does — and one Stripe account can deliver test-mode events to a live
// endpoint through a dashboard misconfiguration that no amount of key checking
// detects.
func TestWebhookBandGuardIsIndependentOfTheBootCheck(t *testing.T) {
	cases := []struct {
		band     Band
		livemode bool
		want     bool
	}{
		{BandLive, true, true},
		{BandLive, false, false},
		{BandTest, false, true},
		{BandTest, true, false},
		// An undeclared band accepts nothing. The donor accepted everything here,
		// which was right for a deployment that had not declared a band yet;
		// ours cannot boot without one, so accepting would be dead permissive
		// code on the path that decides whether real money moves.
		{"", true, false},
		{"", false, false},
	}
	for _, tc := range cases {
		if got := WebhookBandMatches(tc.band, tc.livemode); got != tc.want {
			t.Errorf("WebhookBandMatches(%q, %v) = %v, want %v",
				tc.band, tc.livemode, got, tc.want)
		}
	}
}
