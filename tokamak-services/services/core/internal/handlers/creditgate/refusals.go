package creditgate

import (
	"errors"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
)

// errCatalogUnavailable marks a quote whose cost could not be bounded because the
// price catalog was UNREADABLE, as opposed to unpriced.
//
// It is a sentinel rather than a refusal because the quote still has to reach the
// coordinator: whether being unboundable matters at all depends on the admission
// kind, and a per-org DISABLED or SHADOW subject is served without a priced hold.
// Refusing at the gate 503'd all of that traffic during a pricing-database blip,
// which in a staged rollout is most of it.
var errCatalogUnavailable = errors.New(
	"creditgate: the price catalog could not be read for this request")

// The gate builds two refusals of its own — the ones it decides BEFORE the
// coordinator is reached — and both are looked up from the ADR-0001 §9 table
// rather than typed here.
//
// Looking them up matters for the same reason it matters in the domain: the table
// is the contract, and a literal 422 or 503 written at a call site is a second
// opinion about it. The two would drift, and the drift would be about which
// customers are told to pay.

// principalProvisioning is the A0 PP-2 row: the credential's organization does not
// resolve to a billing subject yet.
//
// 503 with Retry-After rather than 402 or 403, and the distinction is the whole
// point of the row: nothing is wrong with the customer's balance and nothing is
// wrong with their permissions — the provisioning of their principal is
// incomplete, which is a server-side condition that resolves by itself.
func principalProvisioning(detail string) *billingadmission.Refusal {
	return lookup("principal_provisioning", detail)
}

// lookup resolves a code to its status and retryability from the §9 table.
func lookup(code, detail string) *billingadmission.Refusal {
	for _, r := range billingcontract.AdmissionRefusals() {
		if r.Code == code {
			return &billingadmission.Refusal{
				HTTPStatus: r.HTTPStatus,
				Code:       r.Code,
				RetryAfter: r.RetryAfter,
				Detail:     detail,
			}
		}
	}
	// An unknown code is a programming error, and the only safe answer is the
	// fail-closed one: it must not become a 200, and it must not become a 402
	// either — it is not a statement about the customer's balance.
	return &billingadmission.Refusal{
		HTTPStatus: 503,
		Code:       billingadmission.CodeBillingUnavailable,
		RetryAfter: true,
		Detail:     detail,
	}
}
