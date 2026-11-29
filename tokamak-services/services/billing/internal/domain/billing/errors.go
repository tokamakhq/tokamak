package billing

import (
	"errors"
	"net/http"

	"tokamak/contract/billingcontract"
)

// ProtocolError is a refusal with the protocol's own vocabulary attached: the
// stable code the caller switches on, the HTTP status, and the observability
// obligation (a counter, an alert, or a page).
//
// ADR-0001 makes the codes a TYPED VOCABULARY rather than a generic error
// surface — a 409-heavy protocol whose codes are all "conflict" tells the
// core-side client nothing about whether to retry, compensate, or page. So the
// code travels with the error rather than being reconstructed at the HTTP
// boundary from a sentinel comparison.
type ProtocolError struct {
	Code   string
	Status int
	// Message is rendered from THIS service's money type where amounts are
	// involved. The projection's own `problem` strings render at its documented
	// 1e-6 scale (see the money package doc), so they are logged with an
	// explicit scale label and never copied here verbatim.
	Message string
	// Rule is the ADR rule id, carried so an alert names the clause that fired.
	Rule string
	// Alert is the observability obligation. AZ-14/AZ-15 distinguish "return
	// 200 and count it" from "return 409 and page", so it cannot be inferred
	// from the status.
	Alert billingcontract.AlertLevel
	// NoStore marks a response that MUST NOT be cached (AZ-18b): a 410 or 422
	// keyed on a charge_event_id that may later be the subject of a legitimate
	// operation would poison it at any intermediary.
	NoStore bool
	// Retryable drives Retry-After. AZ-31: a 503 MUST NOT be conflated with a
	// 402 — telling a funded customer to buy credits because billing was
	// unreachable is a support incident and an accuracy failure.
	Retryable bool
	// Conditions is the list of named preconditions a refusal failed, when the
	// refusal is a multi-condition test rather than a single verdict.
	//
	// It exists for LG-22, which requires all eight refund conditions to be
	// EVALUATED so a support answer can name every reason at once. A message alone
	// cannot carry that: a caller (or a UI) that wants to say "you spent this
	// credit AND your wallet is frozen" has to parse prose, and a customer told one
	// reason fixes it and asks again. Empty on every other refusal, so the envelope
	// is unchanged for them.
	Conditions []string
	// BlockedOnDepositID names the deposit whose outstanding question this refusal
	// is waiting on, when there is one.
	//
	// It exists so a WAIT can be woken by the event that resolves it instead of by
	// a timer: the inbox records it on the failed row, and the transaction that
	// settles that deposit's dispute makes exactly those rows due. Without it the
	// wakeup has to fall back on matching the error MESSAGE across the whole table,
	// which turns one verdict into a scan and wakes every blocked withdrawal in the
	// deployment rather than the ones that were waiting.
	BlockedOnDepositID string
	// Terminal marks a failure that will recur identically however many times it
	// is retried, so a background sweep should stop asking.
	//
	// It is NOT `!Retryable`. Most refusals are neither: an internal error is
	// not retryable in the Retry-After sense (there is no advertised delay) and
	// is emphatically not terminal (the next attempt may well succeed). Deriving
	// one from the other is how the donor's scanner came to mark a Stripe
	// network timeout as permanently FAILED (`scanner.go:71-77`), writing the raw
	// Go error into a customer-visible field in the process. So the two are
	// separate booleans and the default for both is false — keep asking, and do
	// not promise a delay.
	Terminal bool

	wrapped error
}

func (e *ProtocolError) Error() string {
	if e.Rule != "" {
		return e.Code + " (" + e.Rule + "): " + e.Message
	}
	return e.Code + ": " + e.Message
}

func (e *ProtocolError) Unwrap() error { return e.wrapped }

// Stable codes this service originates. The authorization-protocol codes come
// from the projection (billingcontract.Code*) so they cannot drift; these are
// the ones the projection does not name.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeInsufficientCredit    = "insufficient_credit"
	CodeBillingFrozen         = "billing_frozen"
	CodeBillingUnavailable    = "billing_unavailable"
	CodeSubjectNotAdmissible  = "subject_not_admissible"
	CodePrincipalProvisioning = "principal_provisioning"
	CodeWalletNotFound        = "wallet_not_found"
	CodeInternal              = "internal_error"
)

// Constructors for the refusals AZ-30 tabulates. Each one fixes the status, the
// code and the retryability together, because the three are one decision: the
// whole point of AZ-30 is that a caller can tell "buy credits" from "try again".

// ErrInvalidRequest is a 422 for a request billing cannot interpret at all.
func ErrInvalidRequest(msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeInvalidRequest, Status: http.StatusUnprocessableEntity,
		Message: msg, Alert: billingcontract.AlertNone, NoStore: true,
	}
}

// ErrInsufficient is AZ-30's 402: CONFIRMED insufficiency, or outstanding debt.
// Never returned for an unavailability of any kind.
func ErrInsufficient(msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeInsufficientCredit, Status: http.StatusPaymentRequired,
		Message: msg, Rule: "AZ-30", Alert: billingcontract.AlertNone,
	}
}

// ErrFrozen is AZ-30's 403-class freeze response.
func ErrFrozen(msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeBillingFrozen, Status: http.StatusForbidden,
		Message: msg, Rule: "AZ-30", Alert: billingcontract.AlertNone,
	}
}

// ErrUnavailable is AZ-30/AZ-31's 503 + Retry-After: billing or the subject's
// state is unknown. Fail closed, but do NOT tell the customer to buy credits.
func ErrUnavailable(msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeBillingUnavailable, Status: http.StatusServiceUnavailable,
		Message: msg, Rule: "AZ-31", Alert: billingcontract.AlertWarn, Retryable: true,
	}
}

// ErrSubjectNotAdmissible is the A0 §1.3 refusal for an archived, pending-delete,
// deleted or merged-away subject.
func ErrSubjectNotAdmissible(state SubjectState) *ProtocolError {
	return &ProtocolError{
		Code: CodeSubjectNotAdmissible, Status: http.StatusForbidden,
		Message: "billing subject is in state " + string(state) + " and refuses new admissions",
		Rule:    "BS-11", Alert: billingcontract.AlertNone,
	}
}

// ErrInternal is the 500 of last resort. It carries AlertPage because every
// path that reaches it is a money path that produced no answer.
func ErrInternal(msg string, err error) *ProtocolError {
	return &ProtocolError{
		Code: CodeInternal, Status: http.StatusInternalServerError,
		Message: msg, Alert: billingcontract.AlertPage, wrapped: err,
	}
}

// ErrInvariant is the refusal a failed LG assertion produces. It always pages
// and always wraps ErrInvariantViolation, so the infrastructure layer cannot
// accidentally report a broken identity as an ordinary internal error and lose
// the rule id in the process.
//
// It exists as a constructor rather than a struct literal because
// ProtocolError.wrapped is unexported: an error that claims to be an invariant
// violation but does not wrap the sentinel would be invisible to
// errors.Is(err, ErrInvariantViolation), which is the one check a reconciliation
// job runs.
func ErrInvariant(rule, msg string) *ProtocolError {
	return &ProtocolError{
		Code: CodeInternal, Status: http.StatusInternalServerError,
		Message: msg, Rule: rule, Alert: billingcontract.AlertPage,
		wrapped: ErrInvariantViolation,
	}
}

// ErrConflict is a 409 with an explicit rule and alert level. Used for the
// refusals this service raises outside the projection's transition table —
// a divergent grant specification under a reused source key, for instance.
func ErrConflict(code, msg, rule string, alert billingcontract.AlertLevel) *ProtocolError {
	return &ProtocolError{
		Code: code, Status: http.StatusConflict,
		Message: msg, Rule: rule, Alert: alert,
	}
}

// AsProtocolError extracts a *ProtocolError, or wraps anything else as an
// internal error. Used at the HTTP boundary so no error can reach a client
// without a code.
func AsProtocolError(err error) *ProtocolError {
	if err == nil {
		return nil
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return pe
	}
	switch {
	case errors.Is(err, ErrInsufficientCredit):
		return ErrInsufficient(err.Error())
	case errors.Is(err, ErrInvalidSubjectID):
		return ErrInvalidRequest(err.Error())
	case errors.Is(err, ErrGrantArithmetic), errors.Is(err, ErrInvariantViolation):
		// LG-24b: an unreducible lot or a broken identity fails CLOSED. It must
		// never fall through to a plausible-looking answer.
		return ErrInternal(err.Error(), err)
	default:
		return ErrInternal("unexpected billing error", err)
	}
}
