package billingcontract

import (
	"errors"
	"regexp"
	"sort"
)

// This file is the machine-checkable projection of
// docs/architecture/billing-subject-contract.md §2 (personal-org
// provisioning, PP-*) and §3 (principal → org binding, PB-*).
//
// It is data, not behaviour: the states, the legal transitions, the refusal
// shapes and the derived binding classification. Auth (which owns the
// api_keys row and the intent row) and, later, core (which owns the org
// creation) both import it, so a divergence between the document and either
// implementation is a test failure rather than a review miss.

// ProvisioningState is the state of one personal-org provisioning intent
// (contract §2.2). The zero value is deliberately invalid: an unset state
// must never be mistaken for a usable one.
type ProvisioningState string

const (
	// ProvisioningUnset is the zero value. Not a state — a missing one.
	ProvisioningUnset ProvisioningState = ""

	// ProvisioningRequested — the key row exists marked pending_org and an
	// intent row exists. NEITHER org row is confirmed. Key unusable.
	ProvisioningRequested ProvisioningState = "REQUESTED"

	// ProvisioningCore — core's organizations row exists with its minted
	// public_id. The auth mirror/membership/RBAC are NOT confirmed.
	//
	// PP-1a: the plan's "PROVISIONED_AUTH" name is deliberately NOT used. A
	// state meaning "auth has the row but core does not" is unreachable by
	// construction (core mints the public_id, the outbox runs core → auth),
	// and naming the reachable state after the store that is not yet
	// confirmed is what produced the PP-5 mislabelling defect.
	ProvisioningCore ProvisioningState = "PROVISIONED_CORE"

	// ProvisioningBoth — core row AND auth mirror + membership + RBAC owner
	// assignment all confirmed, and the two rows AGREE on public_id.
	ProvisioningBoth ProvisioningState = "PROVISIONED_BOTH"

	// ProvisioningActive — PROVISIONED_BOTH plus the billing subject exists
	// with state ACTIVE and a wallet row. The key's billing_subject_id is
	// written and immutable. The ONLY state in which the key may serve
	// inference (PP-2).
	ProvisioningActive ProvisioningState = "ACTIVE"

	// ProvisioningBlocked — provisioning completed but the subject is not
	// admissible (archived / pending-delete / deleted before activation).
	// PP-7a: the key MUST be revoked.
	ProvisioningBlocked ProvisioningState = "BLOCKED"

	// ProvisioningFailed — a step exhausted its retry budget, or the
	// deadline passed. Operator-retryable back to REQUESTED (PP-6), reusing
	// the SAME org row if one was created.
	ProvisioningFailed ProvisioningState = "FAILED"

	// ProvisioningAbandoned — FAILED past the retention window. The intent
	// is closed and the key is revoked (PP-7a).
	ProvisioningAbandoned ProvisioningState = "ABANDONED"
)

// AllProvisioningStates lists every state, in state-machine order. Used by
// tests to prove the transition table is total.
func AllProvisioningStates() []ProvisioningState {
	return []ProvisioningState{
		ProvisioningRequested,
		ProvisioningCore,
		ProvisioningBoth,
		ProvisioningActive,
		ProvisioningBlocked,
		ProvisioningFailed,
		ProvisioningAbandoned,
	}
}

// ProvisioningFailureReason is the closed set of reasons PP-5 enumerates. A
// FAILED/BLOCKED intent MUST carry one: "failed" without a reason is
// indistinguishable from a bug, and the reasons have different operator
// responses (retry vs page vs P1).
type ProvisioningFailureReason string

const (
	ReasonNone ProvisioningFailureReason = ""

	// ReasonCoreInsert — core's org insert failed synchronously. No auth row
	// was written (core is first), so no wallet exists either (PP-7).
	ReasonCoreInsert ProvisioningFailureReason = "core_insert"

	// ReasonAuthPermanent — auth rejected the org permanently (e.g. an
	// owner_floor 409). PAGE: a fresh personal org cannot legitimately
	// violate the owner floor, so this is a bug.
	ReasonAuthPermanent ProvisioningFailureReason = "auth_permanent"

	// ReasonPublicIDDivergence — the auth mirror's public_id disagrees with
	// core's. P1: this is the exact corruption BS-3 exists to prevent.
	ReasonPublicIDDivergence ProvisioningFailureReason = "public_id_divergence"

	// ReasonTimeout — the overall provisioning deadline elapsed. The key
	// MUST be revoked, not silently left pending (PP-5).
	ReasonTimeout ProvisioningFailureReason = "timeout"

	// ReasonSubjectNotAdmissible — the subject reached a non-ACTIVE state
	// before activation. Terminal for this intent; the key MUST be revoked.
	ReasonSubjectNotAdmissible ProvisioningFailureReason = "subject_not_admissible"
)

// AllProvisioningFailureReasons lists the closed reason set.
func AllProvisioningFailureReasons() []ProvisioningFailureReason {
	return []ProvisioningFailureReason{
		ReasonCoreInsert,
		ReasonAuthPermanent,
		ReasonPublicIDDivergence,
		ReasonTimeout,
		ReasonSubjectNotAdmissible,
	}
}

// ValidProvisioningFailureReason reports whether reason is in the closed set.
func ValidProvisioningFailureReason(reason ProvisioningFailureReason) bool {
	for _, candidate := range AllProvisioningFailureReasons() {
		if candidate == reason {
			return true
		}
	}
	return false
}

// provisioningTransitions is the complete legal-transition table of §2.2.
// Anything absent MUST be refused — a silently-dropped transition is
// indistinguishable from one that never happened.
//
//	REQUESTED        → PROVISIONED_CORE | FAILED
//	PROVISIONED_CORE → PROVISIONED_BOTH | FAILED
//	PROVISIONED_BOTH → ACTIVE | BLOCKED | FAILED
//	ACTIVE           → BLOCKED            (subject stopped being admissible)
//	BLOCKED          → (terminal)
//	FAILED           → REQUESTED (operator retry, PP-6) | ABANDONED
//	ABANDONED        → (terminal)
//
// Two entries need justification because an earlier reading omitted them:
//
//   - PROVISIONED_BOTH → FAILED exists because the deadline reaper must be
//     able to fail an intent from ANY non-terminal state. §2.2's failure
//     table lists "billing unreachable ⇒ stays PROVISIONED_BOTH, alert on
//     age" for the transient case and, separately, "deadline exceeded ⇒
//     FAILED(timeout)" with no state qualifier. Without this edge a
//     permanently-stuck PROVISIONED_BOTH intent could never reach a terminal
//     state and its key would answer 503 forever — exactly what PP-5's
//     "revoke, not silently left pending" forbids.
//
//   - ACTIVE → BLOCKED exists because §2.2 defines BLOCKED as "provisioning
//     completed but the subject is not admissible", and a subject can be
//     archived or deleted after activation. It is the only transition out of
//     ACTIVE: an active intent never fails or is abandoned, because its key
//     is already bound and PB-2 makes that binding immutable.
var provisioningTransitions = map[ProvisioningState][]ProvisioningState{
	ProvisioningRequested: {ProvisioningCore, ProvisioningFailed},
	ProvisioningCore:      {ProvisioningBoth, ProvisioningFailed},
	ProvisioningBoth:      {ProvisioningActive, ProvisioningBlocked, ProvisioningFailed},
	ProvisioningActive:    {ProvisioningBlocked},
	ProvisioningBlocked:   {},
	ProvisioningFailed:    {ProvisioningRequested, ProvisioningAbandoned},
	ProvisioningAbandoned: {},
}

// Sentinel errors for the transition checker.
var (
	ErrProvisioningUnknownState   = errors.New("billingcontract: unknown provisioning state")
	ErrProvisioningNotPermitted   = errors.New("billingcontract: provisioning transition not permitted")
	ErrProvisioningReasonRequired = errors.New("billingcontract: terminal-failure transition requires a reason")
	ErrProvisioningReasonInvalid  = errors.New("billingcontract: provisioning failure reason not in the closed set")
)

// ValidProvisioningState reports whether state is one of the seven.
func ValidProvisioningState(state ProvisioningState) bool {
	_, ok := provisioningTransitions[state]
	return ok
}

// ProvisioningTransitionsFrom returns the states reachable from state, sorted
// for deterministic test output. An unknown state yields nil.
func ProvisioningTransitionsFrom(state ProvisioningState) []ProvisioningState {
	next, ok := provisioningTransitions[state]
	if !ok {
		return nil
	}
	out := make([]ProvisioningState, len(next))
	copy(out, next)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ProvisioningTerminal reports whether state admits no further transition.
// BLOCKED and ABANDONED are terminal. FAILED is NOT: PP-6 allows an operator
// retry back to REQUESTED, and that difference is the whole point of keeping
// ABANDONED as a separate state.
func ProvisioningTerminal(state ProvisioningState) bool {
	next, ok := provisioningTransitions[state]
	return ok && len(next) == 0
}

// CheckProvisioningTransition validates one transition. It is the single
// predicate every implementation must consult, so no code path can invent an
// edge the document does not have.
//
// A transition INTO FAILED or BLOCKED must name a reason from the closed set
// (PP-5). A transition into any other state must not: a reason attached to a
// forward step would be recorded as if something had gone wrong.
func CheckProvisioningTransition(from, to ProvisioningState, reason ProvisioningFailureReason) error {
	next, ok := provisioningTransitions[from]
	if !ok {
		return ErrProvisioningUnknownState
	}
	if !ValidProvisioningState(to) {
		return ErrProvisioningUnknownState
	}
	permitted := false
	for _, candidate := range next {
		if candidate == to {
			permitted = true
			break
		}
	}
	if !permitted {
		return ErrProvisioningNotPermitted
	}
	switch to {
	case ProvisioningFailed, ProvisioningBlocked, ProvisioningAbandoned:
		if reason == ReasonNone {
			return ErrProvisioningReasonRequired
		}
		if !ValidProvisioningFailureReason(reason) {
			return ErrProvisioningReasonInvalid
		}
	default:
		if reason != ReasonNone {
			return ErrProvisioningReasonInvalid
		}
	}
	return nil
}

// ProvisioningUsableForInference reports whether a principal whose intent is
// in this state may invoke an inference route. PP-2: ONLY ACTIVE — including
// free models, including passthrough, including image generation, including
// OTLP ingest.
func ProvisioningUsableForInference(state ProvisioningState) bool {
	return state == ProvisioningActive
}

// ProvisioningRevokesKey reports whether reaching this state MUST revoke the
// key (PP-5, PP-7a). Leaving a permanently-unusable key in a user's list,
// answering 403 forever, is worse than removing it: the user cannot tell it
// from a working key.
//
// The REASON is part of the rule, not decoration, and this is the only place
// that should encode it. §2.2's failure table names key revocation for three
// closings:
//
//   - BLOCKED (subject not admissible) — the org it would have billed will
//     never be admissible, so the key can never work;
//   - ABANDONED — the intent is closed past its retention window;
//   - FAILED **with reason `timeout`** — PP-5's deadline row says the key
//     "MUST be revoked, not silently left pending".
//
// FAILED for any OTHER reason does not revoke, because PP-6 lets an operator
// retry such an intent back to REQUESTED and the key must survive that. That
// asymmetry is why this takes the reason: a caller that only looked at the
// state would either strand timed-out keys (answering 403 forever, the exact
// thing PP-7a forbids) or destroy keys that a retry was about to revive.
func ProvisioningRevokesKey(state ProvisioningState, reason ProvisioningFailureReason) bool {
	switch state {
	case ProvisioningBlocked, ProvisioningAbandoned:
		return true
	case ProvisioningFailed:
		return reason == ReasonTimeout
	default:
		return false
	}
}

// ProvisioningRefusal is the HTTP shape PP-2 mandates for a key whose intent
// has not reached ACTIVE. The distinction is load-bearing: 503 says "this
// will probably work shortly", 403 says "it never will".
type ProvisioningRefusal struct {
	// Status is 503 while provisioning is in progress, 403 once it cannot
	// succeed, and 0 for ACTIVE (no refusal).
	Status int
	// Code is the stable machine-readable code clients match on.
	Code string
	// Retryable mirrors Status == 503 and is what drives Retry-After.
	Retryable bool
}

// Stable refusal codes. They are part of the response contract for every
// inference route — do not reword them.
const (
	// CodeOrgProvisioningPending — the credential's personal org is still
	// being provisioned. 503 + Retry-After (PP-2). Deliberately NOT 402:
	// per plan §4.3 the "buy more credits" answer is reserved for confirmed
	// insufficiency, and this is a platform-side provisioning delay.
	CodeOrgProvisioningPending = "org_provisioning_pending"

	// CodeOrgProvisioningFailed — provisioning cannot succeed (BLOCKED /
	// FAILED / ABANDONED). 403.
	CodeOrgProvisioningFailed = "org_provisioning_failed"
)

// ProvisioningRefusalFor maps a state onto its refusal. ACTIVE returns the
// zero value, whose Status of 0 means "admit".
//
// An unknown/unset state is refused as PENDING rather than admitted: fail
// closed, and treat "we do not know" as "not yet" so a rolling deploy or a
// half-written row can never produce an admitted-but-unbound principal.
func ProvisioningRefusalFor(state ProvisioningState) ProvisioningRefusal {
	switch state {
	case ProvisioningActive:
		return ProvisioningRefusal{}
	case ProvisioningBlocked, ProvisioningFailed, ProvisioningAbandoned:
		return ProvisioningRefusal{Status: 403, Code: CodeOrgProvisioningFailed}
	default:
		return ProvisioningRefusal{Status: 503, Code: CodeOrgProvisioningPending, Retryable: true}
	}
}

// DefaultProvisioningDeadlineSeconds is PP-5's `provisioning_deadline`
// default of 15 minutes, expressed in seconds so this package keeps its
// stdlib-only import set meaningful to non-Go consumers of the contract.
// Q10 of the contract's open questions may change the value; it may not
// change the state machine.
const DefaultProvisioningDeadlineSeconds = 15 * 60

// subjectShape is BS-1's literal form: `org_` plus exactly 16 lowercase hex
// characters. Anchored at both ends so a longer string cannot pass on a
// prefix match.
var subjectShape = regexp.MustCompile(`^org_[0-9a-f]{16}$`)

// ValidBillingSubjectID reports whether s has the canonical billing-subject
// shape (BS-1/BS-2).
//
// This is the only part of the subject's validity auth can check locally —
// core owns the value, so auth cannot confirm that a well-shaped id names a
// real organization. That makes it a weak check for a strong reason: without
// it, the internal transition endpoint accepts ANY non-empty string as the
// payer (whitespace, a numeric id, another tenant's identifier) and the
// activation path then writes it onto a key as an immutable binding.
//
// Callers must trim before calling; a value with surrounding whitespace is
// rejected rather than silently accepted, so that Go and the database's
// CHECK constraint agree on exactly which strings are subjects.
func ValidBillingSubjectID(s string) bool {
	return subjectShape.MatchString(s)
}

// ---------------------------------------------------------------------------
// Principal → org binding (§3)
// ---------------------------------------------------------------------------

// BindingState classifies an inference-capable principal's relationship to a
// billing subject. PB-12: `pending_org` and `legacy_unbound` are DISTINCT and
// MUST NOT be conflated — one is "not yet", the other is "never, by
// grandfather" — and they have opposite handling: a new unbound principal is
// a bug to reject, an old one is a migration item to drain.
type BindingState string

const (
	// BindingBound — the principal carries an immutable billing_subject_id.
	// The only state in which a credit authorization may be requested.
	BindingBound BindingState = "bound"

	// BindingPendingOrg — created by a zero-org user; a provisioning intent
	// is in flight. UNUSABLE (PP-2), not free-only.
	BindingPendingOrg BindingState = "pending_org"

	// BindingLegacyUnbound — a pre-A2b principal. Free-models-only and
	// excluded from billing enrollment (PB-3). The population is closed and
	// monotonically non-increasing (PB-1a, PB-4).
	BindingLegacyUnbound BindingState = "legacy_unbound"
)

// DeriveBindingState classifies a principal from the two facts a credential
// store actually holds. Deriving rather than storing a discriminator column
// is deliberate: a stored copy would need a full-table backfill to introduce
// (forbidden on the hot credential table) and could then disagree with the
// columns it summarises.
//
//   - hasSubject: the principal carries a non-empty billing_subject_id.
//   - hasPendingIntent: the principal references a provisioning intent that
//     has not yet reached ACTIVE.
//
// A PENDING INTENT WINS over a present subject. That ordering is the whole
// safety property of this function, and the reverse — which an earlier version
// had, on the reasoning that "the binding is the stronger fact" — is a PP-2
// bypass:
//
// a key carrying a subject while its intent is still REQUESTED or
// PROVISIONED_CORE would classify as `bound` and be admitted for PAID
// inference against an organization whose existence has not been confirmed in
// both views (PP-3). Any path that populated the subject early — a repair
// script, a half-applied activation, a future optimisation that "already knows
// the org" — silently becomes a billing hole.
//
// Nothing legitimate needs the other order: activation advances the intent and
// writes the key's binding in ONE transaction, so a live intent and a usable
// binding never coexist in committed state.
func DeriveBindingState(hasSubject, hasPendingIntent bool) BindingState {
	switch {
	case hasPendingIntent:
		return BindingPendingOrg
	case hasSubject:
		return BindingBound
	default:
		return BindingLegacyUnbound
	}
}

// BindingAdmitsPaidInference reports whether a principal in this state may
// produce a CREDIT_AUTHORIZED attempt (PB-3). Only a bound principal may.
func BindingAdmitsPaidInference(state BindingState) bool {
	return state == BindingBound
}

// BindingAdmitsFreeInference reports whether a principal in this state may
// reach an inference route at all, on free models.
//
// legacy_unbound: yes — free-models-only (PB-3, plan §4.7 "Legacy unbound
// key"). pending_org: NO — PP-2 makes it unusable on every route including
// free models, which is precisely why the two states cannot be merged.
func BindingAdmitsFreeInference(state BindingState) bool {
	return state == BindingBound || state == BindingLegacyUnbound
}

// BindingEnrollable reports whether a principal in this state may be counted
// in a billing enrollment or activation cohort (PB-3).
func BindingEnrollable(state BindingState) bool {
	return state == BindingBound
}

// Delegation-claim names PB-7 requires. They live here, next to the rules
// that give them meaning, and the delegation package's struct tags are
// pinned against them by test so a rename cannot land in one place only.
const (
	// ClaimBillingSubjectID carries the canonical billing_subject_id
	// (`org_…`). Empty/absent ⇒ unbound principal ⇒ free-models-only.
	ClaimBillingSubjectID = "tokamak.billing.subject_id"

	// ClaimCredentialClass carries A2a's key class (`inference` |
	// `management`). Only `inference` may reach an inference route.
	ClaimCredentialClass = "tokamak.principal.credential_class" //nolint:gosec // G101: a claim name, not a credential

	// ClaimCredentialID carries the canonical id of the credential that
	// authorized the call.
	//
	// DEVIATION from PB-7's literal name, recorded here rather than argued
	// in a review: A2a already shipped this claim as
	// `tokamak.principal.api_key_id`, minted and verified end to end. PB-7
	// names it `tokamak.principal.credential_id` in anticipation of
	// credential classes beyond api_keys. Renaming a live claim would
	// require a dual-read window across gateway and core for no behavioural
	// gain, so the wire name stays `api_key_id` and this constant records
	// the mapping. When a second inference-capable credential class lands
	// (PB-1), that PR renames the claim with a dual-read window and updates
	// this constant.
	ClaimCredentialID = "tokamak.principal.api_key_id" //nolint:gosec // G101: a claim name, not a credential
)
