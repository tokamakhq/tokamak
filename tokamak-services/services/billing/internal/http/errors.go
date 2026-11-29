package httpapi

import (
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// errorEnvelope is the ONE refusal shape every billing endpoint answers with.
//
// AZ-30 requires admission refusals to be distinguishable with one envelope
// shape across all four API dialects, and the reason is operational rather than
// aesthetic: the core-side client treats these codes as a TYPED VOCABULARY, so
// `code` has to be present and stable on every refusal, including the ones that
// are not admission refusals at all.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	// Code is the stable protocol code — `insufficient_credit`,
	// `authorization_cancelled`, `fenced_out`, … — never a prose string.
	Code string `json:"code"`
	// Message is rendered from THIS service's money type. The projection's own
	// diagnostic text is logged (with its scale labelled) and never copied here:
	// billingcontract.Amount.String renders at 1e-6 while this service's
	// amounts are 1e-12, so a verbatim copy would put a figure a million times
	// too large in front of a customer or an operator.
	//
	// `omitempty` because several protocol verdicts carry a rule id and no
	// detail (AZ-20's epoch refusal, for one). An ABSENT message is honest;
	// `"message": ""` looks like a bug in the producer, and echoing the code
	// into it would just repeat the field above.
	Message string `json:"message,omitempty"`
	// Rule is the ADR clause that fired, so an alert names the contract.
	Rule string `json:"rule,omitempty"`
	// RetryAfterSeconds is set only with a 503. AZ-31: a 503 MUST NOT be
	// conflated with a 402 — telling a funded customer to buy credits because
	// billing was unreachable is an accuracy failure, so retryability travels
	// explicitly rather than being inferred from the status.
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
	// Conditions lists the named preconditions a multi-condition refusal failed.
	//
	// It carries LG-22's requirement onto the wire: all eight refund conditions are
	// evaluated, so the answer can name every reason at once. `omitempty` keeps the
	// envelope byte-identical for every other refusal — a caller that switches on
	// `code` sees no change, and one that wants the list does not have to parse the
	// message for it.
	Conditions []string `json:"conditions,omitempty"`
}

// retryAfterSeconds is the Retry-After billing advertises on a 503. Short,
// because the conditions that produce one (an unprovisioned subject, an unknown
// activation state) are resolved by another process making progress, not by
// waiting out a backoff.
const retryAfterSeconds = 5

// writeError answers with the envelope and discharges the observability
// obligation the protocol attached to the refusal.
//
// The alert level is part of the contract, not a logging preference: AZ-14 and
// AZ-15 distinguish "return 200 and count it" from "return 409 and page", and a
// handler that logged everything at the same level would erase the distinction
// the protocol spent two rules establishing.
func writeError(c *gin.Context, err error) {
	pe := billing.AsProtocolError(err)
	if pe == nil {
		c.Status(http.StatusOK)
		return
	}
	body := errorBody{
		Code: pe.Code, Message: pe.Message, Rule: pe.Rule, Conditions: pe.Conditions,
	}
	if pe.Retryable {
		body.RetryAfterSeconds = retryAfterSeconds
		c.Header("Retry-After", itoa(retryAfterSeconds))
	}
	if pe.NoStore {
		// AZ-18b: a 410 or 422 is keyed on a charge_event_id that may later be
		// the subject of a legitimate operation, so a cached refusal at any
		// intermediary would poison it.
		c.Header("Cache-Control", "no-store")
	}
	logAlert(pe.Alert, pe.Code, pe.Rule, pe.Message)
	c.AbortWithStatusJSON(pe.Status, errorEnvelope{Error: body})
}

// logAlert emits at the severity the protocol demands. `page` is Error level so
// an alerting rule can key on it without parsing the message.
func logAlert(level billingcontract.AlertLevel, code, rule, message string) {
	switch level {
	case billingcontract.AlertPage:
		log.Error().Str("code", code).Str("rule", rule).Str("alert", "page").Msg(message)
	case billingcontract.AlertWarn:
		log.Warn().Str("code", code).Str("rule", rule).Str("alert", "alert").Msg(message)
	case billingcontract.AlertCount:
		log.Info().Str("code", code).Str("rule", rule).Str("alert", "counter").Msg(message)
	case billingcontract.AlertNone:
		// no alert: nothing to emit
	}
}

// adrRulePattern matches an ADR rule id at the start of a diagnostic string.
//
// The projection packs its verdicts as either a bare rule id ("AZ-8") or a rule
// id followed by a detail ("AZ-28: customer_charge exceeds ..."). Splitting the
// two lets the envelope carry them in their own fields instead of putting the
// same string in both `rule` and `message`, which tells a reader nothing twice.
var adrRulePattern = regexp.MustCompile(`^((?:AZ|AT|LG|BS|PP|PB|EX)-[0-9]+[a-z]*)(?:: (.*))?$`)

// splitRule separates an ADR rule id from its detail. A string that does not
// look like a rule id is returned whole as the detail, with no rule — better an
// empty `rule` than a `rule` field containing prose.
func splitRule(s string) (rule, detail string) {
	m := adrRulePattern.FindStringSubmatch(s)
	if m == nil {
		return "", s
	}
	return m[1], m[2]
}

// logProblem records the projection's own diagnostic text.
//
// The field name carries the SCALE, because the text embeds amounts rendered by
// billingcontract.Amount.String at its documented 1e-6 unit while this service's
// amounts are 1e-12. Labelling it is the honest alternative to either dropping
// the text (losing the clause that explains the refusal) or presenting it as if
// its figures were dollars.
func logProblem(code, problem string) {
	if problem == "" {
		return
	}
	log.Debug().Str("code", code).Str("problem_scaled_1e12", problem).Msg("billing protocol diagnostic")
}
