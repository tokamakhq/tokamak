// Package billing is core's client side of the credit-authorization protocol
// (ADR-0001) and the activation-state cache the admission coordinator reads.
//
// It can land before the billing service is deployed because every call is
// behind the DISABLED activation mode: with mode DISABLED the coordinator never
// reaches this package at all, and an unconfigured client fails CLOSED rather
// than pretending to succeed.
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
)

// ClientConfig is the transport configuration.
type ClientConfig struct {
	// BaseURL is TOKAMAK_BILLING_URL. Empty means "billing is not configured",
	// which is a fail-closed state rather than a disabled one — see the note on
	// New.
	BaseURL string

	// ServiceToken is the scoped service token core presents. Core→billing is a
	// service-to-service call with no end-user identity: the subject travels in
	// the payload as billing_subject_id (A0 BS-1), never as an ambient identity,
	// so the token authorises the CALLER and the payload names the customer.
	ServiceToken string

	// TokenScope is the scope the token is expected to carry. It is recorded and
	// logged rather than verified here — billing verifies it — but a mismatch
	// between what core thinks it has and what it was issued is worth being able
	// to see in a log line when every call is 403.
	TokenScope string

	// Timeout bounds one call. It is on the request path, so it is also the worst
	// case this adds to admission latency (plan §4.3: one billing RTT).
	Timeout time.Duration
}

const (
	// defaultTimeout is deliberately short. This call is on the hot path before
	// the provider is contacted, and a slow refusal is worse than a fast 503: the
	// client can retry a 503, but nobody can give back the latency.
	defaultTimeout = 3 * time.Second

	// authorizationsPath is the ADR-0001 §2 Authorize endpoint.
	authorizationsPath = "/internal/v1/authorizations"
)

// AuthorizationClient speaks ADR-0001 to the billing service.
type AuthorizationClient struct {
	cfg  ClientConfig
	http *http.Client
	log  zerolog.Logger

	// mismatches counts answers refused as off-protocol. See
	// alertProtocolMismatch for why the count lives here rather than in the
	// process's metrics registry.
	mismatches atomic.Int64
}

var _ billingadmission.AuthorizationClient = (*AuthorizationClient)(nil)

// NewAuthorizationClient builds the client.
//
// An empty BaseURL or ServiceToken does NOT disable the client — it makes every
// call return ErrBillingUnavailable. The distinction matters: "billing is not
// switched on for this org" is the DISABLED activation mode, decided per subject
// and checked before the coordinator gets here, whereas "core cannot reach
// billing" is an outage. A client that silently succeeded when unconfigured
// would turn a missing environment variable into free inference for every
// ENFORCED org, and it would look exactly like a working deployment.
func NewAuthorizationClient(cfg ClientConfig, log zerolog.Logger) *AuthorizationClient {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.ServiceToken = strings.TrimSpace(cfg.ServiceToken)
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	return &AuthorizationClient{
		cfg:  cfg,
		http: &http.Client{Timeout: cfg.Timeout, Transport: billingTransport},
		log: log.With().
			Str("component", "billing-authorization-client").
			Str("token_scope", cfg.TokenScope).
			Logger(),
	}
}

// Configured reports whether the client has somewhere to call. Boot-time checks
// use it to refuse to start in an enforcing mode with no billing URL.
func (c *AuthorizationClient) Configured() bool {
	return c != nil && c.cfg.BaseURL != "" && c.cfg.ServiceToken != ""
}

// ── Wire shapes ─────────────────────────────────────────────────────────────
//
// Every amount is a decimal STRING, never a JSON number. A JSON number is a
// float64 in most decoders, and a float money value is a rounding error waiting
// for a large enough figure. The production storage is numeric(24,12) on both
// sides (ADR-0003 preamble), and a decimal string round-trips it exactly.

// wireScale is the FIXED number of fraction digits every amount is rendered
// with. It matches the numeric(24,12) storage scale on both sides.
//
// The fixed scale is not cosmetic — it is required by the protocol's idempotency
// rule. ADR-0001 §6 compares a retry against the STORED operation field by
// field, as strings (billingcontract.ComparePayloads). decimal.Decimal.String()
// trims trailing zeros, so a value of 5 renders as "5"; billing, rendering the
// same amount from its numeric(24,12) column, produces "5.000000000000". Those
// two strings are unequal, so a perfectly legitimate transport retry would be
// classified DIVERGENT and answered 409 authorization_semantics_conflict with an
// alert (AZ-13) — a paged incident manufactured by a formatting difference.
//
// StringFixed(12) makes the rendering canonical for a given value regardless of
// how that value was computed, which is what the comparison needs.
//
// It is the DOMAIN's constant, not the transport's: the scale is part of the
// protocol, so the rule core enforces on what it accepts and the rule it follows
// when rendering must be the same number.
const wireScale = billingadmission.CanonicalMoneyScale

// maxWireAmount is the largest value numeric(24,12) can hold: 24 significant
// digits with wireScale of them after the point leaves twelve for the whole part.
// It is the magnitude counterpart to wireScale's precision.
var maxWireAmount = decimal.RequireFromString("999999999999.999999999999")

// amountString renders an amount for the wire at the canonical scale.
func amountString(a decimal.Decimal) string { return a.StringFixed(wireScale) }

type authorizeBody struct {
	ChargeEventID    string `json:"charge_event_id"`
	BillingSubjectID string `json:"billing_subject_id"`
	MaxAmount        string `json:"max_amount"`
	Currency         string `json:"currency"`
	PricingVersion   string `json:"pricing_version"`
	OperationEpoch   string `json:"operation_epoch"`
	OpID             string `json:"op_id"`
}

type cancelBody struct {
	ChargeEventID   string `json:"charge_event_id"`
	CancelReason    string `json:"cancel_reason"`
	NonContactProof string `json:"non_contact_proof"`
	OperationEpoch  string `json:"operation_epoch"`
	OpID            string `json:"op_id"`
}

type strandBody struct {
	ChargeEventID  string `json:"charge_event_id"`
	StrandReason   string `json:"strand_reason"`
	OperationEpoch string `json:"operation_epoch"`
	OpID           string `json:"op_id"`
}

// protocolResponse is the shape every ADR-0001 answer shares: a stable code and,
// for a grant, the amount actually reserved and the currency it is reserved in.
type protocolResponse struct {
	Code             string `json:"code"`
	AuthorizedAmount string `json:"authorized_amount"`

	// Currency is carried so the grant can be CHECKED against what was asked for.
	// Without it an amount is not a money value, and a hold denominated in
	// something else does not bound this request at all — every later comparison
	// against it would be arithmetic between two different units.
	//
	// IT IS A REQUIREMENT ON THE PEER, and a new one. ADR-0001 specifies the
	// request payload of every operation and the status/code it must be answered
	// with, but it does not enumerate the RESPONSE body — so this field is core
	// declaring what it needs rather than reading something the ADR already said.
	// The billing service (PR B2) must include `currency` on every grant, and until
	// it does, an ENFORCED admission will be refused 503 with "does not bound this
	// request".
	//
	// Failing closed is the right side to err on: the alternative is accepting an
	// unverifiable ceiling, and the exposure today is nil because billing defaults
	// to DISABLED and the enforcing modes are refused at boot in this build.
	Currency string `json:"currency"`

	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after_seconds"`

	// ── The two shapes the peer may actually send ────────────────────────────
	//
	// The fields below exist because the billing service (PR B2) renders the same
	// protocol facts under different names, and reading only one spelling silently
	// destroys the differentiated refusals of AZ-30.
	//
	// Reserved is the grant-allocated total. B2's authorization-operation response
	// has NO top-level `authorized_amount`: the ceiling it reserved appears as
	// `reserved`, the sum of its grant allocations. Reading only
	// `authorized_amount` would leave the parse failing on an empty string, so
	// EVERY grant would be refused as an unusable one and every ENFORCED admission
	// would 503 with a paged protocol mismatch.
	Reserved string `json:"reserved"`

	// Error is the nested refusal envelope. B2 puts `code`, `message` and
	// `retry_after_seconds` under `"error"` on every 4xx/5xx. Reading only the top
	// level leaves Code empty on every refusal, so differentiatedRefusal never
	// matches: a confirmed 402 insufficient_credit, a 403 billing_frozen and a 422
	// not_safely_billable would all degrade into an opaque 503, and the AZ-8
	// tombstone branch would never fire either. That is precisely the accuracy
	// failure AZ-31 exists to prevent, arriving through the decoder.
	//
	// Accepting both is the right resolution rather than picking a winner: the
	// nested shape is what the peer sends today and the flat shape is what
	// ADR-0001's own examples show, so a client that insisted on one would break
	// against the other for no protocol reason.
	Error *struct {
		Code       string `json:"code"`
		Message    string `json:"message"`
		Rule       string `json:"rule"`
		RetryAfter int    `json:"retry_after_seconds"`
	} `json:"error"`

	// State is B2's echo of the authorization's resulting state. Carried so the
	// mismatch alert can report it; no decision is taken from it, because the
	// protocol's decisions key on (status, code).
	State string `json:"state"`
}

// normalize folds the peer's alternative spellings into the canonical fields.
//
// It runs once, in the transport, so every branch of every operation reads one
// shape. Doing it per call site is how one branch ends up handling the nested
// error and another does not — and the branch that misses it is the one that
// answers 503 to a customer who is actually out of credit.
//
// It never OVERWRITES a value the peer sent at the top level: if both spellings
// are present the canonical one wins, so a peer migrating from one to the other
// cannot have its new field ignored or its old field win by accident.
func (r protocolResponse) normalize() protocolResponse {
	if r.AuthorizedAmount == "" {
		r.AuthorizedAmount = r.Reserved
	}
	if r.Error != nil {
		if r.Code == "" {
			r.Code = r.Error.Code
		}
		if r.Message == "" {
			r.Message = r.Error.Message
		}
		if r.RetryAfter == 0 {
			r.RetryAfter = r.Error.RetryAfter
		}
	}
	return r
}

// Authorize requests a hold (ADR-0001 §2).
//
// There are NO transport retries here, deliberately. A retry cannot shrink the
// window that matters: once the request has been written, "no response" is
// indistinguishable from "the hold was created and the reply was lost", which is
// crash point K2 — and the coordinator already compensates that with an
// unconditional, tombstoning Cancel. Retrying inside the client would widen the
// unknown window (more time before the coordinator can compensate) and add
// latency to the hot path, in exchange for handling a case the caller handles
// correctly anyway.
func (c *AuthorizationClient) Authorize(ctx context.Context, req billingadmission.AuthorizeRequest) (billingadmission.AuthorizeResult, error) {
	if !c.Configured() {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"%w: TOKAMAK_BILLING_URL / TOKAMAK_BILLING_SERVICE_TOKEN are not set",
			billingadmission.ErrBillingUnavailable)
	}
	if req.ChargeEventID == uuid.Nil {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"billing: Authorize needs a charge_event_id minted by core (AZ-6)")
	}
	// AZ-27: the ceiling must be BOUNDED, which a zero is not — it bounds nothing,
	// and an attempt frozen at zero can never lawfully capture, so whatever the
	// provider costs becomes platform loss. Refusing here saves the round trip and
	// names the request rather than the answer.
	if !req.MaxAmount.IsPositive() {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"billing: max_amount must be positive (AZ-27), got %s", req.MaxAmount)
	}
	// A ceiling with more precision than the canonical scale would be silently
	// ROUNDED by amountString, so core would freeze one figure and billing would
	// reserve another — a difference in a value every settlement is validated
	// against (AT-20).
	if req.MaxAmount.Exponent() < -wireScale {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"billing: max_amount %s carries more precision than the %d-digit canonical scale, so "+
				"it cannot be sent without being rounded", req.MaxAmount, wireScale)
	}
	// THE MAGNITUDE HALF OF THE SAME CONSTRAINT, and it had no check anywhere until
	// now. numeric(24,12) is 24 significant digits with 12 after the point, so twelve
	// are left for the whole part; the guard above rejects a value too PRECISE for
	// that column and this one rejects a value too LARGE for it.
	//
	// billingceiling refuses such an amount when it computes one, so in the ordinary
	// path this never fires. It is here because this is the layer that owns the wire
	// format: a caller that reaches Authorize with an amount from anywhere else would
	// otherwise have it rejected by the database on the billing side, AFTER core had
	// committed to the figure — surfacing as a 500 about a numeric field instead of a
	// refusal naming the request.
	if req.MaxAmount.GreaterThan(maxWireAmount) {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"billing: max_amount %s exceeds the largest value the canonical numeric(24,%d) "+
				"scale can carry (%s), so the hold could not be stored",
			req.MaxAmount, wireScale, maxWireAmount)
	}
	// An amount without its currency is not a money value, and the grant is
	// checked against this field on the way back.
	if strings.TrimSpace(req.Currency) == "" {
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"billing: Authorize needs a currency; it is part of the AZ-6 semantic core and the " +
				"grant is validated against it")
	}

	body := authorizeBody{
		ChargeEventID:    req.ChargeEventID.String(),
		BillingSubjectID: req.BillingSubjectID,
		MaxAmount:        amountString(req.MaxAmount),
		Currency:         req.Currency,
		PricingVersion:   req.PricingVersion,
		OperationEpoch:   req.OperationEpoch.UTC().Format(time.RFC3339Nano),
		OpID:             req.OpID.String(),
	}

	status, resp, err := c.post(ctx, authorizationsPath, body)
	if err != nil {
		return billingadmission.AuthorizeResult{}, err
	}

	switch {
	case grantAcknowledged[ackPair{status, resp.Code}]:
		amount, problem, ok := c.grantedCeiling(resp, req)
		if !ok {
			// An unusable grant is 503, never a dispatch. Every settlement is validated
			// against this figure (AT-20), so proceeding on a guess would validate
			// against a ceiling that was never held. The coordinator compensates on the
			// error, which is what releases the hold this answer may have created.
			c.alertProtocolMismatch(billingcontract.OpAuthorize, status, resp.Code, problem)
			return billingadmission.AuthorizeResult{}, fmt.Errorf(
				"%w: authorize returned %d code=%q with an unusable grant: %s",
				billingadmission.ErrBillingUnavailable, status, resp.Code, problem)
		}
		return billingadmission.AuthorizeResult{
			Granted:          true,
			AuthorizedAmount: amount,
			Currency:         strings.TrimSpace(resp.Currency),
		}, nil

	case status == http.StatusOK || status == http.StatusCreated:
		// A 2xx whose code is not a grant is a protocol violation, and the safe
		// reading is "no hold exists". Treating it as a grant would dispatch against
		// nothing.
		c.alertProtocolMismatch(billingcontract.OpAuthorize, status, resp.Code,
			"a 2xx that is not one of the protocol's grant answers")
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"%w: authorize returned %d with unexpected code %q",
			billingadmission.ErrBillingUnavailable, status, resp.Code)

	case resp.Code == billingcontract.CodeAuthorizationCancelled:
		// AZ-8 / crash point K13: Authorize over a cancellation tombstone. Core MUST
		// NOT dispatch, and the client gets 503 — a tombstone is not a statement
		// about the customer's balance, it is a compensated operation being replayed.
		return billingadmission.AuthorizeResult{
			Granted: false,
			Refusal: refusal(billingadmission.CodeBillingUnavailable,
				"authorize refused over a cancellation tombstone (AZ-8)"),
		}, nil

	case differentiatedRefusal(status, resp.Code):
		// Only a MATCHED status/code pair produces a differentiated refusal — see
		// differentiatedRefusal for why the pairing matters.
		return billingadmission.AuthorizeResult{
			Granted: false,
			Refusal: refusal(resp.Code, resp.detail()),
		}, nil

	default:
		// Everything else — 409 semantics conflicts, 410 outside the replay
		// horizon, 5xx, anything unrecognised — is fail-closed and NOT a 402.
		// AZ-31: telling a funded customer to buy credits because billing answered
		// oddly is an accuracy failure, not a UX nit.
		//
		// A status the protocol PAIRS with a refusal code, carrying a different code,
		// is alerted on rather than merely 503'd. It means the peer is not speaking
		// the protocol, and the 503 alone is indistinguishable from an outage — so
		// nobody would ever look.
		if _, statusIsARefusal := differentiatedRefusalPairs[status]; statusIsARefusal {
			c.alertProtocolMismatch(billingcontract.OpAuthorize, status, resp.Code,
				"a refusal status carrying a code the protocol does not pair with it")
		}
		return billingadmission.AuthorizeResult{}, fmt.Errorf(
			"%w: authorize returned %d code=%q: %s",
			billingadmission.ErrBillingUnavailable, status, resp.Code, resp.detail())
	}
}

// grantedCeiling parses and validates the ceiling a grant carries.
//
// The parse is only the first of the checks, and a parse alone is not enough. Each of the rest closes an answer core would otherwise freeze
// onto the attempt and validate every settlement against (AT-20):
//
//   - a NONCANONICAL rendering means the peer is not following the §6 string
//     comparison rule. "5" and "5.000000000000" are the same number and different
//     strings, and the side that stores numeric(24,12) will render the second — so
//     a peer sending the first will classify its own stored value as DIVERGENT on
//     the next retry and answer 409 with an alert (AZ-13). Accepting it here would
//     mean core had confirmed a hold whose retry is a paged incident.
//   - a NON-POSITIVE ceiling bounds nothing: the attempt could never lawfully
//     capture, so whatever the provider costs becomes platform loss (AZ-27, and
//     AT-28h from the other end of the lifecycle).
//   - a MISMATCHED currency is not a bound on this request at all.
//   - an amount that is not EXACTLY what was asked for is a partial authorization,
//     which ADR-0001 does not define.
//
// The coordinator repeats the last three from the AuthorizeResult, because it is
// the layer that compensates and it must not have to trust a client
// implementation to have checked. This is the layer that can see the RENDERING.
func (c *AuthorizationClient) grantedCeiling(
	resp protocolResponse,
	req billingadmission.AuthorizeRequest,
) (decimal.Decimal, string, bool) {
	raw := strings.TrimSpace(resp.AuthorizedAmount)
	amount, err := decimal.NewFromString(raw)
	if err != nil {
		return decimal.Decimal{}, fmt.Sprintf("authorized_amount %q is not a decimal: %v", raw, err), false
	}
	if raw != amountString(amount) {
		return decimal.Decimal{}, fmt.Sprintf(
			"authorized_amount %q is not at the %d-digit canonical scale (%q); ADR-0001 §6 "+
				"compares operations as strings, so the peer's own retry of this operation would "+
				"compare DIVERGENT against it", raw, wireScale, amountString(amount)), false
	}
	if !amount.IsPositive() {
		return decimal.Decimal{}, fmt.Sprintf(
			"the granted ceiling is %s, which bounds nothing (AZ-27, AT-28h)", raw), false
	}
	if got := strings.TrimSpace(resp.Currency); got != req.Currency {
		return decimal.Decimal{}, fmt.Sprintf(
			"the grant is in %q and the request was in %q; a ceiling in another currency does not "+
				"bound this request", got, req.Currency), false
	}
	if !amount.Equal(req.MaxAmount) {
		return decimal.Decimal{}, fmt.Sprintf(
			"billing granted %s for a requested ceiling of %s, and ADR-0001 defines no partial "+
				"authorization", amount, req.MaxAmount), false
	}
	return amount, "", true
}

// Cancel compensates an authorization (ADR-0001 §2).
//
// It is total by design: over an absent row it creates a terminal CANCELLED
// tombstone (AZ-7), over ACTIVE it releases the hold, and over a terminal row it
// returns the stored result. That is what lets the coordinator and the reaper
// compensate crash point K2 — "sent, outcome unknown" — with one unconditional
// call rather than having to find out first.
//
// A 409 stranded_requires_resolution is returned as an ERROR, not swallowed. A
// STRANDED hold is post-contact, so cancelling it would assert non-contact
// nobody established; the caller must leave it for the finalizer.
func (c *AuthorizationClient) Cancel(ctx context.Context, req billingadmission.CancelRequest) error {
	if !c.Configured() {
		return fmt.Errorf("%w: billing client is not configured", billingadmission.ErrBillingUnavailable)
	}
	if req.ChargeEventID == uuid.Nil {
		return fmt.Errorf("billing: Cancel needs a charge_event_id")
	}

	path := fmt.Sprintf("%s/%s/cancel", authorizationsPath, url.PathEscape(req.ChargeEventID.String()))
	status, resp, err := c.post(ctx, path, cancelBody{
		ChargeEventID:   req.ChargeEventID.String(),
		CancelReason:    req.Reason,
		NonContactProof: req.NonContactProof,
		OperationEpoch:  req.OperationEpoch.UTC().Format(time.RFC3339Nano),
		OpID:            req.OpID.String(),
	})
	if err != nil {
		return err
	}
	switch {
	case cancelAcknowledged[ackPair{status, resp.Code}]:
		// The authorization is terminal and holds nothing. Only the protocol's own
		// pairs count — see acknowledgementPairs.
		return nil
	case resp.Code == billingcontract.CodeAlreadyCaptured ||
		resp.Code == billingcontract.CodeCancelOverCapture:
		// Cancelling something already captured is not a retryable transport
		// problem — it means core believed the provider was never contacted while
		// billing has a charge. That is a reconciliation alarm, and swallowing it
		// would hide the one case where the two sides disagree about money.
		return fmt.Errorf("billing: cancel refused over a captured authorization (%s): %s",
			resp.Code, resp.detail())
	case resp.Code == billingcontract.CodeStrandedNeedsResolution:
		return fmt.Errorf("billing: cancel refused, authorization is STRANDED and needs "+
			"evidence-based resolution (AZ: post-contact, so non-contact cannot be asserted): %s",
			resp.detail())
	default:
		// Anything else leaves the CLAIM standing and the hold presumed live. That is
		// the point of the whitelist: `200 authorized` used to make core write
		// CANCELLED over an authorization that still held the customer's credit.
		c.alertProtocolMismatch(billingcontract.OpCancel, status, resp.Code,
			"not one of the protocol's cancel acknowledgements; the hold is presumed LIVE and the "+
				"compensation stays owed")
		return fmt.Errorf("%w: cancel returned %d code=%q: %s",
			billingadmission.ErrBillingUnavailable, status, resp.Code, resp.detail())
	}
}

// Strand retains the hold and raises the alarm (ADR-0001 §2). STRANDED is ACTIVE
// with an alarm attached (AZ-1), not a different financial state.
func (c *AuthorizationClient) Strand(ctx context.Context, req billingadmission.StrandRequest) error {
	if !c.Configured() {
		return fmt.Errorf("%w: billing client is not configured", billingadmission.ErrBillingUnavailable)
	}
	if req.ChargeEventID == uuid.Nil {
		return fmt.Errorf("billing: Strand needs a charge_event_id")
	}

	path := fmt.Sprintf("%s/%s/strand", authorizationsPath, url.PathEscape(req.ChargeEventID.String()))
	status, resp, err := c.post(ctx, path, strandBody{
		ChargeEventID:  req.ChargeEventID.String(),
		StrandReason:   req.Reason,
		OperationEpoch: req.OperationEpoch.UTC().Format(time.RFC3339Nano),
		OpID:           req.OpID.String(),
	})
	if err != nil {
		return err
	}
	// Only the protocol's own pairs discharge the obligation: the alarm is attached
	// (200 stranded / 200 stored_result over an already-STRANDED row) or the
	// authorization is already terminal, so there is nothing left to alarm about
	// (409 already_terminal — a Strand arriving after settlement is a legitimate
	// reordering, not a fault).
	if strandAcknowledged[ackPair{status, resp.Code}] {
		return nil
	}
	// Anything else leaves strand_pending set, so the reaper keeps retrying.
	//
	// The previous version accepted `already_terminal` or `stored_result` at ANY
	// status, and any 2xx whatever its code. Both let an arbitrary answer clear the
	// obligation, and the obligation is the only thing that makes billing raise the
	// alarm AZ-1 requires: cleared wrongly, the hold stays ACTIVE with nothing to
	// distinguish it from a healthy reservation and nothing that will ever look
	// again.
	c.alertProtocolMismatch(billingcontract.OpStrand, status, resp.Code,
		"not one of the protocol's strand acknowledgements; the alarm is presumed UNRAISED and "+
			"strand_pending stays set")
	return fmt.Errorf("%w: strand returned %d code=%q: %s",
		billingadmission.ErrBillingUnavailable, status, resp.Code, resp.detail())
}

// post issues one call and decodes the protocol envelope.
func (c *AuthorizationClient) post(ctx context.Context, path string, body any) (int, protocolResponse, error) {
	var out protocolResponse

	raw, err := json.Marshal(body)
	if err != nil {
		return 0, out, fmt.Errorf("billing: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, out, fmt.Errorf("billing: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// The scoped service token. Core→billing carries no end-user identity: the
	// customer is named in the payload as billing_subject_id, so the token
	// authorises the caller and cannot be confused for the subject.
	req.Header.Set("Authorization", "Bearer "+c.cfg.ServiceToken)
	// There is deliberately no Idempotency-Key header. The idempotency key of
	// every operation IS charge_event_id, in the payload (ADR-0001 §2), and a
	// second transport-level key would be a second answer to "is this the same
	// operation" — one the protocol's semantic-core comparison does not consult
	// (it is on the AZ-20d non-semantic exclusion list).
	resp, err := c.http.Do(req)
	if err != nil {
		// Includes timeouts and context cancellation. Whether any byte reached
		// billing is unknowable from here, which is exactly why the caller
		// compensates with a tombstoning Cancel rather than assuming either way.
		return 0, out, fmt.Errorf("%w: %v", billingadmission.ErrBillingUnavailable, err) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}
	defer func() { _ = resp.Body.Close() }()

	// Bounded read: a peer that streams an unbounded error body must not be able
	// to exhaust core's memory from the request path.
	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return resp.StatusCode, out, fmt.Errorf("%w: read response: %v",
			billingadmission.ErrBillingUnavailable, readErr) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}
	if len(payload) > 0 {
		if decErr := json.Unmarshal(payload, &out); decErr != nil {
			// An undecodable body on a 2xx is not a grant. On a non-2xx the status
			// still classifies the refusal, so the empty envelope is usable.
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return resp.StatusCode, out, fmt.Errorf(
					"%w: %d with an undecodable body: %v",
					billingadmission.ErrBillingUnavailable, resp.StatusCode, decErr) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
			}
			out.Message = strings.TrimSpace(string(payload))
		}
	}
	return resp.StatusCode, out.normalize(), nil
}

func (r protocolResponse) detail() string {
	if r.Message != "" {
		return r.Message
	}
	if r.Code != "" {
		return r.Code
	}
	return "(no detail)"
}

// ── Acknowledgement pairs ───────────────────────────────────────────────────
//
// An ackPair is one (HTTP status, protocol code) answer.
//
// THE PAIRING IS THE POINT, and reading either half alone was a real defect on
// every operation. Cancel accepted any 2xx, so `200 authorized` made core write
// CANCELLED while the hold was still live — a false terminal statement under
// AT-8, over a customer's reserved credit. Strand accepted `already_terminal` or
// `stored_result` at ANY status, so an arbitrary answer cleared strand_pending
// without proof that billing had raised the alarm AZ-1 requires: the hold then
// sits ACTIVE, indistinguishable from a healthy reservation, with nothing that
// will ever look again.
type ackPair struct {
	Status int
	Code   string
}

// acknowledgementPairs DERIVES the acceptable answers for an operation from the
// contract's own transition table.
//
// Deriving rather than listing is deliberate. A hand-written list is a second
// opinion about the protocol, and the two drift silently — the one that decides
// whether a hold is released would be whichever a reviewer read last. Here the
// only thing this file asserts is the PREDICATE that says what "the caller's
// obligation is discharged" means for the operation; every status and code comes
// from billingcontract, so an ADR change that alters the table alters this set
// too, and the test pins what the derivation currently produces.
// The relation is PayloadEqual, and that is the right lens rather than a
// convenience: core never sends a DIVERGENT operation. A retry carries the same
// semantic core by construction — the op_id differs and AZ-20d excludes it — so
// the answers core can legitimately receive are the equal-payload ones, plus the
// payload-insensitive entries the lookup falls back to. Deriving under
// PayloadNA instead would pick up the fail-closed divergent outcomes and miss
// `200 stored_result` entirely.
func acknowledgementPairs(
	op billingcontract.AuthorizationOp,
	discharged func(billingcontract.AuthorizationOutcome) bool,
) map[ackPair]bool {
	out := map[ackPair]bool{}
	for _, from := range billingcontract.AllAuthorizationStates() {
		outcome, ok := billingcontract.TransitionAuthorization(from, op, billingcontract.PayloadEqual)
		if !ok || !discharged(outcome) {
			continue
		}
		out[ackPair{Status: outcome.HTTPStatus, Code: outcome.Code}] = true
	}
	return out
}

var (
	// grantAcknowledged: the answers that mean a hold EXISTS to dispatch against.
	//
	// The predicate is `the resulting state RESERVES something`, which excludes the
	// `200 stored_result` an Authorize gets over a CAPTURED or RELEASED row — money
	// that is already resolved is not a hold. It cannot exclude it on the WIRE,
	// because that answer is byte-identical to the one a live ACTIVE row gives; what
	// this set buys is that a 2xx carrying any other code is refused, and the amount
	// and currency checks then carry the rest.
	grantAcknowledged = acknowledgementPairs(billingcontract.OpAuthorize,
		func(o billingcontract.AuthorizationOutcome) bool {
			return o.HTTPStatus < 400 && o.Next.HoldsReservation()
		})

	// cancelAcknowledged: the answers that mean the authorization RESERVES
	// NOTHING. That is the whole obligation of a Cancel, and it is exactly what
	// makes the operation total over crash point K2 — the tombstone it creates when
	// no row existed (AZ-7) reserves nothing either.
	cancelAcknowledged = acknowledgementPairs(billingcontract.OpCancel,
		func(o billingcontract.AuthorizationOutcome) bool {
			return o.HTTPStatus < 400 && !o.Next.HoldsReservation()
		})

	// strandAcknowledged: the answers that mean the ALARM IS ON THE HOLD, or that
	// there is no longer a hold to alarm about. A refusal status is acceptable here
	// and nowhere else: `409 already_terminal` is the protocol telling core the
	// money was resolved while its Strand was in flight, which discharges the
	// obligation as completely as raising the alarm would.
	strandAcknowledged = acknowledgementPairs(billingcontract.OpStrand,
		func(o billingcontract.AuthorizationOutcome) bool {
			return o.Next == billingcontract.AuthorizationStranded || o.Next.IsTerminal()
		})
)

// alertProtocolMismatch discharges the AZ-31 observability obligation for an
// answer the protocol does not define.
//
// It exists because "fail closed" and "nobody finds out" are two different
// things, and the client had the second. A 503 from a status/code disagreement is
// indistinguishable in every dashboard from a 503 caused by billing being down,
// so a peer that had started answering wrongly would look like an outage that
// never resolved — and the accuracy failure AZ-31 exists to prevent would be
// invisible for as long as the outage was tolerated.
//
// The counter is on the client rather than in a global registry: this package must
// not import the process's metrics wiring (that is bootstrap's, and the
// dependency would run the wrong way), and one process has one client. The log
// line carries a stable `event` so an alert rule can key on it without parsing
// prose.
func (c *AuthorizationClient) alertProtocolMismatch(op billingcontract.AuthorizationOp, status int, code, problem string) {
	if c == nil {
		return
	}
	c.mismatches.Add(1)
	c.log.Error().
		Str("event", protocolMismatchEvent).
		Str("alert", string(billingcontract.AlertPage)).
		Str("op", string(op)).
		Int("http_status", status).
		Str("code", code).
		Str("problem", problem).
		Int64("mismatches_total", c.mismatches.Load()).
		Msg("billing answered outside the ADR-0001 protocol; failing closed with 503 and leaving " +
			"the obligation owed")
}

// protocolMismatchEvent is the stable name an alert rule keys on. It is a
// constant so the log line and any dashboard cannot disagree about the spelling.
const protocolMismatchEvent = "billing_protocol_mismatch"

// ProtocolMismatches reports how many answers this client has refused as
// off-protocol. Exposed so the runtime can publish it and so a test can assert
// that failing closed also RAISED something.
func (c *AuthorizationClient) ProtocolMismatches() int64 {
	if c == nil {
		return 0
	}
	return c.mismatches.Load()
}

// differentiatedRefusalPairs is the closed set of (status, code) pairs that mean
// what the ADR-0001 §9 table says they mean.
//
// The status ALONE is not enough, and reading it that way was a real defect. A
// 402 carrying `billing_unavailable` — a plausible shape from a peer whose own
// dependency is down — became "confirmed insufficient credit", which is precisely
// the accuracy failure AZ-31 exists to prevent: a funded customer told to buy
// credits because something else broke. A 402 with an unrecognised or absent code
// was read the same way.
//
// The pairing also protects the other direction. A refusal whose code and status
// disagree is a peer that is not speaking the protocol, and the honest answer to
// that is 503 — fail closed, and page — rather than picking whichever half looks
// more authoritative.
var differentiatedRefusalPairs = map[int]string{
	http.StatusPaymentRequired:     billingadmission.CodeInsufficientCredit,
	http.StatusForbidden:           billingadmission.CodeBillingFrozen,
	http.StatusUnprocessableEntity: billingadmission.CodeNotSafelyBillable,
}

// differentiatedRefusal reports whether this status/code pair is one the protocol
// defines.
func differentiatedRefusal(status int, code string) bool {
	want, ok := differentiatedRefusalPairs[status]
	return ok && code == want
}

// refusal builds a domain Refusal from the ADR-0001 §9 table.
//
// The status and Retry-After are looked up from billingcontract rather than
// written here, so the four dialects cannot end up answering differently for the
// same condition.
func refusal(code, detail string) *billingadmission.Refusal {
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
	return &billingadmission.Refusal{
		HTTPStatus: http.StatusServiceUnavailable,
		Code:       billingadmission.CodeBillingUnavailable,
		RetryAfter: true,
		Detail:     fmt.Sprintf("unclassified refusal code %q: %s", code, detail),
	}
}
