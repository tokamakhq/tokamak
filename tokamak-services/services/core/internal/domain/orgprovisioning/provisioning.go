// Package orgprovisioning is CORE's half of the personal-org provisioning
// handshake described in docs/architecture/billing-subject-contract.md §2
// (rules PP-1 … PP-8) and §2.3 ("the core-side handshake").
//
// Division of ownership, because getting it wrong is the whole hazard the
// contract exists to close:
//
//   - CORE owns organizations and mints the immutable public_id (PP-1). It
//     creates the org and DRIVES the intent forward.
//   - AUTH owns the credential. It records an INTENT — a durable statement
//     that a personal org is needed — and writes the key's binding exactly
//     once, when the intent reaches ACTIVE. Auth MUST NOT create an org row
//     or mint a public_id, and has no code that could.
//
// WHY THIS PACKAGE DUPLICATES THE STATE MACHINE. The A2b branch puts the
// canonical table in tokamak/contract/billingcontract so core, auth and
// billing all read one copy. That package is not on main yet, and importing
// an unmerged branch is not an option, so this is a deliberate core-local
// mirror of the same table. It is a WIRE contract either way — the strings
// below are what auth's internal API accepts — so a divergence shows up as a
// 422 from auth rather than as silent drift. When A2b merges, this file's
// State/Reason types should be replaced by billingcontract's and the
// transition table deleted, not kept in parallel.
package orgprovisioning

import (
	"errors"
	"sort"
)

// State is the state of one personal-org provisioning intent. The zero value
// is deliberately invalid: an unset state must never be mistaken for a usable
// one.
type State string

const (
	// StateUnset is the zero value. Not a state — a missing one.
	StateUnset State = ""

	// StateRequested — the key row exists marked pending_org and an intent
	// row exists. NEITHER org row is confirmed. Key unusable.
	StateRequested State = "REQUESTED"

	// StateProvisionedCore — core's organizations row exists with its minted
	// public_id. The auth mirror / membership / RBAC owner grant are NOT yet
	// confirmed.
	//
	// PP-1a: the plan's "PROVISIONED_AUTH" name is deliberately NOT used. A
	// state meaning "auth has the row but core does not" is unreachable by
	// construction, and naming the reachable state after the store that is
	// not yet confirmed is what produced the PP-5 mislabelling defect.
	StateProvisionedCore State = "PROVISIONED_CORE"

	// StateProvisionedBoth — core's row AND auth's mirror + membership +
	// owner grant are all confirmed, and the two agree on public_id.
	StateProvisionedBoth State = "PROVISIONED_BOTH"

	// StateActive — PROVISIONED_BOTH plus the billing subject exists with a
	// wallet. The only state in which the key may serve inference (PP-2).
	StateActive State = "ACTIVE"

	// StateBlocked — provisioning completed but the subject is not
	// admissible. The key MUST be revoked (PP-7a); auth does that.
	StateBlocked State = "BLOCKED"

	// StateFailed — a step exhausted its budget, or the deadline passed.
	// Operator-retryable back to REQUESTED (PP-6), reusing the SAME org row.
	StateFailed State = "FAILED"

	// StateAbandoned — FAILED past the retention window.
	StateAbandoned State = "ABANDONED"
)

// Reason is the closed set of failure reasons PP-5 enumerates. A
// FAILED/BLOCKED/ABANDONED intent MUST carry one: "failed" with no reason is
// indistinguishable from a bug, and the reasons have different operator
// responses (retry vs page vs P1).
type Reason string

const (
	ReasonNone Reason = ""

	// ReasonCoreInsert — core's org insert failed synchronously. No auth row
	// was written (core is first), so no wallet exists either (PP-7).
	ReasonCoreInsert Reason = "core_insert"

	// ReasonAuthPermanent — auth rejected the org permanently (e.g. an
	// owner_floor 409). PAGE: a fresh personal org cannot legitimately
	// violate the owner floor, so this is a bug.
	ReasonAuthPermanent Reason = "auth_permanent"

	// ReasonPublicIDDivergence — the two views disagree on public_id. P1:
	// this is the exact corruption BS-3 exists to prevent.
	ReasonPublicIDDivergence Reason = "public_id_divergence"

	// ReasonTimeout — the overall provisioning deadline elapsed. The key
	// MUST be revoked, not silently left pending (PP-5).
	ReasonTimeout Reason = "timeout"

	// ReasonSubjectNotAdmissible — the subject stopped being admissible
	// before activation. Terminal for this intent; the key MUST be revoked.
	ReasonSubjectNotAdmissible Reason = "subject_not_admissible"
)

// transitions is the complete legal-transition table of contract §2.2.
// Anything absent MUST be refused. Auth enforces it too — this copy exists so
// the driver never SENDS an illegal transition, which auth would answer 422
// and the dispatcher would (correctly) treat as a permanent driver bug.
var transitions = map[State][]State{
	StateRequested:       {StateProvisionedCore, StateFailed},
	StateProvisionedCore: {StateProvisionedBoth, StateFailed},
	StateProvisionedBoth: {StateActive, StateBlocked, StateFailed},
	StateActive:          {StateBlocked},
	StateBlocked:         {},
	StateFailed:          {StateRequested, StateAbandoned},
	StateAbandoned:       {},
}

// Sentinel errors for the transition checker.
var (
	ErrUnknownState   = errors.New("orgprovisioning: unknown provisioning state")
	ErrNotPermitted   = errors.New("orgprovisioning: transition not permitted")
	ErrReasonRequired = errors.New("orgprovisioning: terminal-failure transition requires a reason")
	ErrReasonInvalid  = errors.New("orgprovisioning: failure reason not in the closed set")
)

// ValidState reports whether state is one of the seven.
func ValidState(state State) bool {
	_, ok := transitions[state]
	return ok
}

// AllStates lists every state, sorted, for tests that must be total.
func AllStates() []State {
	out := make([]State, 0, len(transitions))
	for state := range transitions {
		out = append(out, state)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// AllReasons lists the closed reason set.
func AllReasons() []Reason {
	return []Reason{
		ReasonCoreInsert,
		ReasonAuthPermanent,
		ReasonPublicIDDivergence,
		ReasonTimeout,
		ReasonSubjectNotAdmissible,
	}
}

// ValidReason reports whether reason is in the closed set.
func ValidReason(reason Reason) bool {
	for _, candidate := range AllReasons() {
		if candidate == reason {
			return true
		}
	}
	return false
}

// Terminal reports whether state admits no further transition. BLOCKED and
// ABANDONED are terminal. FAILED is NOT: PP-6 allows an operator retry back to
// REQUESTED, which is the whole reason ABANDONED is a separate state.
func Terminal(state State) bool {
	next, ok := transitions[state]
	return ok && len(next) == 0
}

// CheckTransition validates one transition. A transition INTO
// FAILED/BLOCKED/ABANDONED must name a reason from the closed set (PP-5); a
// transition into any other state must not, because a reason attached to a
// forward step would be recorded as if something had gone wrong.
func CheckTransition(from, to State, reason Reason) error {
	next, ok := transitions[from]
	if !ok || !ValidState(to) {
		return ErrUnknownState
	}
	permitted := false
	for _, candidate := range next {
		if candidate == to {
			permitted = true
			break
		}
	}
	if !permitted {
		return ErrNotPermitted
	}
	switch to {
	case StateFailed, StateBlocked, StateAbandoned:
		if reason == ReasonNone {
			return ErrReasonRequired
		}
		if !ValidReason(reason) {
			return ErrReasonInvalid
		}
	default:
		if reason != ReasonNone {
			return ErrReasonInvalid
		}
	}
	return nil
}

// RevokesKey reports whether reaching this state MUST revoke the intent's
// keys. Auth performs the revocation; the driver needs the predicate so it
// never reports a reason whose side effect it did not intend.
//
// The REASON is part of the rule, not decoration: FAILED revokes only for
// `timeout`, because PP-6 lets an operator retry any other FAILED intent back
// to REQUESTED and the key has to survive that. A driver that reported
// FAILED(timeout) for a non-deadline failure would destroy keys a retry was
// about to revive.
func RevokesKey(state State, reason Reason) bool {
	switch state {
	case StateBlocked, StateAbandoned:
		return true
	case StateFailed:
		return reason == ReasonTimeout
	default:
		return false
	}
}
