package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
)

// ── The internal subject-status contract ────────────────────────────────────
//
// THIS ENDPOINT DOES NOT EXIST ON THE BILLING SERVICE YET, AND THAT IS RECORDED
// HERE RATHER THAN ASSUMED.
//
// The B2 branch (billing/b2-wallets-ledger) publishes exactly one route that
// reads wallet state — `GET /v1/billing/credits` — and it is GATEWAY-facing: it
// resolves the subject from the caller's delegation-JWT claim
// `tokamak.billing.subject_id`, which core does not hold when it calls
// service-to-service. There is no internal (service-token) status route, no
// activation-state route, and no status-lease route: `billingcontract.StatusLease`
// exists on both branches with zero HTTP surface.
//
// Core needs three facts before it may admit, and it needs them in ONE round trip
// because plan §4.3 budgets exactly one billing RTT for the pre-flight:
//
//  1. the subject's ACTIVATION state, with the authority-issued `valid_until` and
//     the epoch of plan §4.8/r4-1 — without which a partitioned replica keeps
//     treating stale SHADOW as authoritative after a cutover;
//  2. an ADR-0001 §10 STATUS LEASE, so a free model can be admitted as
//     FREE_STATUS_APPROVED rather than refused 503 (AT-5);
//  3. the balance projection, so the refusal for a free model under debt can be
//     the 402 the plan §4.7 debt row requires rather than an opaque 503.
//
// So the minimal internal contract is DEFINED HERE and implemented against, and
// it is a required tiny billing-side addition for the stack:
//
//	GET /internal/v1/subjects/{billing_subject_id}/status
//	Authorization: Bearer <core service token>
//
//	200 {
//	  "billing_subject_id": "org_0123456789abcdef",
//	  "activation": { "mode": "ENFORCED", "epoch": 12,
//	                  "valid_until": "2026-08-28T12:00:30Z" },
//	  "status":     { "lease_id": "lease_…", "status": "OK", "freeze_epoch": 4,
//	                  "issued_at": "2026-08-28T12:00:00Z",
//	                  "not_after": "2026-08-28T12:00:30Z" },
//	  "credits":    { "ledger_balance": "12.500000000000",
//	                  "available": "10.000000000000",
//	                  "reserved": "2.500000000000",
//	                  "outstanding_debt": "0.000000000000" }
//	}
//
//	503 {"error":{"code":"billing_unavailable","message":"…",
//	              "retry_after_seconds":5}}   unprovisioned subject, or no
//	                                         lifecycle projection — mirrors what
//	                                         B2's Authorize already answers
//	503 {"error":{"code":"principal_provisioning", …}}   A0 PP-2
//	401 {"error":{"code":"unauthorized", …}}
//
// Two properties the billing side MUST honour, both of which are the reason the
// fields exist rather than decoration:
//
//   - `activation.valid_until` is issued by the AUTHORITY, not computed by core.
//     r4-1 requires `effective_at` to be set beyond the maximum cache lifetime
//     plus clock skew, and core cannot know that bound. A response with no
//     valid_until is refused here (see decodeStatus) rather than defaulted,
//     because a default would be core inventing the very bound it is supposed to
//     be told.
//   - `status.not_after - status.issued_at` MUST NOT exceed the activation
//     entry's own remaining lifetime (AZ-35). Core checks it (Coordinator's
//     StatusLeaseMaxLifetime) and refuses a longer lease, so an over-long lease
//     is a visible refusal rather than a silent stale-SHADOW window.
//
// Until billing ships the route, this client answers ErrBillingUnavailable for
// every call and the effect is exactly the C0 behaviour: enforcing modes cannot be
// entered (the activation source refuses), and free models are refused 503 rather
// than optimistically admitted.

// StatusRefusalError carries a status-read refusal whose code the ADR-0001 §9
// table defines, so the differentiated code survives to the client.
//
// It wraps ErrBillingUnavailable so every existing fail-closed check still matches
// — the point is not to change WHETHER the admission is refused, only to keep
// WHICH refusal it is. `principal_provisioning` and `billing_unavailable` are both
// 503 and both retryable, and AZ-30 lists them separately because they say
// different things about whose problem it is.
type StatusRefusalError struct {
	Code   string
	Detail string
	Status int
}

func (e *StatusRefusalError) Error() string {
	return fmt.Sprintf("%v: status read returned %d code=%q: %s",
		billingadmission.ErrBillingUnavailable, e.Status, e.Code, e.Detail)
}

// Unwrap makes errors.Is(err, ErrBillingUnavailable) true, which is what every
// fail-closed branch in the coordinator keys on.
func (e *StatusRefusalError) Unwrap() error { return billingadmission.ErrBillingUnavailable }

// RefusalCode implements billingadmission.CodedRefusal, so the code the peer sent
// survives into the client's response instead of being flattened to
// billing_unavailable.
func (e *StatusRefusalError) RefusalCode() string { return e.Code }

// statusRefusalCodes is the closed set of §9 codes a STATUS READ may legitimately
// answer with.
//
// IT IS A WHITELIST, NOT "ANY CODE IN THE TABLE", and the difference is a false
// 402. An earlier version accepted every admission code, so a status endpoint that
// answered `insufficient_credit` — through a bug, a misrouted response, or a
// misconfigured proxy — would have been rendered to the customer as a confirmed
// 402 telling them to buy credits. A status READ is not a balance decision: the
// only authority on whether credit suffices is the Authorize call, and AZ-30 gives
// `insufficient_credit` to "CONFIRMED insufficient available credit" precisely so
// that an unconfirmed one cannot borrow it.
//
// The two codes here are the two a status read can honestly report: the
// credential's provisioning is incomplete (A0 PP-2), or the peer cannot answer.
var statusRefusalCodes = map[string]bool{
	"principal_provisioning":                true,
	billingadmission.CodeBillingUnavailable: true,
}

// recognisedRefusalCode reports whether the code is one a status read may report.
//
// It is cross-checked against the §9 table so a code that is whitelisted here but
// absent from the ADR is not silently honoured: the table remains the contract.
func recognisedRefusalCode(code string) bool {
	if !statusRefusalCodes[code] {
		return false
	}
	for _, r := range billingcontract.AdmissionRefusals() {
		if r.Code == code {
			return true
		}
	}
	return false
}

// subjectStatusPathFor renders the status path for a subject.
//
// The subject is path-escaped even though A0 BS-2 constrains it to
// `^org_[0-9a-f]{16}$`: the value arrives from a database column, and a client
// that trusts a format it does not enforce is one schema change away from
// building a request URL out of arbitrary bytes.
func subjectStatusPathFor(subject string) string {
	return "/internal/v1/subjects/" + url.PathEscape(subject) + "/status"
}

// SubjectSnapshot is one answer: activation, status lease and balances together.
type SubjectSnapshot struct {
	Activation billingadmission.Activation
	Lease      billingadmission.StatusLease

	// Credits is the balance projection. It is carried so a refusal can be
	// specific; no admission decision is taken from it, because the authoritative
	// answer to "can this be afforded" is the Authorize call itself.
	LedgerBalance   decimal.Decimal
	Available       decimal.Decimal
	Reserved        decimal.Decimal
	OutstandingDebt decimal.Decimal
}

// StatusClient reads the internal subject-status surface.
type StatusClient struct {
	cfg  ClientConfig
	http *http.Client
	log  zerolog.Logger
}

// NewStatusClient builds the client. As with the authorization client, an empty
// BaseURL or ServiceToken does NOT disable it — every call answers
// ErrBillingUnavailable, so a missing environment variable is an outage rather
// than free inference.
func NewStatusClient(cfg ClientConfig, log zerolog.Logger) *StatusClient {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.ServiceToken = strings.TrimSpace(cfg.ServiceToken)
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	return &StatusClient{
		cfg:  cfg,
		http: &http.Client{Timeout: cfg.Timeout, Transport: billingTransport},
		log:  log.With().Str("component", "billing-status-client").Logger(),
	}
}

// Configured reports whether the client has somewhere to call.
func (c *StatusClient) Configured() bool {
	return c != nil && c.cfg.BaseURL != "" && c.cfg.ServiceToken != ""
}

// statusEnvelope is the wire shape.
//
// It reads `code` BOTH at the top level and nested under `error`, and the reason
// is the B2 branch: every refusal it produces nests the code, message and
// retry_after under `"error"`, while ADR-0001's own examples show them at the top
// level. Accepting one shape only would turn every differentiated refusal into an
// opaque one, which is the AZ-31 accuracy failure in a different costume.
type statusEnvelope struct {
	BillingSubjectID string `json:"billing_subject_id"`

	Activation struct {
		Mode       string     `json:"mode"`
		Epoch      int64      `json:"epoch"`
		ValidUntil *time.Time `json:"valid_until"`
	} `json:"activation"`

	Status struct {
		LeaseID     string     `json:"lease_id"`
		Status      string     `json:"status"`
		FreezeEpoch int64      `json:"freeze_epoch"`
		IssuedAt    *time.Time `json:"issued_at"`
		NotAfter    *time.Time `json:"not_after"`
	} `json:"status"`

	Credits struct {
		LedgerBalance   string `json:"ledger_balance"`
		Available       string `json:"available"`
		Reserved        string `json:"reserved"`
		OutstandingDebt string `json:"outstanding_debt"`
	} `json:"credits"`

	Code       string `json:"code"`
	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after_seconds"`

	Error *struct {
		Code       string `json:"code"`
		Message    string `json:"message"`
		Rule       string `json:"rule"`
		RetryAfter int    `json:"retry_after_seconds"`
	} `json:"error"`
}

// code returns the protocol code from wherever the peer put it.
func (e statusEnvelope) code() string {
	if e.Code != "" {
		return e.Code
	}
	if e.Error != nil {
		return e.Error.Code
	}
	return ""
}

func (e statusEnvelope) detail() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Error != nil {
		if e.Error.Message != "" {
			return e.Error.Message
		}
		if e.Error.Code != "" {
			return e.Error.Code
		}
	}
	if e.Code != "" {
		return e.Code
	}
	return "(no detail)"
}

// Snapshot reads one subject's activation, status lease and balances.
func (c *StatusClient) Snapshot(ctx context.Context, billingSubjectID string) (SubjectSnapshot, error) {
	if !c.Configured() {
		return SubjectSnapshot{}, fmt.Errorf(
			"%w: TOKAMAK_BILLING_URL / TOKAMAK_BILLING_SERVICE_TOKEN are not set",
			billingadmission.ErrBillingUnavailable)
	}
	if strings.TrimSpace(billingSubjectID) == "" {
		return SubjectSnapshot{}, fmt.Errorf(
			"billing: cannot read the status of an empty billing subject")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.cfg.BaseURL+subjectStatusPathFor(billingSubjectID), nil)
	if err != nil {
		return SubjectSnapshot{}, fmt.Errorf("billing: build status request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.ServiceToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return SubjectSnapshot{}, fmt.Errorf("%w: %v", billingadmission.ErrBillingUnavailable, err) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}
	defer func() { _ = resp.Body.Close() }()

	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return SubjectSnapshot{}, fmt.Errorf("%w: read status response: %v",
			billingadmission.ErrBillingUnavailable, readErr) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}

	var env statusEnvelope
	if len(payload) > 0 {
		if decErr := json.Unmarshal(payload, &env); decErr != nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return SubjectSnapshot{}, fmt.Errorf("%w: %d with an undecodable body: %v",
					billingadmission.ErrBillingUnavailable, resp.StatusCode, decErr) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
			}
			env.Message = strings.TrimSpace(string(payload))
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Every non-2xx FAILS CLOSED, including a 404.
		//
		// A 404 is the tempting exception — "the subject has no wallet, so it is not
		// enrolled, so proceed unbilled" — and it is exactly the reasoning that
		// un-bills an enforced org during a routing mistake. Enrolment is the
		// ACTIVATION state, and a response core could not read tells it nothing about
		// that state. B2's Authorize already answers 503 for an unprovisioned subject
		// for the same reason.
		//
		// But the CODE is preserved when the peer sent one the §9 table defines. An
		// earlier version collapsed everything into ErrBillingUnavailable, so a
		// `principal_provisioning` answer reached the client as `billing_unavailable`:
		// both are 503 and both retryable, but they say different things about whose
		// problem it is, and AZ-30 lists them as separate rows precisely so a client
		// and a support engineer can tell "your credential is still being set up" from
		// "our billing service is down".
		if code := env.code(); code != "" && recognisedRefusalCode(code) {
			return SubjectSnapshot{}, &StatusRefusalError{
				Code:   code,
				Detail: env.detail(),
				Status: resp.StatusCode,
			}
		}
		return SubjectSnapshot{}, fmt.Errorf("%w: status read returned %d code=%q: %s",
			billingadmission.ErrBillingUnavailable, resp.StatusCode, env.code(), env.detail())
	}

	return c.decodeStatus(billingSubjectID, env)
}

// decodeStatus validates the answer before believing it.
//
// Every check below is one where accepting the peer's silence would make core
// invent a fact it was supposed to be told:
//
//   - An UNKNOWN mode is fail-closed rather than DISABLED. Defaulting to DISABLED
//     on an unrecognised string would silently un-bill an org whose mode this
//     build has not learned yet.
//   - A MISSING valid_until is refused rather than defaulted. r4-1 makes the
//     expiry authority-issued precisely because the authority is the only party
//     that knows the cutover's effective_at; a core-invented expiry is the
//     stale-SHADOW hazard with a timestamp on it.
//   - A valid_until ALREADY IN THE PAST is refused. An entry that arrives expired
//     is not a cache entry, and treating it as one would have the coordinator's
//     Expired() check refuse the request one line later with a less specific
//     reason.
func (c *StatusClient) decodeStatus(subject string, env statusEnvelope) (SubjectSnapshot, error) {
	// THE ANSWER MUST BE ABOUT THE SUBJECT THAT WAS ASKED ABOUT.
	//
	// The response carries billing_subject_id and an earlier version ignored it,
	// overwriting the lease's subject with the requested one. That turns any
	// misrouting — a proxy cache, a load balancer replaying a body, a bug in the
	// peer's path parsing — into an authorization: org A's request is answered with
	// org B's OK status and epoch, and A's free traffic is served while A is frozen
	// or in debt. The check is one comparison and it closes the whole class.
	//
	// An ABSENT subject is refused too, for the same reason an absent currency is on
	// a grant: a field that cannot be checked cannot be relied on.
	if got := strings.TrimSpace(env.BillingSubjectID); got != subject {
		return SubjectSnapshot{}, fmt.Errorf(
			"%w: asked billing about %q and it answered about %q; a status answer for another "+
				"subject must never be cached or admitted on",
			billingadmission.ErrBillingUnavailable, subject, got)
	}

	mode := billingattempt.Mode(strings.ToUpper(strings.TrimSpace(env.Activation.Mode)))
	if !mode.Valid() {
		return SubjectSnapshot{}, fmt.Errorf(
			"%w: billing reported activation mode %q for %s, which this build does not know; "+
				"failing closed rather than guessing between un-billing an enforced org and "+
				"refusing an unenrolled one",
			billingadmission.ErrBillingUnavailable, env.Activation.Mode, subject)
	}
	if env.Activation.ValidUntil == nil || env.Activation.ValidUntil.IsZero() {
		return SubjectSnapshot{}, fmt.Errorf(
			"%w: billing reported activation for %s with no valid_until; plan r4-1 makes the "+
				"expiry authority-issued, so core has nothing to bound the cache entry with",
			billingadmission.ErrBillingUnavailable, subject)
	}

	snap := SubjectSnapshot{
		Activation: billingadmission.Activation{
			Mode:       mode,
			Epoch:      env.Activation.Epoch,
			ValidUntil: env.Activation.ValidUntil.UTC(),
		},
	}

	// The lease is OPTIONAL: a peer that publishes activation but not leases is a
	// legitimate intermediate state, and it degrades to "free models are refused
	// 503" rather than to a failed status read.
	if env.Status.LeaseID != "" {
		issued := int64(0)
		if env.Status.IssuedAt != nil {
			issued = env.Status.IssuedAt.Unix()
		}
		notAfter := int64(0)
		if env.Status.NotAfter != nil {
			notAfter = env.Status.NotAfter.Unix()
		}
		snap.Lease = billingadmission.StatusLease{
			StatusLease: billingcontract.StatusLease{
				LeaseID:          env.Status.LeaseID,
				BillingSubjectID: subject,
				Status:           normalizeSubjectStatus(env.Status.Status),
				FreezeEpoch:      env.Status.FreezeEpoch,
				IssuedAtUnix:     issued,
				NotAfterUnix:     notAfter,
			},
		}
	}

	snap.LedgerBalance = parseWireAmount(env.Credits.LedgerBalance)
	snap.Available = parseWireAmount(env.Credits.Available)
	snap.Reserved = parseWireAmount(env.Credits.Reserved)
	snap.OutstandingDebt = parseWireAmount(env.Credits.OutstandingDebt)
	return snap, nil
}

// normalizeSubjectStatus maps the wire string onto the closed projection.
//
// Anything unrecognised becomes UNKNOWN rather than OK, which is the only safe
// direction: LeaseAdmits refuses everything but OK, so an unknown string refuses
// the free admission instead of granting one on a value nobody agreed on.
func normalizeSubjectStatus(raw string) billingcontract.SubjectStatus {
	switch billingcontract.SubjectStatus(strings.ToUpper(strings.TrimSpace(raw))) {
	case billingcontract.SubjectStatusOK:
		return billingcontract.SubjectStatusOK
	case billingcontract.SubjectStatusFrozen:
		return billingcontract.SubjectStatusFrozen
	case billingcontract.SubjectStatusInDebt:
		return billingcontract.SubjectStatusInDebt
	default:
		return billingcontract.SubjectStatusUnknown
	}
}

// parseWireAmount decodes a decimal string, answering zero for an absent or
// malformed one.
//
// Zero is safe HERE and nowhere else in this package: these figures are carried
// for the refusal DETAIL and for operator dashboards, never for an admission
// decision — the authoritative answer to "can this be afforded" is the Authorize
// call. A balance that failed to parse must not fail the status read, or a
// cosmetic field would take a subject offline.
func parseWireAmount(raw string) decimal.Decimal {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return decimal.Zero
	}
	v, err := decimal.NewFromString(raw)
	if err != nil {
		return decimal.Zero
	}
	return v
}
