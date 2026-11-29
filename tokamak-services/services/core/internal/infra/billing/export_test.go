package billing

import "tokamak/contract/billingcontract"

// This file exposes the acknowledgement tables to the external test package.
//
// They are unexported because nothing outside this package may decide what
// discharges a money obligation. But they are DERIVED from billingcontract's
// transition table rather than written down, and a derivation nobody asserts on
// is a derivation that can silently widen — so the test needs to see the result,
// and only the result.

// AckPairForTest mirrors ackPair.
type AckPairForTest struct {
	Status int
	Code   string
}

// AcknowledgementPairsForTest returns the derived acknowledgement set for an
// operation, keyed by the operation's protocol name.
func AcknowledgementPairsForTest(op string) map[AckPairForTest]bool {
	var src map[ackPair]bool
	switch billingcontract.AuthorizationOp(op) {
	case billingcontract.OpAuthorize:
		src = grantAcknowledged
	case billingcontract.OpCancel:
		src = cancelAcknowledged
	case billingcontract.OpStrand:
		src = strandAcknowledged
	default:
		panic("no acknowledgement set for operation " + op)
	}
	out := make(map[AckPairForTest]bool, len(src))
	for p, ok := range src {
		out[AckPairForTest(p)] = ok
	}
	return out
}
