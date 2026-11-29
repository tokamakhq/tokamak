// Package creditgate is the handler-facing admission seam of billing PR C1: one
// gate every inference producer calls before it contacts a provider, and one
// writer set that renders the ADR-0001 §9 refusal table.
//
// WHY ONE WRITER SET RATHER THAN FOUR. AZ-30 is explicit: admission refusals
// "MUST be distinguishable, with one envelope shape across all four API
// dialects". The reason is operational rather than aesthetic — a customer whose
// balance ran out gets the same machine-readable answer whether they were calling
// /v1/chat/completions, /v1/messages, /v1/responses or a passthrough model, so a
// client library, a dashboard and a support query all read one field. Four
// dialect-shaped envelopes would mean four places for the truth table to drift,
// and the drift would show up as "the 402 works on chat but not on messages".
//
// THE AZ-30 REVISION. The one envelope is not a shape the agent CLIs
// can read: Claude Code and omp parse Anthropic's error object, Codex and the
// OpenAI SDKs parse OpenAI's. So a route can be switched to write the same
// refusal in its own dialect (package refusaldialect). It is still ONE writer
// and one truth table: status, code, retryability, Retry-After and the `billing`
// object are decided here exactly as before. Only where the code and message sit
// in the body changes, and `billing` is carried unchanged as a sibling.
//
// The shape MIRRORS the existing 429 writer (usagelimitguard.WriteLimitExceeded)
// for the same reason: that envelope is already dialect-blind, already shipped,
// and already what clients see when they hit a usage limit. A billing refusal that
// looked different would be a second convention on the same endpoints.
package creditgate

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/refusaldialect"
	"tokamak/core/internal/handlers/usagelimitguard"
)

// RefusalError carries a differentiated admission refusal out of the gate.
//
// It is an error rather than a written response because of where the four
// producers write from: chat and messages return their errors to a route that
// renders them, the Responses handler writes inline, and the chat route
// substitutes a synthetic 200 fallback for anything it does not recognise. A gate
// that wrote directly would race that fallback; an error the route checks FIRST
// cannot.
type RefusalError struct {
	Refusal *billingadmission.Refusal
}

func (e *RefusalError) Error() string {
	if e == nil || e.Refusal == nil {
		return "billing admission refused"
	}
	return e.Refusal.Error()
}

// Refused reports whether err is a differentiated billing refusal, and returns it.
func Refused(err error) (*billingadmission.Refusal, bool) {
	var re *RefusalError
	if errors.As(err, &re) && re != nil && re.Refusal != nil {
		return re.Refusal, true
	}
	return nil, false
}

// IsAdmissionRefusal reports whether err is one of the two refusals
// WriteAdmissionRefusal renders: a billing refusal or a usage-limit breach. A
// producer that writes its own dialect envelope for other errors checks this
// first and hands these to the route, or the client gets the dialect's 400 with
// the 429 envelope appended to it.
func IsAdmissionRefusal(err error) bool {
	if _, ok := Refused(err); ok {
		return true
	}
	var exceeded *usagelimits.LimitExceededError
	return errors.As(err, &exceeded) && exceeded != nil && exceeded.Result != nil
}

// retryAfterSeconds is what a retryable refusal advertises.
//
// One value for every retryable code, and short. The conditions that produce a
// 503 here — billing unreachable, an activation entry past its authority-issued
// expiry, a status lease that cannot be validated, a tripped pricing version, a
// subject at its exposure cap — all clear on the order of seconds to minutes, and
// none of them is improved by the client waiting longer. It matches the
// retry_after_seconds the billing service itself advertises, so a client that
// honours one honours both.
const retryAfterSeconds = 5

// billingDetail is the machine-readable half of the envelope.
type billingDetail struct {
	// Code is the ADR-0001 §9 code. It is the field a client switches on, and it
	// is duplicated into the top-level `error` so the envelope reads the same as
	// the 429's.
	Code string `json:"code"`

	// Retryable distinguishes "come back later" from "this will never succeed".
	// A 402 is retryable only AFTER FUNDING, which is a different statement from a
	// 503's "retry the same request", so the field is false for 402 and the
	// balance/top-up pointer carries the remedy instead.
	Retryable bool `json:"retryable"`

	// RetryAfterSeconds mirrors the Retry-After header for clients that read
	// bodies rather than headers.
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`

	// BalanceURL and TopUpURL are the plan §4.6 pointers. They are present ONLY on
	// the code that a customer can act on by adding funds: putting a "top up here"
	// link on a 503 caused by a billing outage is the AZ-31 accuracy failure in
	// link form, and on a 422 it points a client at a page that will not fix their
	// request shape.
	BalanceURL string `json:"balance_url,omitempty"`
	TopUpURL   string `json:"top_up_url,omitempty"`
}

// balancePath and topUpPath are the parity surfaces of plan §4.6, as the gateway
// actually routes them.
//
// THEY POINTED AT PATHS THAT DO NOT EXIST. Plan §4.6 writes the balance read as
// `/v1/credits`, and C1 took that spelling literally — but the billing service
// mounts its gateway-facing surface under `/v1/billing`, and the gateway's policy
// table routes `/v1/billing/*` to it and nothing to `/v1/credits`. Every 402 this
// package has ever written therefore handed a customer with no credit a link that
// 404s, which is the one response where the remedy is the entire point.
//
// The top-up pointer is the DEPOSIT resource rather than a page, for the same
// honesty: core has no idea where the web UI is mounted (the SPA's base URL is
// not core's to know), so it names the API resource that starts a purchase —
// `POST /v1/billing/deposits`, B3 — and the D1 billing screen links onward from
// there. A pointer at a path core invented would be the same defect with a
// different spelling.
const (
	balancePath = "/v1/billing/credits"
	topUpPath   = "/v1/billing/deposits"
)

// WriteAdmissionRefusal renders whichever admission refusal err carries, and
// reports whether it wrote anything.
//
// It is the single entry point every producer calls, and it handles BOTH refusal
// families on purpose. A usage-limit breach and a credit refusal arrive at the
// same call site, they are different facts with different remedies, and the one
// thing a handler must not do is render either with the other's envelope — a
// customer with plenty of credit told to buy more, or a customer out of credit
// handed rate-limit headers with no values in them. Making it one call means a
// producer cannot wire up one and forget the other.
//
// The order matters: the billing refusal is checked FIRST. A limit-exceeded error
// never wraps a refusal, but a refusal returned from a path that also carries limit
// state would otherwise be rendered as a 429.
func WriteAdmissionRefusal(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	if refusal, ok := Refused(err); ok {
		inferencemetrics.ObserveReject(inferencemetrics.StageCredit, refusal.Code)
		WriteRefusal(c, refusal)
		return true
	}
	if usagelimitguard.WriteLimitExceeded(c, err) {
		inferencemetrics.ObserveReject(inferencemetrics.StageCredit, inferencemetrics.CodeUsageLimitExceeded)
		return true
	}
	return false
}

// WriteRefusal renders one refusal.
//
// Every status and every code comes from the refusal itself, which the domain
// built by looking the code up in billingcontract.AdmissionRefusals() — the
// ADR-0001 §9 table as data. Nothing here types a literal 402 or 403: a second
// opinion about the table is how the four producers end up disagreeing, and the
// disagreement would be about which customers are told to pay.
func WriteRefusal(c *gin.Context, refusal *billingadmission.Refusal) {
	if c == nil || refusal == nil {
		return
	}
	status := refusal.HTTPStatus
	if status < 400 {
		// Defensive: a refusal that rendered as a success status would be the
		// "failure reported as success" behaviour every dialect handler in this
		// codebase has an explicit guard against.
		status = http.StatusServiceUnavailable
	}

	detail := billingDetail{Code: refusal.Code, Retryable: refusal.RetryAfter}
	if refusal.RetryAfter {
		detail.RetryAfterSeconds = retryAfterSeconds
		c.Header("Retry-After", strconv.Itoa(retryAfterSeconds))
	}
	if refusal.Code == billingadmission.CodeInsufficientCredit {
		detail.BalanceURL = balancePath
		detail.TopUpURL = topUpPath
	}

	// The dialect is the ROUTE's (refusaldialect, B3): the flat AZ-30 envelope
	// unless the route is switched to its own error shape, in which case `error`
	// becomes that dialect's object and `billing` stays a sibling. Status and
	// Retry-After are the same either way.
	c.JSON(status, refusaldialect.Envelope(refusaldialect.Of(c), status,
		refusal.Code, ClientMessage(refusal), gin.H{"billing": detail}))
}

// ClientMessage is what the caller is told.
//
// It is derived from the CODE, never from Refusal.Detail, and that separation is
// deliberate: Detail is safe to log and is written for an operator — it names
// activation modes, peer statuses, lease epochs, breaker triples and internal
// hosts. Returning it verbatim would hand any authenticated caller the internal
// state of the billing deployment every time something went wrong, which is the
// same mistake passthrough.ForwardError.ClientMessage exists to avoid.
//
// The 422 is the one exception and it is not an exception to the rule: a
// not_safely_billable refusal is about the CALLER's request shape, so the detail
// is the only thing that makes the answer actionable, and it names token limits
// and price units rather than infrastructure.
func ClientMessage(refusal *billingadmission.Refusal) string {
	if refusal == nil {
		return "billing admission refused"
	}
	switch refusal.Code {
	case billingadmission.CodeInsufficientCredit:
		return "Insufficient credit for this request. Add funds and retry; see " + balancePath +
			" for the current balance."
	case billingadmission.CodeBillingFrozen:
		return "This organization's billing is frozen pending review of a payment dispute. " +
			"Balances remain visible and deposits are accepted; inference is refused until the " +
			"freeze is lifted."
	case billingcontract.CodeNotSafelyBillable:
		if refusal.Detail != "" {
			return "This request cannot be safely priced: " + refusal.Detail
		}
		return "This request cannot be safely priced, so it was refused rather than served at an " +
			"unbounded cost."
	case "principal_provisioning":
		return "This credential's organization is still being provisioned for billing. Retry " +
			"shortly."
	default:
		// billing_unavailable and anything unclassified. It says NOTHING about the
		// customer's balance, because it is not a statement about the balance
		// (AZ-31) — telling a funded customer to buy credits because billing was
		// unreachable is a support incident.
		return "Billing is temporarily unable to authorize this request. This is not a statement " +
			"about your balance; retry shortly."
	}
}
