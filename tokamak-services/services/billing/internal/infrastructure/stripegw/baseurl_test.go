package stripegw

import "testing"

// bandKey builds a band-shaped fake credential.
//
// ASSEMBLED RATHER THAN WRITTEN OUT, and that is the whole reason it exists. These
// tests have to pass a LIVE-shaped key — their subject is that a live credential is
// refused an API override — so the value cannot be reworded into something
// harmless. Written out it is credential-SHAPED, and a secret scanner is right to
// flag it; the alternative was a permanent allowlist entry for a value that appears
// only in tests, which someone then maintains forever and which makes the next real
// key of that shape slightly harder to see.
func bandKey(band string) string {
	return "sk_" + band + "_abc123"
}

// TestBaseURLIsRefusedOnTheLiveBand pins the half that makes the override safe to
// ship at all.
//
// A gateway that both declares `live` and redirects the API has exactly one
// meaning — real customer money asked to move against something that is not
// Stripe — and no legitimate use. It is refused at CONSTRUCTION rather than at call
// time: a gateway that exists is one something will eventually use, and the failure
// it prevents is not recoverable by the caller.
func TestBaseURLIsRefusedOnTheLiveBand(t *testing.T) {
	if _, err := New(Config{
		SecretKey: bandKey("live"),
		Band:      BandLive,
		BaseURL:   "http://127.0.0.1:9999",
	}); err == nil {
		t.Fatal("a live band with an API override must be refused at construction")
	}

	// The case the override exists for.
	if _, err := New(Config{
		SecretKey: bandKey("test"),
		Band:      BandTest,
		BaseURL:   "http://127.0.0.1:9999",
	}); err != nil {
		t.Fatalf("a test band with an override must build: %v", err)
	}

	// A live credential with no override is untouched.
	if _, err := New(Config{SecretKey: bandKey("live"), Band: BandLive}); err != nil {
		t.Fatalf("a live gateway without an override must still build: %v", err)
	}
}
