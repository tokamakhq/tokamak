package billingadmission

import (
	"fmt"

	"tokamak/contract/billingcontract"
)

// Refusal is a differentiated admission refusal (ADR-0001 §9, plan §4.3).
//
// The distinction the vocabulary exists to preserve: 503 for unavailability,
// never 402 (AZ-31). Telling a funded customer to buy credits because billing
// was unreachable is an accuracy failure, and it is the failure a single
// "admission denied" error would produce, because "no answer" and "refused"
// both arrive as a non-nil error.
type Refusal struct {
	HTTPStatus int
	Code       string
	RetryAfter bool
	// Detail is safe to log. It is NOT the client message: a refusal reason may
	// name an internal host or a peer's status, and C1's writers render the code.
	Detail string
}

func (r *Refusal) Error() string {
	if r == nil {
		return "<nil refusal>"
	}
	return fmt.Sprintf("admission refused: %d %s (%s)", r.HTTPStatus, r.Code, r.Detail)
}

// refusalFor builds a Refusal from the ADR-0001 §9 table, looked up by code.
//
// Looking the status and Retry-After up from billingcontract rather than
// writing them at each call site is what keeps the four dialects answering the
// same thing: the table is the contract, and a literal 402 typed here would be
// a second opinion about it.
func refusalFor(code, detail string) *Refusal {
	for _, r := range billingcontract.AdmissionRefusals() {
		if r.Code == code {
			return &Refusal{
				HTTPStatus: r.HTTPStatus,
				Code:       r.Code,
				RetryAfter: r.RetryAfter,
				Detail:     detail,
			}
		}
	}
	// An unknown code is a programming error, and the only safe answer is the
	// fail-closed one: a refusal we cannot classify must not become a 200, and
	// it must not become a 402 either (it is not a statement about the
	// customer's balance).
	return &Refusal{
		HTTPStatus: 503,
		Code:       "billing_unavailable",
		RetryAfter: true,
		Detail:     fmt.Sprintf("unclassified refusal code %q: %s", code, detail),
	}
}

// The refusal codes this package produces. They are the ADR-0001 §9 rows, named
// so a caller can switch on them without string literals.
const (
	// CodeInsufficientCredit is the only code that tells a customer to add
	// funds. It requires a CONFIRMED insufficiency, not a failure to ask.
	CodeInsufficientCredit = "insufficient_credit"

	// CodeBillingFrozen is the documented freeze response for a disputed wallet.
	CodeBillingFrozen = "billing_frozen"

	// CodeBillingUnavailable covers billing unreachable, activation state
	// unknown, an expired status lease, and an Authorize refused over a
	// cancellation tombstone (AZ-8) — all fail-closed, none of them a statement
	// about the customer's balance.
	CodeBillingUnavailable = "billing_unavailable"

	// CodeNotSafelyBillable is AZ-27: a request whose cost cannot be bounded and
	// cannot be clamped is refused BEFORE any hold and before any provider
	// contact.
	CodeNotSafelyBillable = billingcontract.CodeNotSafelyBillable
)
