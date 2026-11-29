package billingcontract

// ── ADR-0001: credit-authorization protocol ─────────────────────────────────
//
// This file projects docs/adr/0001-credit-authorization-protocol.md. Rule ids
// (AZ-n) name the normative statement each declaration encodes.

// AuthorizationState is the lifecycle of one credit authorization, keyed by
// charge_event_id. ADR-0001 §1.
type AuthorizationState string

const (
	// AuthorizationAbsent is the zero value: no row exists for this
	// charge_event_id. It is a real, reachable state of the protocol, not an
	// error — Cancel over it creates a tombstone (AZ-7).
	AuthorizationAbsent AuthorizationState = ""

	// AuthorizationActive holds a grant-allocated reservation. AZ-3.
	AuthorizationActive AuthorizationState = "ACTIVE"

	// AuthorizationStranded is ACTIVE with an alarm attached: the outcome is
	// unknown and the hold deliberately stays. NOT terminal (AZ-1).
	AuthorizationStranded AuthorizationState = "STRANDED"

	// AuthorizationCaptured is terminal; exactly one charge effect exists and
	// customer_charge <= authorized_amount (AZ-I2, AZ-I5).
	AuthorizationCaptured AuthorizationState = "CAPTURED"

	// AuthorizationReleased is terminal; zero charge effects plus one terminal
	// release record carrying a reason and an evidence kind (AZ-I3).
	AuthorizationReleased AuthorizationState = "RELEASED"

	// AuthorizationCancelled is terminal; compensated before any provider
	// contact. May exist as a tombstone with no preceding ACTIVE (AZ-7, AZ-I4).
	AuthorizationCancelled AuthorizationState = "CANCELLED"
)

// AllAuthorizationStates enumerates every state, including the absent one.
func AllAuthorizationStates() []AuthorizationState {
	return []AuthorizationState{
		AuthorizationAbsent,
		AuthorizationActive,
		AuthorizationStranded,
		AuthorizationCaptured,
		AuthorizationReleased,
		AuthorizationCancelled,
	}
}

// IsTerminal reports whether the state may never change again. STRANDED is
// deliberately not terminal — AZ-1 forbids any sweep or report from treating
// it as one.
func (s AuthorizationState) IsTerminal() bool {
	switch s {
	case AuthorizationCaptured, AuthorizationReleased, AuthorizationCancelled:
		return true
	default:
		return false
	}
}

// HoldsReservation reports whether the state keeps grant value reserved
// (AZ-I6). Both ACTIVE and STRANDED do.
func (s AuthorizationState) HoldsReservation() bool {
	return s == AuthorizationActive || s == AuthorizationStranded
}

// AuthorizationOp is one protocol operation. Every operation is keyed on
// charge_event_id, is idempotent, and carries an operation_epoch and an op_id.
// ADR-0001 §2.
type AuthorizationOp string

const (
	OpAuthorize AuthorizationOp = "authorize"
	OpCapture   AuthorizationOp = "capture"
	OpRelease   AuthorizationOp = "release"
	OpCancel    AuthorizationOp = "cancel"
	OpStrand    AuthorizationOp = "strand"
)

// AllAuthorizationOps enumerates the closed operation set. A new operation is
// an ADR change, not an implementation detail.
func AllAuthorizationOps() []AuthorizationOp {
	return []AuthorizationOp{OpAuthorize, OpCapture, OpRelease, OpCancel, OpStrand}
}

// PayloadRelation describes how a retry's semantic core compares to the stored
// one. Comparison is on the semantic core only — never on bytes, and never
// including op_id, transport headers, or timestamps (AZ-12).
type PayloadRelation string

const (
	// PayloadNA means the outcome does not depend on payload comparison,
	// either because nothing is stored yet or because the rule is
	// payload-insensitive (e.g. Authorize over a tombstone, AZ-8).
	PayloadNA PayloadRelation = "n/a"
	// PayloadEqual means the semantic cores match (AZ-12).
	PayloadEqual PayloadRelation = "equal"
	// PayloadDivergent means they differ (AZ-13).
	PayloadDivergent PayloadRelation = "divergent"
)

// ComparePayloads derives the PayloadRelation from two semantic cores rather
// than taking the caller's word for it.
//
// `fields` is the operation's semantic core from AuthorizationIdempotency. Only
// those fields are compared: everything else (op_id, transport headers,
// timestamps) is excluded by AZ-12. A field present in the core but MISSING
// from either map is treated as divergent — an absent field is not a matching
// field, and quietly treating it as one is how a narrow comparison lets a
// different financial statement through.
func ComparePayloads(fields []string, stored, incoming map[string]string) PayloadRelation {
	if stored == nil {
		return PayloadNA
	}
	for _, f := range fields {
		sv, sok := stored[f]
		iv, iok := incoming[f]
		if !sok || !iok || sv != iv {
			return PayloadDivergent
		}
	}
	return PayloadEqual
}

// SemanticCoreFor returns the fields compared for an operation.
func SemanticCoreFor(op AuthorizationOp) []string {
	for _, s := range AuthorizationIdempotency() {
		if s.Op == op {
			return s.SemanticCore
		}
	}
	return nil
}

// AlertLevel is the observability obligation attached to an outcome. It is
// part of the contract because AZ-14/AZ-15 distinguish "return 200 and count
// it" from "return 409 and page".
type AlertLevel string

const (
	AlertNone  AlertLevel = "none"
	AlertCount AlertLevel = "counter"
	AlertWarn  AlertLevel = "alert"
	AlertPage  AlertLevel = "page"
)

// AuthorizationOutcome is what an operation MUST do, not what an
// implementation happens to do.
type AuthorizationOutcome struct {
	// Next is the state after the operation. For refusals it equals the
	// state the operation arrived at — refusals never mutate state.
	Next AuthorizationState
	// HTTPStatus is the status the billing surface MUST answer with.
	HTTPStatus int
	// Code is the stable machine-readable result/error code. Core's client
	// treats these as a typed vocabulary, not as opaque error text.
	Code string
	// Alert is the observability obligation.
	Alert AlertLevel
	// MovesMoney is true only when the operation writes a charge effect.
	MovesMoney bool
	// Rule names the ADR-0001 statement this outcome encodes.
	Rule string
}

// transitionKey indexes the authorization transition table.
type transitionKey struct {
	From    AuthorizationState
	Op      AuthorizationOp
	Payload PayloadRelation
}

// Stable result/error codes. Core's authorization client switches on these.
const (
	CodeAuthorized               = "authorized"
	CodeStoredResult             = "stored_result"
	CodeCaptured                 = "captured"
	CodeReleased                 = "released"
	CodeCancelled                = "cancelled"
	CodeCancelledTombstone       = "cancelled_tombstone"
	CodeStranded                 = "stranded"
	CodeSemanticsConflict        = "authorization_semantics_conflict"
	CodeAuthorizationCancelled   = "authorization_cancelled"
	CodeStrandedNeedsResolution  = "stranded_requires_resolution"
	CodeAlreadyCaptured          = "already_captured"
	CodeAlreadyReleased          = "already_released"
	CodeCaptureConflict          = "capture_conflict"
	CodeReleaseConflict          = "release_conflict"
	CodeCancelOverCapture        = "cancel_over_capture"
	CodeUnknownAuthorization     = "unknown_authorization"
	CodeAlreadyTerminal          = "already_terminal"
	CodeCaptureExceedsAuthorized = "capture_exceeds_authorization"
	CodeOutsideReplayHorizon     = "outside_replay_horizon"
	CodeOperationEpochInvalid    = "operation_epoch_invalid"
	CodeFencedOut                = "fenced_out"
	CodeNotSafelyBillable        = "not_safely_billable"
	// CodeContinueProcessing means "admitted, keep going" — the operation is
	// neither refused nor already applied. Distinct from CodeStoredResult,
	// which asserts a terminal result exists.
	CodeContinueProcessing = "continue_processing"
	// CodeNoncanonicalPayload marks a message whose typed payload is malformed
	// or disagrees with the operation carrying it. Distinct from a payload
	// CONFLICT: the message is not a competing intent, it is not a valid
	// message at all, so answering it with a comparison verdict would name the
	// wrong fault.
	CodeNoncanonicalPayload = "noncanonical_payload"
)

// authorizationTransitions is the complete ADR-0001 transition table. Every
// (state, op) pair is present: an omission would be an undefined protocol
// behaviour, and TestAuthorizationTableIsTotal fails on one.
//
// Entries registered under PayloadNA apply to every payload relation unless a
// more specific entry exists — see TransitionAuthorization.
var authorizationTransitions = map[transitionKey]AuthorizationOutcome{
	// ── From absent (no row) ────────────────────────────────────────────────
	{AuthorizationAbsent, OpAuthorize, PayloadNA}: {
		Next: AuthorizationActive, HTTPStatus: 200, Code: CodeAuthorized,
		Alert: AlertNone, Rule: "AZ-3",
	},
	{AuthorizationAbsent, OpCancel, PayloadNA}: {
		// Cancel with no row atomically creates a terminal tombstone. This is
		// what makes cancel a *complete* compensation for a lost Authorize.
		Next: AuthorizationCancelled, HTTPStatus: 200, Code: CodeCancelledTombstone,
		Alert: AlertNone, Rule: "AZ-7",
	},
	{AuthorizationAbsent, OpCapture, PayloadNA}: {
		Next: AuthorizationAbsent, HTTPStatus: 409, Code: CodeUnknownAuthorization,
		Alert: AlertPage, Rule: "AZ-16",
	},
	{AuthorizationAbsent, OpRelease, PayloadNA}: {
		// Deliberately NOT a tombstone: only Cancel creates one (AZ-16 note).
		Next: AuthorizationAbsent, HTTPStatus: 409, Code: CodeUnknownAuthorization,
		Alert: AlertWarn, Rule: "AZ-16",
	},
	{AuthorizationAbsent, OpStrand, PayloadNA}: {
		Next: AuthorizationAbsent, HTTPStatus: 409, Code: CodeUnknownAuthorization,
		Alert: AlertWarn, Rule: "AZ-16",
	},

	// ── From ACTIVE ─────────────────────────────────────────────────────────
	{AuthorizationActive, OpAuthorize, PayloadEqual}: {
		Next: AuthorizationActive, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationActive, OpAuthorize, PayloadDivergent}: {
		Next: AuthorizationActive, HTTPStatus: 409, Code: CodeSemanticsConflict,
		Alert: AlertWarn, Rule: "AZ-13",
	},
	{AuthorizationActive, OpCapture, PayloadNA}: {
		Next: AuthorizationCaptured, HTTPStatus: 200, Code: CodeCaptured,
		Alert: AlertNone, MovesMoney: true, Rule: "AZ-4",
	},
	{AuthorizationActive, OpRelease, PayloadNA}: {
		Next: AuthorizationReleased, HTTPStatus: 200, Code: CodeReleased,
		Alert: AlertNone, Rule: "AZ-5",
	},
	{AuthorizationActive, OpCancel, PayloadNA}: {
		// Legal only with durable proof of non-contact; core asserts it,
		// billing records it verbatim and cannot verify it (AZ-10).
		Next: AuthorizationCancelled, HTTPStatus: 200, Code: CodeCancelled,
		Alert: AlertNone, Rule: "AZ-10",
	},
	{AuthorizationActive, OpStrand, PayloadNA}: {
		Next: AuthorizationStranded, HTTPStatus: 200, Code: CodeStranded,
		Alert: AlertWarn, Rule: "AZ-1",
	},

	// ── From STRANDED (resolvable, hold retained) ───────────────────────────
	{AuthorizationStranded, OpAuthorize, PayloadEqual}: {
		Next: AuthorizationStranded, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationStranded, OpAuthorize, PayloadDivergent}: {
		Next: AuthorizationStranded, HTTPStatus: 409, Code: CodeSemanticsConflict,
		Alert: AlertWarn, Rule: "AZ-13",
	},
	{AuthorizationStranded, OpCapture, PayloadNA}: {
		Next: AuthorizationCaptured, HTTPStatus: 200, Code: CodeCaptured,
		Alert: AlertNone, MovesMoney: true, Rule: "AZ-24",
	},
	{AuthorizationStranded, OpRelease, PayloadNA}: {
		// Audited, evidence-policy-backed. At evidence-window expiry this is
		// the audited RELEASE with loss_kind = EXPOSURE_ONLY (AZ-25).
		Next: AuthorizationReleased, HTTPStatus: 200, Code: CodeReleased,
		Alert: AlertWarn, Rule: "AZ-25",
	},
	{AuthorizationStranded, OpCancel, PayloadNA}: {
		// The enforcement point for "deadline expiry is operational, never
		// financial": a stranded hold cannot be cancelled away.
		Next: AuthorizationStranded, HTTPStatus: 409, Code: CodeStrandedNeedsResolution,
		Alert: AlertWarn, Rule: "AZ-9",
	},
	{AuthorizationStranded, OpStrand, PayloadNA}: {
		Next: AuthorizationStranded, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},

	// ── From CAPTURED (terminal, money moved) ───────────────────────────────
	{AuthorizationCaptured, OpAuthorize, PayloadEqual}: {
		Next: AuthorizationCaptured, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationCaptured, OpAuthorize, PayloadDivergent}: {
		Next: AuthorizationCaptured, HTTPStatus: 409, Code: CodeSemanticsConflict,
		Alert: AlertWarn, Rule: "AZ-13",
	},
	{AuthorizationCaptured, OpCapture, PayloadEqual}: {
		Next: AuthorizationCaptured, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationCaptured, OpCapture, PayloadDivergent}: {
		// First terminal result stands; the divergent retry never wins.
		Next: AuthorizationCaptured, HTTPStatus: 409, Code: CodeCaptureConflict,
		Alert: AlertPage, Rule: "AZ-15",
	},
	{AuthorizationCaptured, OpRelease, PayloadNA}: {
		Next: AuthorizationCaptured, HTTPStatus: 409, Code: CodeAlreadyCaptured,
		Alert: AlertPage, Rule: "AZ-15",
	},
	{AuthorizationCaptured, OpCancel, PayloadNA}: {
		Next: AuthorizationCaptured, HTTPStatus: 409, Code: CodeCancelOverCapture,
		Alert: AlertPage, Rule: "AZ-15",
	},
	{AuthorizationCaptured, OpStrand, PayloadNA}: {
		Next: AuthorizationCaptured, HTTPStatus: 409, Code: CodeAlreadyTerminal,
		Alert: AlertWarn, Rule: "AZ-15",
	},

	// ── From RELEASED (terminal, no money moved) ────────────────────────────
	{AuthorizationReleased, OpAuthorize, PayloadEqual}: {
		Next: AuthorizationReleased, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationReleased, OpAuthorize, PayloadDivergent}: {
		Next: AuthorizationReleased, HTTPStatus: 409, Code: CodeSemanticsConflict,
		Alert: AlertWarn, Rule: "AZ-13",
	},
	{AuthorizationReleased, OpCapture, PayloadNA}: {
		// Money-divergent: one writer resolved to no charge, another to a
		// charge. Late upward evidence is platform loss, never a new debit
		// (AZ-26) — and the divergence itself is a settlement bug, so page
		// (AZ-15).
		Next: AuthorizationReleased, HTTPStatus: 409, Code: CodeAlreadyReleased,
		Alert: AlertPage, Rule: "AZ-15/AZ-26",
	},
	{AuthorizationReleased, OpRelease, PayloadEqual}: {
		Next: AuthorizationReleased, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationReleased, OpRelease, PayloadDivergent}: {
		Next: AuthorizationReleased, HTTPStatus: 409, Code: CodeReleaseConflict,
		Alert: AlertWarn, Rule: "AZ-13",
	},
	{AuthorizationReleased, OpCancel, PayloadNA}: {
		// Money-equivalent terminal mismatch: truthful state, 200, counter.
		Next: AuthorizationReleased, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertCount, Rule: "AZ-14",
	},
	{AuthorizationReleased, OpStrand, PayloadNA}: {
		Next: AuthorizationReleased, HTTPStatus: 409, Code: CodeAlreadyTerminal,
		Alert: AlertWarn, Rule: "AZ-15",
	},

	// ── From CANCELLED (terminal, possibly a tombstone) ─────────────────────
	{AuthorizationCancelled, OpAuthorize, PayloadNA}: {
		// Payload-insensitive: authorize NEVER resurrects a cancelled row.
		// Core must not dispatch and must answer the client 503 (AZ-8, AZ-30).
		Next: AuthorizationCancelled, HTTPStatus: 409, Code: CodeAuthorizationCancelled,
		Alert: AlertWarn, Rule: "AZ-8",
	},
	{AuthorizationCancelled, OpCapture, PayloadNA}: {
		// Core dispatched after compensating: a coordinator bug, page.
		Next: AuthorizationCancelled, HTTPStatus: 409, Code: CodeAuthorizationCancelled,
		Alert: AlertPage, Rule: "AZ-15",
	},
	{AuthorizationCancelled, OpRelease, PayloadNA}: {
		// Money-equivalent, so 200 with the truthful state stops the retry
		// loop. But a Release means core settled an attempt whose
		// authorization it had already compensated as provably-not-contacted,
		// which contradicts the non_contact_proof recorded on the tombstone:
		// one of the two assertions is false. Page (AZ-14a).
		Next: AuthorizationCancelled, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertPage, Rule: "AZ-14a",
	},
	{AuthorizationCancelled, OpCancel, PayloadNA}: {
		Next: AuthorizationCancelled, HTTPStatus: 200, Code: CodeStoredResult,
		Alert: AlertNone, Rule: "AZ-12",
	},
	{AuthorizationCancelled, OpStrand, PayloadNA}: {
		Next: AuthorizationCancelled, HTTPStatus: 409, Code: CodeAlreadyTerminal,
		Alert: AlertWarn, Rule: "AZ-15",
	},
}

// TransitionAuthorization resolves one protocol step.
//
// Lookup order, and why it is this order:
//
//  1. the exact (state, op, payload) entry;
//  2. the payload-insensitive (PayloadNA) entry — the rule does not depend on
//     comparison, e.g. Authorize over a tombstone (AZ-8);
//  3. the PayloadDivergent entry.
//
// Step 3 is the fail-closed rule: when a state *does* carry a stored payload
// but the caller could not establish equality, "unknown" MUST resolve to the
// conservative outcome. Treating an unestablished comparison as equality would
// let a divergent retry return the stored result and silently pick a winner
// between two different intents, which AZ-13 forbids.
//
// The second return value is false only if the table is incomplete, which
// TestAuthorizationTableIsTotal makes impossible to ship.
func TransitionAuthorization(from AuthorizationState, op AuthorizationOp, payload PayloadRelation) (AuthorizationOutcome, bool) {
	for _, rel := range []PayloadRelation{payload, PayloadNA, PayloadDivergent} {
		if out, ok := authorizationTransitions[transitionKey{from, op, rel}]; ok {
			return out, true
		}
	}
	return AuthorizationOutcome{}, false
}

// The amount guard used to have a second, weaker home here: a `ValidateCapture`
// helper that checked only `0 <= customer_charge <= authorized_amount`. It is
// deleted rather than kept, because it was exactly the second incomplete source
// of truth AZ-20e exists to eliminate.
//
// It ignored `rated_actual` entirely, so it could not see an UNDER-charge, a
// loss misclassification, or an unbounded estimate — every equation AT-28d adds
// on top of `charge <= ceiling`. It had no production caller; the money guard is
// SettlementMoney.ValidateWithObligations, reached at step 7 of ResolveOperation
// below, and its coverage is asserted by TestCaptureCeilingIsTheOnlyMoneyGuard.
// Keeping a laxer copy alive next to the real one is how a caller ends up
// validating money against the weaker of two answers.

// ── Validation precedence (ADR-0001 §7) ─────────────────────────────────────

// RowPresence is what billing durably holds for a charge_event_id when an
// operation arrives. It is a distinct input from the state itself because the
// replay horizon guards *row creation* only (AZ-18/AZ-19), so "would this
// operation create new state?" cannot be answered from the state alone.
type RowPresence string

const (
	// RowAbsent: no row. Authorize and Cancel would CREATE state here.
	RowAbsent RowPresence = "absent"
	// RowLive: a row exists in ACTIVE or STRANDED. No creation occurs.
	RowLive RowPresence = "live"
	// RowTerminal: a row exists in a terminal state. No creation occurs, and
	// the stored result is returned regardless of epoch (AZ-19).
	RowTerminal RowPresence = "terminal"
)

// PresenceOf projects a state onto its row presence.
func PresenceOf(s AuthorizationState) RowPresence {
	switch {
	case s == AuthorizationAbsent:
		return RowAbsent
	case s.IsTerminal():
		return RowTerminal
	default:
		return RowLive
	}
}

// OperationRequest is everything the guards read, so precedence can be
// evaluated as one pure function rather than as scattered early returns whose
// order is an accident of the code.
type OperationRequest struct {
	From AuthorizationState
	Op   AuthorizationOp

	// StoredResolution and IncomingResolution are the typed payloads for the
	// two resolution operations. Both the semantic core AND the money record
	// are derived from them (AZ-20e), so equality and money validation can
	// never see contradictory inputs.
	//
	// StoredResolution nil means nothing is stored yet.
	StoredResolution   *ResolutionPayload
	IncomingResolution *ResolutionPayload

	// StoredCore and IncomingCore carry the semantic core for the NON-resolution
	// operations (Authorize; Cancel and Strand have empty cores). The relation
	// between them is DERIVED by the resolver via ComparePayloads — callers
	// cannot assert PayloadEqual themselves (AZ-20c). A caller able to declare
	// its own retry "equal" could bypass AZ-13 entirely, which is the whole
	// point of comparing.
	StoredCore   map[string]string
	IncomingCore map[string]string

	// AgeSeconds is now - operation_epoch. Negative means a future epoch.
	AgeSeconds       int64
	HorizonSeconds   int64
	ClockSkewSeconds int64

	// FenceToken is the token the resolution carries; HighestFenceSeen is the
	// highest billing has ever recorded for this charge_event_id. Zero on both
	// means fencing does not apply (Authorize, Cancel, Strand).
	FenceToken       int64
	HighestFenceSeen int64
}

// cores returns the stored and incoming semantic cores, derived from the typed
// resolution payload for the resolution operations and read from the generic
// maps otherwise.
func (r OperationRequest) cores() (stored, incoming map[string]string) {
	if isFencedOp(r.Op) {
		if r.StoredResolution != nil {
			stored = r.StoredResolution.SemanticCore()
		}
		if r.IncomingResolution != nil {
			incoming = r.IncomingResolution.SemanticCore()
		}
		return stored, incoming
	}
	return r.StoredCore, r.IncomingCore
}

// PayloadRelationOf derives the request's payload relation. Exposed so a
// caller can observe what the resolver concluded, never so it can override it.
func (r OperationRequest) PayloadRelationOf() PayloadRelation {
	stored, incoming := r.cores()
	return ComparePayloads(SemanticCoreFor(r.Op), stored, incoming)
}

// Money is the money record the operation asserts, derived from the same typed
// payload the semantic core comes from (AZ-20e).
func (r OperationRequest) Money() SettlementMoney {
	if r.IncomingResolution == nil {
		return SettlementMoney{}
	}
	return r.IncomingResolution.Money
}

// ResolvedOperation is the outcome plus the guard that decided it.
type ResolvedOperation struct {
	AuthorizationOutcome
	// DecidedBy names the precedence step that produced the outcome.
	DecidedBy string
	// Payload is the relation the resolver derived, recorded so an audit can
	// see what was compared.
	Payload PayloadRelation
	// CacheControlNoStore is true whenever the response must not be cached —
	// mandatory on the replay-horizon refusal, because a cached 410 would
	// poison a later legitimate operation reusing an intermediary.
	CacheControlNoStore bool
	// Obligations the caller MUST discharge. They are returned as data rather
	// than left to a predicate the caller may forget to call (AZ-29a).
	Obligations SettlementObligations
	// HighestFenceAfter is the value billing MUST durably record as the new
	// highest-seen fence for this charge_event_id.
	//
	// It advances on EVERY fenced operation against an existing row —
	// including one refused by terminal-state precedence (AZ-22d). A higher
	// fence that arrives and is rejected because the row already settled still
	// proves that a later finalizer generation existed, so forgetting to
	// record it would let an INTERMEDIATE fence arrive afterwards and be
	// wrongly accepted as current.
	HighestFenceAfter int64
}

// Precedence step names, in evaluation order.
const (
	StepEpochSanity   = "1_operation_epoch_sanity"
	StepCanonicality  = "1b_payload_canonicality"
	StepStoredResult  = "2_stored_terminal_result"
	StepUnknownRow    = "3_unknown_authorization"
	StepReplayHorizon = "4_replay_horizon"
	StepFence         = "5_fence_precedence"
	StepTransition    = "6_state_transition"
	StepAmountGuard   = "7_amount_guard"
)

// ResolveOperation applies every guard in the one normative order (ADR-0001
// §7). Encoding the order as data rather than as control flow is the point:
// two of these guards can both fire on the same request, and which one answers
// changes what the caller does next.
//
// Order, and why each step sits where it does:
//
//  1. epoch sanity — a far-future epoch is an indefinite replay licence, so it
//     is rejected before anything reads state.
//  2. stored terminal result — AZ-19. A terminal row answers with its stored
//     result regardless of epoch, or disaster replay would 410 on operations
//     that already settled. Only an EQUAL payload short-circuits here;
//     divergence falls through to the transition table so it can 409.
//  3. unknown_authorization — AZ-16. Capture/Release/Strand never create a
//     row, so when none exists they are refused here. This step precedes the
//     replay horizon deliberately: the horizon guards creation, and these
//     operations attempt none, so a stale Capture must read
//     `unknown_authorization` (a settlement bug) rather than
//     `outside_replay_horizon` (a retention artefact).
//  4. replay horizon — AZ-18. Reached only by Authorize and Cancel against an
//     absent row, i.e. exactly the operations that would create state.
//  5. fence precedence — AZ-22, and it precedes payload comparison (AZ-12).
//     A lower-fenced writer has no authority to assert anything, so its
//     "equal" payload is coincidental. Because every redelivery carries the
//     stored envelope's own fence (ADR-0002 AT-19), a lower fence can only
//     come from a genuinely fenced-out writer, which is worth surfacing
//     rather than absorbing as a no-op.
//  6. the state × operation × payload transition table.
//  7. the amount guard, last, because it is meaningful only once the
//     transition is known to be legal.
func ResolveOperation(r OperationRequest) ResolvedOperation {
	presence := PresenceOf(r.From)
	rel := r.PayloadRelationOf()

	// The new highest-seen fence. It advances on every fenced operation
	// against an existing row, whatever the outcome (AZ-22d).
	highestAfter := r.HighestFenceSeen
	if isFencedOp(r.Op) && presence != RowAbsent && r.FenceToken > highestAfter {
		highestAfter = r.FenceToken
	}

	wrap := func(out AuthorizationOutcome, step string) ResolvedOperation {
		return ResolvedOperation{
			AuthorizationOutcome: out,
			DecidedBy:            step,
			Payload:              rel,
			HighestFenceAfter:    highestAfter,
		}
	}

	// 1. epoch sanity.
	if r.AgeSeconds < -r.ClockSkewSeconds {
		out := wrap(AuthorizationOutcome{
			Next: r.From, HTTPStatus: 422, Code: CodeOperationEpochInvalid,
			Alert: AlertWarn, Rule: "AZ-20",
		}, StepEpochSanity)
		out.CacheControlNoStore = true
		// A rejected-as-invalid epoch is not evidence of a finalizer
		// generation, so it must not advance the fence.
		out.HighestFenceAfter = r.HighestFenceSeen
		return out
	}

	// 1b. payload canonicality, BEFORE the stored-result short-circuit and
	// before the transition table (AZ-20h).
	//
	// This ordering is load-bearing. With canonicality after the stored-result
	// step, a Release carrying a CAPTURE payload whose other fields happened to
	// match a stored capture compared EQUAL and was answered `200 stored` — a
	// message asserting the opposite financial outcome, acknowledged as an
	// already-applied duplicate. Epoch sanity still precedes it (a far-future
	// epoch is rejected before anything is parsed) and fence precedence still
	// precedes the transition table, so neither of those relative orders moves.
	if isFencedOp(r.Op) {
		if r.IncomingResolution == nil {
			out := wrap(AuthorizationOutcome{
				Next: r.From, HTTPStatus: 422, Code: CodeNoncanonicalPayload,
				Alert: AlertPage, Rule: "AZ-20f: a resolution must carry its typed payload",
			}, StepCanonicality)
			return out
		}
		if problem, ok := r.IncomingResolution.ValidateShape(r.Op); !ok {
			return wrap(AuthorizationOutcome{
				Next: r.From, HTTPStatus: 422, Code: CodeNoncanonicalPayload,
				Alert: AlertPage, Rule: "AZ-20f: " + problem,
			}, StepCanonicality)
		}
	}

	// 2. stored terminal result, epoch-exempt (AZ-19).
	if presence == RowTerminal && rel == PayloadEqual && !fencedOut(r) {
		if out, ok := TransitionAuthorization(r.From, r.Op, PayloadEqual); ok && out.HTTPStatus < 400 {
			return wrap(out, StepStoredResult)
		}
	}

	// 3. unknown_authorization for the operations that never create a row.
	if presence == RowAbsent && r.Op != OpAuthorize && r.Op != OpCancel {
		out, _ := TransitionAuthorization(AuthorizationAbsent, r.Op, PayloadNA)
		return wrap(out, StepUnknownRow)
	}

	// 4. replay horizon — creation only.
	if presence == RowAbsent && r.AgeSeconds > r.HorizonSeconds {
		out := wrap(AuthorizationOutcome{
			Next: r.From, HTTPStatus: 410, Code: CodeOutsideReplayHorizon,
			Alert: AlertWarn, Rule: "AZ-18",
		}, StepReplayHorizon)
		out.CacheControlNoStore = true
		return out
	}

	// 5. fence precedence, before payload comparison.
	if fencedOut(r) {
		return wrap(AuthorizationOutcome{
			Next: r.From, HTTPStatus: 409, Code: CodeFencedOut,
			Alert: AlertPage, Rule: "AZ-22",
		}, StepFence)
	}

	// 6. the transition table.
	out, ok := TransitionAuthorization(r.From, r.Op, rel)
	if !ok {
		return wrap(AuthorizationOutcome{
			Next: r.From, HTTPStatus: 409, Code: CodeAlreadyTerminal,
			Alert: AlertPage, Rule: "AZ-I1",
		}, StepTransition)
	}
	if out.HTTPStatus >= 400 || !isFencedOp(r.Op) {
		return wrap(out, StepTransition)
	}

	// 7. the money guard. BOTH resolutions go through it: a Release asserts a
	// money record too (rated cost, loss classification, exposure bound), and
	// skipping it let a release declare an unclassified provider cost or a
	// non-zero customer charge and be accepted (AZ-28i).
	res := wrap(out, StepTransition)
	resolution := ResolutionCapture
	if r.Op == OpRelease {
		resolution = ResolutionRelease
	}

	// Canonicality was already established at step 1b.
	problem, obligations, valid := r.Money().ValidateWithObligations(resolution)
	// The obligations are preserved on BOTH paths. A capped capture still owes
	// its breaker trip even when the record is malformed, and — the defect this
	// replaces — an under-ceiling formatting error owes nothing, where
	// unconditionally installing the trip would have failed every subsequent
	// ENFORCED admission on the route for a non-pricing reason (AT-28f).
	res.Obligations = obligations
	if !valid {
		// The refusal code is a TYPED VOCABULARY the core-side client branches
		// on, so it has to name the operation that actually failed. AZ-28's
		// ceiling code is keyed on the fault rather than the operation — a
		// charge above the ceiling is `capture_exceeds_authorization` whichever
		// resolution asserted it — but everything else is a conflict, and an
		// unconditional `capture_conflict` answered a malformed RELEASE with the
		// name of an operation it never performed. `release_conflict` exists for
		// exactly this and is already what the RELEASED × divergent cell uses.
		code := CodeCaptureConflict
		switch {
		case r.Money().CustomerCharge > r.Money().AuthorizedAmount:
			code = CodeCaptureExceedsAuthorized
		case r.Op == OpRelease:
			code = CodeReleaseConflict
		}
		res.AuthorizationOutcome = AuthorizationOutcome{
			Next: r.From, HTTPStatus: 409, Code: code,
			Alert: AlertPage, Rule: "AZ-28: " + problem,
		}
		res.DecidedBy = StepAmountGuard
		return res
	}
	return res
}

// isFencedOp reports whether the operation carries a fence token at all. Only
// the two resolutions do; Authorize, Cancel and Strand are unfenced because
// AT-19 puts the token on the resolution.
func isFencedOp(op AuthorizationOp) bool {
	return op == OpCapture || op == OpRelease
}

// fencedOut reports whether the request carries a lower fence than billing has
// already recorded (AZ-22a).
func fencedOut(r OperationRequest) bool {
	if !isFencedOp(r.Op) {
		return false
	}
	return r.FenceToken < r.HighestFenceSeen
}

// ── Idempotency keys (ADR-0001 §6) ──────────────────────────────────────────

// IdempotencyKind names the storage that enforces an operation's idempotency.
type IdempotencyKind string

const (
	// IdempotencyRowPK: the charge_event_id primary key itself.
	IdempotencyRowPK IdempotencyKind = "row_primary_key"
	// IdempotencyTerminalState: terminal state plus the stored payload.
	IdempotencyTerminalState IdempotencyKind = "terminal_state_and_payload"
	// IdempotencyStateFlag: the presence of a non-terminal marker state.
	IdempotencyStateFlag IdempotencyKind = "state_flag"
	// IdempotencyEffectUnique: UNIQUE(effect_type, source_id) on
	// ledger_effects (AZ-6 table row, LG-7).
	IdempotencyEffectUnique IdempotencyKind = "effect_type_source_id_unique"
)

// IdempotencySpec records, per operation, what enforces idempotency and which
// fields form the semantic core compared on retry (AZ-12, AZ-13).
type IdempotencySpec struct {
	Op           AuthorizationOp
	Key          string
	EnforcedBy   IdempotencyKind
	SemanticCore []string
}

// AuthorizationIdempotency is the ADR-0001 §6 table as data.
//
// The semantic cores are deliberately WIDE. A narrow core silently accepts a
// retry that differs in a field the core omits, and every omitted field here
// would change what is recorded against a customer's money: a different
// currency, a different pricing or settlement-policy version, or a different
// loss classification is a different financial statement even when the charged
// amount happens to match. Anything excluded from a core is a field the
// protocol promises not to notice.
func AuthorizationIdempotency() []IdempotencySpec {
	// The four money fields plus every version and attribution field appear in
	// BOTH resolution cores. The two resolutions carry the SAME envelope shape
	// (ADR-0002 AT-19), so anything present for one and absent for the other
	// would be a field the protocol notices on a CAPTURE and ignores on a
	// RELEASE — an asymmetry with no justification.
	resolutionCore := []string{
		// The resolution KIND is compared (AZ-20g): otherwise a Release bearing
		// a Capture payload with otherwise-matching fields is "equal".
		"resolution",
		"execution_id", "client_request_id", "currency",
		"rated_actual", "customer_charge", "authorized_amount",
		"pricing_version", "settlement_policy_version",
		"loss_kind", "loss_amount", "loss_estimate", "exposure_bound",
		"release_reason",
		// The evidence facts are compared too (AT-28l): two resolutions that
		// agree on every amount but disagree about whether a rated figure
		// EXISTS are asserting different things about the same interaction, and
		// the loss classification each supports is different.
		"evidence_kind", "rated_actual_known",
	}
	return []IdempotencySpec{
		{OpAuthorize, "charge_event_id", IdempotencyRowPK,
			[]string{"billing_subject_id", "max_amount", "currency", "pricing_version"}},
		{OpCapture, "charge_event_id + 'capture'", IdempotencyTerminalState,
			resolutionCore},
		{OpRelease, "charge_event_id + 'release'", IdempotencyTerminalState,
			resolutionCore},
		{OpCancel, "charge_event_id + 'cancel'", IdempotencyTerminalState,
			[]string{}},
		{OpStrand, "charge_event_id + 'strand'", IdempotencyStateFlag,
			[]string{}},
	}
}

// NonSemanticField names a field that travels on the wire but is deliberately
// EXCLUDED from every semantic core, with the reason. AZ-20d requires the
// exclusion list to be explicit: an unlisted field that is also absent from
// every core is indistinguishable from an oversight.
type NonSemanticField struct {
	Field  string
	Reason string
}

// NonSemanticFields is the closed exclusion list.
func NonSemanticFields() []NonSemanticField {
	return []NonSemanticField{
		{"op_id", "per-attempt transport identity; a retry is a NEW op_id of the SAME operation, so comparing it would make every retry divergent"},
		{"operation_epoch", "the creation instant is evaluated by the replay-horizon guard (AZ-18) before comparison, and a redelivery legitimately carries the original epoch"},
		{"fence_token", "evaluated by fence precedence (AZ-22a) BEFORE comparison, so folding it into equality would conflate an authority failure with a payload difference"},
		{"received_at", "receiver-side clock, not part of the sender's assertion"},
		{"occurred_at", "informational timestamp; the money assertion is carried by the amounts and versions, and clock skew between core replicas must not make an identical resolution look divergent"},
		{"trace_id", "observability correlation only"},
		{"idempotency_header", "transport-level retry hint, not a financial field"},
		{"deadline_at", "informational only: AZ-23 gives expiry no financial meaning and billing has no timer that releases a hold, so two authorizations differing only in deadline assert the SAME money. Listed rather than left out, because AZ-20d makes an unlisted field that is also absent from every core indistinguishable from an oversight"},
	}
}

// IsDeclaredNonSemantic reports whether a field is on the exclusion list.
func IsDeclaredNonSemantic(field string) bool {
	for _, f := range NonSemanticFields() {
		if f.Field == field {
			return true
		}
	}
	return false
}

// ── Replay horizon (ADR-0001 §5) ────────────────────────────────────────────

// ReplayDecision is the horizon check's verdict.
type ReplayDecision struct {
	Admit      bool
	HTTPStatus int
	Code       string
	Rule       string
	// CacheControlNoStore is mandatory on a refusal: a cached 410 keyed on the
	// request would poison a later legitimate operation that reaches billing
	// through the same intermediary.
	CacheControlNoStore bool
}

// CheckReplayHorizon decides whether an operation may create new state.
//
// The horizon guards ROW CREATION only, so it takes the row's presence rather
// than a "has a stored result" boolean:
//
//   - RowTerminal — return the stored result regardless of epoch (AZ-19).
//     Inverting this breaks disaster replay: a re-driven month-old outbox
//     would 410 on operations that already settled, and reconciliation would
//     report drift that does not exist.
//   - RowLive — an ACTIVE or STRANDED row already exists, so no creation is
//     attempted and the horizon does not apply. A stale Capture against a
//     live hold must be allowed to settle it; refusing would leave the hold
//     stranded forever for a retention reason.
//   - RowAbsent — this is the only case the horizon guards.
//
// ageSeconds is now - operation_epoch; it is negative for a future epoch.
func CheckReplayHorizon(ageSeconds, horizonSeconds, clockSkewSeconds int64, presence RowPresence) ReplayDecision {
	if ageSeconds < -clockSkewSeconds {
		return ReplayDecision{
			HTTPStatus: 422, Code: CodeOperationEpochInvalid, Rule: "AZ-20",
			CacheControlNoStore: true,
		}
	}
	switch presence {
	case RowTerminal:
		// A terminal row HAS a stored result, so the horizon is bypassed by
		// returning it (AZ-19).
		return ReplayDecision{Admit: true, HTTPStatus: 200, Code: CodeStoredResult, Rule: "AZ-19"}
	case RowLive:
		// A live row has NO stored result — it is ACTIVE or STRANDED and still
		// awaiting resolution — so the operation must be admitted to CONTINUE
		// PROCESSING, not answered with a result that does not exist.
		// Returning CodeStoredResult here would tell the caller its operation
		// had already been applied, so a stale-but-valid Capture would be
		// acknowledged without ever settling the hold, stranding it forever
		// while every party believed it was resolved (AZ-18a).
		return ReplayDecision{Admit: true, HTTPStatus: 200, Code: CodeContinueProcessing, Rule: "AZ-18a"}
	case RowAbsent:
		// no stored row: fall through to the horizon check
	}
	if ageSeconds > horizonSeconds {
		return ReplayDecision{
			HTTPStatus: 410, Code: CodeOutsideReplayHorizon, Rule: "AZ-18",
			CacheControlNoStore: true,
		}
	}
	return ReplayDecision{Admit: true, HTTPStatus: 200, Code: CodeAuthorized, Rule: "AZ-18"}
}

// RetentionPolicy holds the retention windows whose ordering is a protocol
// invariant rather than a tuning choice (AZ-11, AZ-I10).
type RetentionPolicy struct {
	ReplayHorizonSeconds     int64
	TombstoneRetentionSecond int64
	ClientRetryBudgetSeconds int64
	DispatcherRetentionSec   int64
	DisasterReplayWindowSec  int64
}

// Validate enforces AZ-11/AZ-I10. A configuration that violates it MUST be
// rejected at boot: reaping a tombstone while its charge_event_id is still
// inside the replay horizon lets a delayed Authorize create a NEW
// authorization over an already-compensated operation.
func (p RetentionPolicy) Validate() (problem string, ok bool) {
	for _, c := range []struct {
		name string
		v    int64
	}{
		{"replay_horizon", p.ReplayHorizonSeconds},
		{"tombstone_retention", p.TombstoneRetentionSecond},
		{"client_retry_budget", p.ClientRetryBudgetSeconds},
		{"dispatcher_retention", p.DispatcherRetentionSec},
		{"disaster_replay_window", p.DisasterReplayWindowSec},
	} {
		// A negative or zero window is not a lenient setting, it is an
		// inverted one: a non-positive replay horizon rejects every operation
		// and a non-positive retention reaps every tombstone immediately.
		if c.v <= 0 {
			return c.name + " must be positive (AZ-11)", false
		}
	}
	if p.TombstoneRetentionSecond < p.ReplayHorizonSeconds {
		return "tombstone_retention < replay_horizon (AZ-11): a reaped tombstone inside the horizon lets a delayed authorize resurrect a compensated operation", false
	}
	for _, c := range []struct {
		name string
		v    int64
	}{
		{"client_retry_budget", p.ClientRetryBudgetSeconds},
		{"dispatcher_retention", p.DispatcherRetentionSec},
		{"disaster_replay_window", p.DisasterReplayWindowSec},
	} {
		if p.TombstoneRetentionSecond < c.v {
			return "tombstone_retention < " + c.name + " (AZ-11)", false
		}
	}
	return "", true
}

// ── Status leases for FREE_STATUS_APPROVED (ADR-0001 §10) ───────────────────

// SubjectStatus is the admission-relevant projection billing leases out.
type SubjectStatus string

const (
	SubjectStatusOK      SubjectStatus = "OK"
	SubjectStatusFrozen  SubjectStatus = "FROZEN"
	SubjectStatusInDebt  SubjectStatus = "IN_DEBT"
	SubjectStatusUnknown SubjectStatus = "UNKNOWN"
)

// StatusLease is an advisory read with a hard expiry and a freeze epoch. It is
// never a hold: it reserves nothing, appears in no `reserved` total, and is
// not capturable (AZ-36).
type StatusLease struct {
	LeaseID          string
	BillingSubjectID string
	Status           SubjectStatus
	FreezeEpoch      int64
	IssuedAtUnix     int64
	NotAfterUnix     int64
}

// LeaseAdmits reports whether core may admit a FREE_STATUS_APPROVED attempt on
// this lease (AZ-33). Unknown status is never "probably fine": a false return
// means 503, not a free admission.
func (l StatusLease) LeaseAdmits(nowUnix int64, observedFreezeEpoch int64) bool {
	if l.Status != SubjectStatusOK {
		return false
	}
	if nowUnix >= l.NotAfterUnix {
		return false
	}
	return l.FreezeEpoch >= observedFreezeEpoch
}

// ValidateLeaseBound enforces AZ-35: a lease may not outlive the
// freeze-propagation bound, nor the activation-cache valid_until bound of the
// plan's §4.8. A longer-lived lease reintroduces the stale-SHADOW hazard that
// two-phase activation exists to close.
func (l StatusLease) ValidateLeaseBound(freezePropagationBoundSec, activationCacheBoundSec int64) (problem string, ok bool) {
	span := l.NotAfterUnix - l.IssuedAtUnix
	if span <= 0 {
		return "lease not_after must be after issued_at", false
	}
	if span > freezePropagationBoundSec {
		return "lease lifetime exceeds freeze propagation bound (AZ-35)", false
	}
	if span > activationCacheBoundSec {
		return "lease lifetime exceeds activation cache valid_until bound (AZ-35)", false
	}
	return "", true
}

// ── Admission refusal vocabulary (ADR-0001 §9) ──────────────────────────────

// AdmissionRefusal is one row of the differentiated-failure table. The four
// dialects share one envelope shape; only the code and status differ (AZ-30).
type AdmissionRefusal struct {
	Condition  string
	HTTPStatus int
	Code       string
	RetryAfter bool
	Rule       string
}

// AdmissionRefusals is the ADR-0001 §9 table as data. The distinction that
// matters most: 503 for unavailability, never 402 (AZ-31) — telling a funded
// customer to buy credits because billing was unreachable is an accuracy
// failure, not a UX nit.
func AdmissionRefusals() []AdmissionRefusal {
	return []AdmissionRefusal{
		{"confirmed insufficient available credit, or outstanding_debt > 0", 402, "insufficient_credit", false, "AZ-30"},
		{"wallet frozen (dispute)", 403, "billing_frozen", false, "AZ-30"},
		{"billing unreachable / activation state unknown / status lease expired", 503, "billing_unavailable", true, "AZ-31"},
		{"request shape not safely billable", 422, CodeNotSafelyBillable, false, "AZ-27"},
		{"authorize refused over a cancellation tombstone", 503, "billing_unavailable", true, "AZ-8"},
		{"principal provisioning incomplete", 503, "principal_provisioning", true, "A0 PP-2"},
	}
}
