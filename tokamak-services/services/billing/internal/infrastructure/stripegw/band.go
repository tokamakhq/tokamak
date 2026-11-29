// Package stripegw is the Stripe bridge: the only package in this service that
// imports the Stripe SDK.
//
// # SDK pin
//
// ONE major, pinned: `github.com/stripe/stripe-go/v84`. The donor carried v82
// and v84 in one module and one binary (plan §2.1's "two SDK majors"), which
// meant two incompatible client shapes, two sets of `stripe.String` helpers and
// — the part that actually bit — two webhook verifiers with DIFFERENT default
// behaviour on API-version skew. v84 is chosen over v82/v83 because it is the
// current major and its client is the context-aware one
// (`stripe.NewClient(key)`, `client.V1CheckoutSessions.Create(ctx, params)`),
// so a request deadline actually reaches the HTTP call instead of being smuggled
// through a `params.Context` field.
//
// # Upgrade policy
//
// A Stripe SDK major bump changes the wire API version it pins
// (`stripe.APIVersion`, today `2026-02-25.clover`), which changes the shape of
// objects inside webhook payloads. So an upgrade is a code change, not a
// dependency bump:
//
//  1. bump the single import path in this package (nothing outside it imports
//     the SDK — that is the whole reason the bridge exists as a package);
//  2. re-check every field this package reads off a Stripe object against the
//     new major's struct definitions;
//  3. re-record the httptest fake's fixtures against the new API version, since
//     they are the only thing that would otherwise still pass;
//  4. deploy with the Stripe dashboard's webhook endpoint moved to the new API
//     version, or leave [ignoreAPIVersionMismatch] doing its job through the
//     transition.
//
// Two majors are never in the module at once. If a migration genuinely needs
// both, it needs two deployments.
package stripegw

import (
	"errors"
	"fmt"
	"strings"
)

// Band is a deployment's declared Stripe band. Ported from the donor's
// `cloudsvc/deploymentband.go`.
type Band string

const (
	// BandTest is a deployment that must only ever hold test-mode money.
	BandTest Band = "test"
	// BandLive is a deployment that handles real customer money.
	BandLive Band = "live"
)

// ErrBandMismatch is the boot failure.
var ErrBandMismatch = errors.New("the deployment band disagrees with the Stripe key's livemode")

// ParseBand parses a declared band. There is deliberately NO default in either
// direction: guessing `test` lets a live key into a test deployment, and
// guessing `live` does the reverse. An undeclared band is an error here, and the
// caller decides whether that is fatal.
func ParseBand(s string) (Band, error) {
	switch Band(strings.ToLower(strings.TrimSpace(s))) {
	case BandTest:
		return BandTest, nil
	case BandLive:
		return BandLive, nil
	case "":
		return "", errors.New("no deployment band declared")
	}
	return "", fmt.Errorf("unknown deployment band %q: expected \"test\" or \"live\"", s)
}

// BandOfKey reads the band a Stripe secret key announces about ITSELF.
//
// Prefix only, no API call. That is the donor's reasoning and it holds here: the
// check runs at boot, so it must not depend on Stripe being reachable, and a
// key's prefix cannot disagree with the key. `rk_` is a restricted key and is
// accepted alongside `sk_`.
//
// An unreadable prefix returns "" — which this package treats as a boot failure,
// NOT as a pass. That is the one place it diverges from the donor deliberately:
// the donor's key arrived from an encrypted database column through a fail-open
// decryptor, so an unreadable key usually meant "ciphertext", and it had a
// separate warning for that. Ours arrives from the environment. An env var that
// does not look like a Stripe key is a misconfiguration with no other
// explanation, and passing it through would mean discovering it when a customer
// tries to pay.
func BandOfKey(key string) Band {
	k := strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(k, "sk_live_"), strings.HasPrefix(k, "rk_live_"):
		return BandLive
	case strings.HasPrefix(k, "sk_test_"), strings.HasPrefix(k, "rk_test_"):
		return BandTest
	}
	return ""
}

// BandOfPublishableKey reads the band a PUBLISHABLE key announces about itself
// (`pk_test_` / `pk_live_`). Same contract as BandOfKey: an unreadable prefix is
// "" and the caller treats it as a boot failure.
func BandOfPublishableKey(key string) Band {
	k := strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(k, "pk_live_"):
		return BandLive
	case strings.HasPrefix(k, "pk_test_"):
		return BandTest
	}
	return ""
}

// VerifyPublishableKeyBand is the boot check for the publishable key (P2). The
// key is handed to every browser, so a live one on a test deployment would have
// customers' browsers confirming real charges against intents this service
// created in test mode — a payment the customer made and nobody recorded.
func VerifyPublishableKeyBand(declared Band, key string) error {
	if declared != BandTest && declared != BandLive {
		return fmt.Errorf("%w: no valid deployment band was declared", ErrBandMismatch)
	}
	actual := BandOfPublishableKey(key)
	if actual == "" {
		return fmt.Errorf("%w: the configured Stripe publishable key does not begin with pk_test_/pk_live_, "+
			"so its band cannot be read; refusing to guess", ErrBandMismatch)
	}
	if actual != declared {
		return fmt.Errorf("%w: band is %q and the publishable key is %q", ErrBandMismatch, declared, actual)
	}
	return nil
}

// VerifyBandAgainstKey is the BOOT check of plan §5 B3.
//
// The donor could only run this per-request (its key lived in an encrypted
// document unreadable before the database was up), so a mismatched deployment
// booted healthy and failed at the first payment. Our key is env-provided, so
// the check runs before the process serves anything — which is the difference
// between a deployment that refuses to start and one that takes traffic it must
// not take.
//
// BOTH directions are fatal, and the message says which way round the danger
// runs, because "mismatch" alone tells an operator nothing:
//
//   - live band + test key: revenue that looks recorded and does not exist. The
//     symptom appears a month later, in a reconciliation.
//   - test band + live key: real customers charged by a deployment nobody is
//     watching.
func VerifyBandAgainstKey(declared Band, key string) error {
	if declared != BandTest && declared != BandLive {
		return fmt.Errorf("%w: no valid deployment band was declared", ErrBandMismatch)
	}
	actual := BandOfKey(key)
	if actual == "" {
		return fmt.Errorf(
			"%w: the configured Stripe secret key does not begin with sk_test_/sk_live_/rk_test_/rk_live_, "+
				"so its band cannot be read; refusing to guess", ErrBandMismatch)
	}
	if actual != declared {
		return fmt.Errorf("%w: band is %q and the key is %q — %s",
			ErrBandMismatch, declared, actual, bandMismatchConsequence(declared, actual))
	}
	return nil
}

func bandMismatchConsequence(declared, actual Band) string {
	if declared == BandLive && actual == BandTest {
		return "a live deployment holding a test key records revenue that does not exist, " +
			"and the discrepancy surfaces only in a later reconciliation"
	}
	return "a test deployment holding a live key charges real customers"
}

// WebhookBandMatches is the SEPARATE per-event guard, kept distinct from the
// boot check on purpose.
//
// The boot check proves the CREDENTIAL matches the deployment. This proves each
// EVENT does. They are different facts: one Stripe account can deliver test-mode
// events to an endpoint configured for live mode (a dashboard misconfiguration,
// or a developer's test payment against a shared endpoint), and no amount of
// key checking at boot detects that.
func WebhookBandMatches(declared Band, eventLivemode bool) bool {
	if eventLivemode {
		return declared == BandLive
	}
	return declared == BandTest
}
