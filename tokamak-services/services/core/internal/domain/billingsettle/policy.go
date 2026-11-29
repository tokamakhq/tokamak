// Package billingsettle is the core-side settlement half of ADR-0002: the
// versioned billability matrix of §9, the money record it produces, the single
// transaction that commits it (AT-17), the fenced finalizer that resolves
// abandoned attempts (§5, §8), and the row-level reconciliation that proves the
// two sides agree.
//
// It is a domain package: ports here, Postgres and HTTP in infra (R1). Nothing
// here imports a database, a handler or the transport.
//
// # Division of labour with the contract projection
//
// services/contract/billingcontract owns the protocol DECISIONS — the AT-28
// money equations, the AT-18 resolution/admission matrix, the AT-23 fence rules,
// the ADR-0001 §6a guard precedence. This package owns the CORE-SIDE state those
// decisions are applied to, plus the one thing the projection deliberately
// cannot express: production money.
//
// THE MONEY TYPE IS THE ONE PLACE THIS PACKAGE DOES NOT DELEGATE, and the reason
// is arithmetic rather than preference. billingcontract.Amount is int64
// micro-USD, chosen so the contract's invariant checks are exact integer
// arithmetic with no third-party decimal dependency. Production storage is
// numeric(24,12), and the figures that reach a settlement are genuinely finer
// than a micro-dollar: billingceiling prices a token line as
// `micro_usd_per_1k × tokens / 1000`, which lands on 1e-9 USD routinely. Pushing
// those through Amount would round every settlement to the nearest micro-dollar
// BEFORE validating it, and the AT-28d equation `customer_charge =
// min(rated, ceiling)` would then fail on values that satisfy it exactly.
//
// So the equations are implemented here over decimal.Decimal, and
// conformance_test.go drives BOTH implementations over one shared case table —
// building the contract's SettlementMoney and this package's Money from the same
// micro-USD figures and asserting they agree on the verdict and on every
// obligation. The projection stays the checkable spec; production stays exact;
// a divergence is a failing test rather than a silent difference between the
// rule and the code.
package billingsettle

import (
	"fmt"
	"sort"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingroute"
)

// ── The billability matrix (ADR-0002 §9, billing plan §4.4) ─────────────────
//
// AT-39's default rule is one sentence: **a customer charge requires durable
// evidence attributable to the serving provider.** Everything below is that
// sentence applied to the outcomes an attempt can actually land on, and the
// asymmetry it produces is deliberate — evidence-free ambiguity and
// failed-fallback costs are PLATFORM loss in v1, never a customer debit.
//
// # Why it is a table and not a switch
//
// AT-40 freezes `settlement_policy_version` on the attempt at admission and
// forbids a matrix change from retroactively re-rating it. A switch statement
// has exactly one version — the one that is deployed — so the moment the rules
// change, every in-flight attempt is settled under rules it was not admitted
// under, silently. A table keyed on the version makes the frozen value MEAN
// something: a settlement looks up the policy the attempt names, and an attempt
// naming a version this build does not carry is refused rather than settled
// under today's rules.
//
// # Why it is per-route
//
// The plan calls it a "versioned per route/provider" matrix. In v1 every
// producer shares one set of rows, and the per-producer layer below is
// deliberately empty rather than absent: the mechanism is what a later version
// needs (an image producer whose partial output is unbillable, say), and a
// mechanism added later would have to be added at the same time as the first
// rule that uses it — which is when it gets the least scrutiny.

// Outcome is the row of the AT-39 table an attempt landed on.
//
// It is the SETTLER'S input, decided by the caller that watched the request
// happen, and it is deliberately not derived from the attempt state: the state
// says how far the machine got, the outcome says what the provider did, and the
// same state carries several outcomes. PROVIDER_ACCEPTED covers a clean success,
// a mid-stream client disconnect and a safety kill, and those three are three
// different rows.
type Outcome string

const (
	// OutcomeProviderSuccess is the ordinary path: the provider served the
	// request and reported usage.
	OutcomeProviderSuccess Outcome = "provider_success"

	// OutcomeProviderRejectedBeforeWork is a refusal the provider issued without
	// generating anything — a 400, an auth failure, a model-not-found. AT-39 row
	// 2: no charge, RELEASE, no loss, because nothing was consumed.
	OutcomeProviderRejectedBeforeWork Outcome = "provider_rejected_before_work"

	// OutcomeLocalPolicyRejection is core refusing AFTER the authorization was
	// obtained but before or instead of consuming anything. Same row as the
	// provider's own pre-work rejection: the hold is released and nobody is
	// charged.
	OutcomeLocalPolicyRejection Outcome = "local_policy_rejection"

	// OutcomeProviderErrorAfterWork is AT-39 row 3: a provider error that
	// provably incurred work, or an accepted-then-failed generation with known
	// prompt usage. The evidenced cost is charged and the remainder released.
	OutcomeProviderErrorAfterWork Outcome = "provider_error_after_work"

	// OutcomeClientDisconnect is AT-39 row 4: partial output, a client cancel, a
	// disconnect or a timeout, with the provider's usage still obtainable. The
	// evidenced cost is charged.
	//
	// It exists as its own row rather than being folded into a success because
	// AT-21 makes settlement independent of client delivery: the customer
	// disconnecting does not make the tokens free, and treating it as a success
	// would lose the reason the generation stopped.
	OutcomeClientDisconnect Outcome = "client_disconnect"

	// OutcomeSafetyKillAfterWork is AT-39 row 8: a moderation or safety stop
	// after the provider did work. Parity with the row above — the prompt side
	// may bill — because the provider charged us for it either way.
	OutcomeSafetyKillAfterWork Outcome = "safety_kill_after_work"

	// OutcomeEvidenceWindowExpired is AT-36: the AT-34 window closed with no
	// evidence. An audited RELEASE, EXPOSURE_ONLY at the full ceiling, the route
	// flagged and the customer unblocked. It is the one place the platform
	// deliberately eats an unknown rather than hold a customer's credit
	// indefinitely, and it is audited precisely because it is discretionary.
	OutcomeEvidenceWindowExpired Outcome = "evidence_window_expired"
)

// AllOutcomes is the closed set, in AT-39 table order, so a table-driven test
// can walk it and a new row cannot be added without appearing here.
func AllOutcomes() []Outcome {
	return []Outcome{
		OutcomeProviderRejectedBeforeWork,
		OutcomeLocalPolicyRejection,
		OutcomeProviderErrorAfterWork,
		OutcomeClientDisconnect,
		OutcomeProviderSuccess,
		OutcomeSafetyKillAfterWork,
		OutcomeEvidenceWindowExpired,
	}
}

// Valid reports whether o is a row this build knows.
func (o Outcome) Valid() bool {
	for _, k := range AllOutcomes() {
		if k == o {
			return true
		}
	}
	return false
}

// Row is one cell-set of the matrix: what an outcome resolves to, and whether it
// may charge.
type Row struct {
	// Resolution is the ADR-0001 operation this outcome produces for a
	// CREDIT_AUTHORIZED attempt. A SHADOW or FREE attempt always produces
	// SHADOW_OBSERVATION regardless (AT-18), which is applied by the settler
	// rather than duplicated into every row here.
	Resolution billingcontract.SettlementResolution

	// Chargeable says whether the row may debit the customer at all. It is a
	// separate field from the resolution because a CAPTURE of zero and a RELEASE
	// are different financial statements: the first says "we charged what the
	// evidence supports and it happened to be nothing", the second says "we
	// charged nothing because nothing was billable".
	Chargeable bool

	// AuditedDiscretionaryLoss marks the row where the platform absorbs an
	// unknown by choice (AT-36). It drives the alert, not the arithmetic.
	AuditedDiscretionaryLoss bool

	// Why is the ADR sentence this row encodes, kept on the row so an operator
	// reading a settlement can see the rule rather than infer it.
	Why string
}

// PolicyVersion identifies one frozen matrix.
type PolicyVersion string

// Policy is one version of the matrix.
type Policy struct {
	Version PolicyVersion

	// rows is the default behaviour, shared by every producer.
	rows map[Outcome]Row

	// perProducer overrides a row for one producer. Empty in v1 — see the package
	// note on why the mechanism exists before its first user.
	perProducer map[billingroute.Producer]map[Outcome]Row
}

// RowFor resolves the matrix cell for one producer and outcome.
//
// An UNKNOWN outcome is an error rather than a default. Both plausible defaults
// are wrong in a way that costs money: defaulting to RELEASE gives away every
// outcome a future version adds, and defaulting to CAPTURE charges for one.
func (p Policy) RowFor(producer billingroute.Producer, outcome Outcome) (Row, error) {
	if over, ok := p.perProducer[producer]; ok {
		if r, ok := over[outcome]; ok {
			return r, nil
		}
	}
	r, ok := p.rows[outcome]
	if !ok {
		return Row{}, fmt.Errorf(
			"billingsettle: settlement policy %s has no row for outcome %q; a settlement whose "+
				"outcome the frozen matrix does not describe is refused rather than resolved "+
				"under a default, because both defaults move money the ADR did not authorise "+
				"(AT-39, AT-40)", p.Version, outcome)
	}
	return r, nil
}

// Outcomes lists the outcomes this policy describes, sorted, for tests and for
// the ops surface.
func (p Policy) Outcomes() []Outcome {
	out := make([]Outcome, 0, len(p.rows))
	for o := range p.rows {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// V1 is the matrix as ADR-0002 §9 states it, and the only version this build
// carries.
//
// It is named after the value billingadmission stamps on every attempt at
// admission, so the frozen string and the rules it selects cannot drift apart.
const V1 PolicyVersion = "bm-v1"

// policies is the registry. A settlement looks up the version the ATTEMPT names,
// never the current one.
var policies = map[PolicyVersion]Policy{
	V1: {
		Version: V1,
		rows: map[Outcome]Row{
			OutcomeProviderRejectedBeforeWork: {
				Resolution: billingcontract.ResolutionRelease,
				Why: "the provider rejected the request before doing work, so nothing was " +
					"consumed and there is nothing to charge for (AT-39 row 2)",
			},
			OutcomeLocalPolicyRejection: {
				Resolution: billingcontract.ResolutionRelease,
				Why: "core refused the request after obtaining the authorization; no provider " +
					"work was consumed (AT-39 row 2)",
			},
			OutcomeProviderErrorAfterWork: {
				Resolution: billingcontract.ResolutionCapture,
				Chargeable: true,
				Why: "the provider failed after provably incurring work, so the evidenced cost " +
					"is charged and the remainder of the hold released (AT-39 row 3)",
			},
			OutcomeClientDisconnect: {
				Resolution: billingcontract.ResolutionCapture,
				Chargeable: true,
				Why: "partial output, a client cancel or a disconnect with the provider's usage " +
					"obtainable: the evidenced cost is charged, because AT-21 makes settlement " +
					"independent of client delivery (AT-39 row 4)",
			},
			OutcomeProviderSuccess: {
				Resolution: billingcontract.ResolutionCapture,
				Chargeable: true,
				Why:        "the provider served the request and reported usage (AT-39 row 5/7)",
			},
			OutcomeSafetyKillAfterWork: {
				Resolution: billingcontract.ResolutionCapture,
				Chargeable: true,
				Why: "a safety or moderation stop after the provider did work; the prompt side " +
					"may bill, at parity with the industry (AT-39 row 8)",
			},
			OutcomeEvidenceWindowExpired: {
				Resolution:               billingcontract.ResolutionRelease,
				AuditedDiscretionaryLoss: true,
				Why: "the AT-34 evidence window closed with nothing to rate: an audited RELEASE " +
					"at EXPOSURE_ONLY unblocks the customer and books the ceiling as exposure " +
					"rather than as a loss nobody evidenced (AT-36)",
			},
		},
		perProducer: map[billingroute.Producer]map[Outcome]Row{},
	},
}

// PolicyFor resolves a frozen version.
//
// AT-40 is the whole reason this can fail: an attempt keeps the version it was
// admitted under forever, and a build that no longer carries that version cannot
// settle it correctly. Refusing is the honest answer — the attempt stays
// unsettled and visible — where settling it under today's rules would silently
// re-rate money against a matrix that never applied to it.
func PolicyFor(v PolicyVersion) (Policy, error) {
	p, ok := policies[v]
	if !ok {
		return Policy{}, fmt.Errorf(
			"billingsettle: no settlement policy %q is compiled into this build; AT-40 freezes "+
				"the version on the attempt at admission, so this attempt must be settled by a "+
				"build that carries it rather than re-rated under the current matrix", v)
	}
	return p, nil
}

// KnownPolicyVersions lists what this build can settle, for the boot log.
func KnownPolicyVersions() []PolicyVersion {
	out := make([]PolicyVersion, 0, len(policies))
	for v := range policies {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
