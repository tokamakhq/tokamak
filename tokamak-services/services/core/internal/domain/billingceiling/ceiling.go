// Package billingceiling computes the bounded max_amount every credit
// authorization is given (ADR-0001 AZ-27), from the price catalog and the shape
// of one request.
//
// THE CEILING IS A RISK BOUND, NOT A PRICE. Nothing here estimates what the
// request will cost; it computes the largest amount the request could lawfully
// cost, so that a hold for that amount cannot be exceeded by the settlement. The
// two failure directions are not symmetric, which is why every decision below
// errs the same way:
//
//   - A ceiling that is too LOW is a money leak on every request. AT-28d caps the
//     customer debit at the authorized amount and books the excess as platform
//     loss, and AZ-29 then trips the circuit breaker and takes the route offline.
//     So a systematically low ceiling does not merely under-charge, it eventually
//     stops serving.
//   - A ceiling that is too HIGH reserves credit the request cannot consume. It
//     inflates `reserved` and can 402 a customer who had enough for the actual
//     cost — a real cost, but a bounded and visible one.
//
// So: bounds are taken over the price lines rather than the likely ones, output
// length is clamped to what the catalog says the model can produce, and a request
// whose cost cannot be bounded at all is refused 422 rather than admitted at a
// guess (AZ-27).
//
// It is a domain package: pure data plus arithmetic, no HTTP and no database (R1).
package billingceiling

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
)

// Scale is the canonical money scale both sides of the billing wire store
// (ADR-0003 preamble: numeric(24,12)).
//
// It is restated here rather than imported from billingadmission because this
// package is upstream of admission: the amount it produces is the amount
// admission freezes, and a ceiling carrying more precision than the wire can
// represent is refused by the coordinator with a message about the grant rather
// than about the request. Rounding here, at the point the figure is made, is what
// stops that.
const Scale = 12

// microUSDPerUSD is the price-line denominator: a PriceLine amount is micro-USD
// ($1 = 1e6 µUSD) and the token lines are per 1000 tokens, so a per-token price
// is amount / 1e9.
// The denominators as base-10 EXPONENTS rather than as values, because they are
// applied with decimal.Shift (an exact exponent move) rather than with Div (which
// rounds at DivisionPrecision). See the note above perThousand.
const (
	microUSDPerUSDExp = 6 // 1e6 µUSD to the dollar
	microUSDPer1KExp  = 9 // 1e6 µUSD to the dollar x 1000 tokens to the rate
)

var (
	// maxRepresentableAmount is the largest ceiling the billing wire can carry.
	//
	// Both sides store money as numeric(24,12) (ADR-0003 preamble): 24 significant
	// digits, 12 of them after the point, which leaves twelve for the whole part.
	// Scale above pins the FRACTIONAL half of that constraint; this is the
	// magnitude half, and a ceiling past it cannot be written to the column the
	// hold lives in.
	maxRepresentableAmount = decimal.RequireFromString("999999999999.999999999999")
)

// defaultSafetyBP is the default prompt-estimate margin: +25%. See
// Config.InputSafetyBasisPoints for why a margin exists at all.
const defaultSafetyBP = int64(2500)

// Dialect names the request shape the ceiling is computed for. It selects which
// price units the request can consume and what output length is injected when the
// caller declared none.
type Dialect string

const (
	DialectOpenAIChat        Dialect = "openai.chat"
	DialectAnthropicMessages Dialect = "anthropic.messages"
	DialectOpenAIResponses   Dialect = "openai.responses"
	DialectPassthrough       Dialect = "passthrough"
	DialectImages            Dialect = "openai.images"
	// DialectRealtime is one turn of an OpenAI Realtime session (one
	// response.create and its response.done). Its input side is any of the
	// text, audio and image token classes, priced at the dearest; its output
	// side is text or audio, likewise.
	DialectRealtime Dialect = "openai.realtime"
	// DialectTranscription is a duration-billed transcription: an HTTP
	// /v1/audio/transcriptions request, or one transcribed item of a realtime
	// session. It prices per_1k_audio_input_seconds for Units.AudioInputSeconds.
	DialectTranscription Dialect = "openai.transcription"
	// DialectWebTools is one call of POST /v1/web_search or POST /v1/web_fetch:
	// a flat per-call price, per_web_search for a search and per_request for a
	// fetch. It has no token side (webtools.go).
	DialectWebTools Dialect = "tokamak.web_tools"
)

// InjectedMaxOutputTokens is the output length this build INJECTS when a request
// declares none, per dialect. It is the documented clamp of AZ-27 ("clamp/inject
// provider limits"), and the value is recorded on the attempt's pricing snapshot
// so a settlement can be read against the bound that was actually applied.
//
//	openai.chat        4096  — matches the pre-billing default the chat handler
//	                          already applied to its usage-limit estimate, so
//	                          enabling billing does not change what a request
//	                          without max_tokens is assumed to produce.
//	openai.responses   4096  — same, and the same pre-existing default.
//	anthropic.messages 4096  — reachable only in theory: /v1/messages rejects a
//	                          request with max_tokens <= 0 at the route. The
//	                          value exists so the ceiling is still bounded if
//	                          that validation is ever relaxed.
//	passthrough           0  — NOTHING may be injected. The forward is
//	                          byte-for-byte, so injecting a limit would change
//	                          the customer's request; the bound has to come from
//	                          the body as it stands or from the catalog's own
//	                          max_completion_tokens (see Compute).
//	openai.images         0  — output length is not a unit of an image request.
//	openai.realtime    4096  — core puts the cap on the session itself, so a
//	                          turn always carries the bound it was priced at.
//	openai.transcription  0  — output length is not a unit of a transcription.
func InjectedMaxOutputTokens(d Dialect) int64 {
	switch d {
	case DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropicMessages, DialectRealtime:
		return 4096
	default:
		return 0
	}
}

// CanInject reports whether this dialect may have an output limit injected into
// the outbound request. Only passthrough may not, and the reason is the whole
// point of passthrough: the bytes are the customer's.
func (d Dialect) CanInject() bool { return InjectedMaxOutputTokens(d) > 0 }

// Catalog is the priced facts about the model that will serve the request.
//
// It is the catalog rows' own content rather than the collapsed
// analytics/pricing.Rate, because Rate carries only the four token units and a
// ceiling has to account for per_request, per_image, per_web_search and
// per_internal_reasoning lines too — an image model typically has NO token line
// at all, and pricing it through Rate would value every image request at zero.
type Catalog struct {
	Lines []domainmodel.PriceLine

	// MaxCompletionTokens is the provider limit the ceiling clamps to. Zero means
	// the catalog does not declare one, which is not the same as "unlimited": it
	// means the clamp is unavailable, and for a dialect that cannot inject a limit
	// either that makes the request unboundable (AZ-27).
	MaxCompletionTokens int64

	// ContextLength caps the prompt side. Zero means undeclared.
	ContextLength int64
}

// Units is the countable shape of one request.
type Units struct {
	// InputBytes is the size of an opaque request body. When present, billing
	// reserves at least one token per UTF-8 byte plus an envelope allowance.
	// InputTokens remains the usage estimate; a characters/4 estimate alone
	// cannot cover token-dense text or provider-added prompt tokens.
	InputBytes int64

	// InputTokens is the handler's prompt estimate. It is an ESTIMATE, which is
	// why Config.InputSafetyBasisPoints exists and why the result is clamped to
	// ContextLength when the catalog declares one.
	InputTokens int64

	// MaxOutputTokens is what the caller asked for. Nil means the caller declared
	// none, and Compute then injects or clamps per dialect.
	MaxOutputTokens *int64

	// Choices is the OpenAI `n`: how many independent completions the request may
	// produce, each up to MaxOutputTokens, all billed.
	//
	// It MULTIPLIES the output side, and leaving it out was a systematic overage: a
	// request for ten choices authorized one completion's worth and could be rated
	// for ten. Zero and one mean the same thing.
	Choices int64

	// Images is the number of images an image request may produce (OpenAI `n` on
	// the /v1/images/* surface).
	Images int64

	// Requests is the per_request unit count. It is 1 for every producer; the
	// field exists so a catalog line for it is never silently ignored.
	Requests int64

	// WebSearches bounds the per_web_search unit. It MUST be an upper bound on
	// the searches the request may perform, not an expectation.
	WebSearches int64

	// ReasoningUnits bounds the per_internal_reasoning unit. Nil means the caller
	// cannot bound it — which is refused 422 if and only if the catalog actually
	// charges for that unit.
	ReasoningUnits *int64

	// AudioInputSeconds bounds a transcription's billable duration. It MUST be
	// an upper bound (whole seconds, rounded up), as upstream rounds its own
	// report up to whole seconds.
	AudioInputSeconds int64
}

// Config holds the operator knobs.
type Config struct {
	// OpaqueInputEnvelopeTokens reserves provider-added input before the
	// percentage margin. Zero uses 1024; negative values are invalid. This is
	// deployment-owned tuning, not caller-controlled request metadata.
	OpaqueInputEnvelopeTokens int64

	// InputSafetyBasisPoints inflates the prompt estimate before pricing it.
	//
	// It exists because the prompt figure is a heuristic (usagelimits'
	// characters-over-four estimate), and the two directions cost different
	// things: an under-estimate makes rated_actual exceed authorized_amount, which
	// AZ-29 answers by tripping the breaker and failing every subsequent ENFORCED
	// admission on the route until a human reviews it. A margin turns a
	// near-certain breaker trip into a rare one, at the price of reserving credit
	// the request cannot consume — which is exactly the trade a risk bound is
	// supposed to make.
	//
	// The margin is bounded by ContextLength when the catalog declares one, so it
	// can never inflate past what the provider could physically accept.
	InputSafetyBasisPoints int64
}

// NoInputSafetyMargin disables the prompt margin explicitly.
//
// A NEGATIVE sentinel rather than zero, because zero already has to mean "use
// the default": Config is a plain struct, so a zero field is indistinguishable
// from an unset one, and defaulting an unset margin to zero would silently remove
// the protection for every caller that did not think about it. Only an explicit
// negative can mean "I want the plan's bare formula".
const NoInputSafetyMargin int64 = -1

// safetyBP resolves the configured margin. Negative disables it, zero takes the
// default, positive is honoured verbatim.
func (c Config) safetyBP() int64 {
	switch {
	case c.InputSafetyBasisPoints < 0:
		return 0
	case c.InputSafetyBasisPoints == 0:
		return defaultSafetyBP
	default:
		return c.InputSafetyBasisPoints
	}
}

// Input is one ceiling computation.
type Input struct {
	Dialect Dialect
	Catalog Catalog
	Units   Units
	Config  Config

	// HoldFloor raises a priced ceiling to at least this amount: with
	// PRICE_SOURCE=offerings, the ceiling of the dearest offering the router
	// may pick for the request. Zero raises nothing. The catalog's
	// lines stay what the snapshot freezes and the settlement rates at.
	HoldFloor decimal.Decimal

	// Ref names the price versions Catalog came from; the snapshot records
	// it so every charge can be traced to its version. Nil for a
	// legacy price.
	Ref *PriceRef
}

// PriceRef names the offering price versions a ceiling was computed from.
// The pricing version stays the content hash of the lines: it keys
// the AZ-29 breaker, and an unchanged price keeps its hash across the
// cutover.
type PriceRef struct {
	OfferingID    uint  `json:"offering_id"`
	SellVersionID *uint `json:"sell_version_id,omitempty"`
	SellOverride  bool  `json:"sell_override,omitempty"`
	CostVersionID *uint `json:"cost_version_id,omitempty"`
}

// Outcome is the three-way answer, and it is three-way rather than
// (amount, error) because the middle case is a different admission KIND.
type Outcome string

const (
	// OutcomePriced: the request has a positive bounded ceiling, so it needs a
	// credit authorization (ADR-0002 AT-1 CREDIT_AUTHORIZED).
	OutcomePriced Outcome = "priced"

	// OutcomeFree: the catalog prices every unit this request consumes, and the
	// total is exactly zero. That is a FREE MODEL, admitted per the plan §4.7 free
	// column through FREE_STATUS_APPROVED — never through a zero-amount
	// authorization, which AZ-27 refuses and which would bound nothing anyway.
	OutcomeFree Outcome = "free"

	// OutcomeUnboundable: AZ-27's 422. The cost cannot be bounded and cannot be
	// clamped.
	//
	// It is deliberately NOT merged with OutcomeFree. "The catalog says this costs
	// nothing" and "nobody has priced this" produce the same zero and mean
	// opposite things: the first is a free model, the second is unmetered spend
	// admitted on the strength of a missing row.
	OutcomeUnboundable Outcome = "unboundable"
)

// MaxOutputSource records where the effective output bound came from, so the
// snapshot can say which clamp applied.
type MaxOutputSource string

const (
	MaxOutputFromRequest     MaxOutputSource = "request"
	MaxOutputInjectedDefault MaxOutputSource = "injected_default"
	MaxOutputFromCatalogCap  MaxOutputSource = "catalog_max_completion_tokens"
	MaxOutputNotApplicable   MaxOutputSource = "not_applicable"
)

// Quote is the computed ceiling and everything a reviewer or a settlement needs
// to re-derive it.
type Quote struct {
	Outcome Outcome

	// Amount is the bounded ceiling in the catalog currency, at Scale digits.
	Amount decimal.Decimal

	// PricingVersion is content-addressed over the price LINES only — never over
	// the request shape.
	//
	// That is what makes it usable as the circuit-breaker key (AZ-29): the breaker
	// invalidates a (route, provider, pricing_version) triple, so the version has
	// to identify the PRICES. A version that also varied with the prompt length
	// would give every request its own triple, and a breaker keyed on it could
	// never trip anything a second request would notice.
	//
	// It also means correcting a mispriced catalog row produces a NEW version,
	// which is the honest reading of AZ-29's "until reviewed": fixing the price IS
	// the review, and the tripped row stays queryable as the audit record.
	PricingVersion string

	// Snapshot is the canonical JSON of the lines, the bound, and the resulting
	// amount. It is stored on the attempt's provider child (PricingSnapshot) so a
	// settlement can be re-rated against the figures that admitted it (AT-13).
	Snapshot []byte

	// EffectiveMaxOutputTokens is the output bound actually priced.
	EffectiveMaxOutputTokens int64
	MaxOutputSource          MaxOutputSource

	// MustApplyMaxOutputTokens is true whenever the OUTBOUND request has to carry
	// EffectiveMaxOutputTokens rather than whatever the caller sent.
	//
	// IT IS TRUE FOR INJECTION AS WELL AS FOR CLAMPING, and conflating the two was a
	// systematic money leak. The previous field was `ClampedMaxOutputTokens`, true
	// only when the caller asked for MORE than the model can produce; every producer
	// branched on it. So a request that declared NO output limit was priced at the
	// injected 4096 default and then forwarded with no limit at all — and the
	// provider was free to generate up to its own native maximum, which for a modern
	// model is 30x that. rated_actual then exceeds authorized_amount on essentially
	// every such request: AT-28d caps the customer debit at the ceiling, the platform
	// eats the rest, and AZ-29 trips the breaker and takes the route offline.
	//
	// "The bound was computed" and "the bound was applied" have to be the same fact,
	// so the flag now means the second one.
	MustApplyMaxOutputTokens bool

	// ClampedMaxOutputTokens narrows MustApplyMaxOutputTokens to the case where the
	// caller asked for more than the model can produce. It is reporting only — the
	// snapshot records it so a settlement can tell a clamp from an injection — and no
	// producer should branch on it.
	ClampedMaxOutputTokens bool

	// EffectiveInputTokens is the prompt figure priced, after the safety margin
	// and the context clamp.
	EffectiveInputTokens int64

	// ImagesPricedCount is the image count the ceiling was computed for, after the
	// caller's `n` was clamped. Zero for a non-image dialect.
	ImagesPricedCount int64

	// ChoicesPricedCount is the completion multiplicity the ceiling was computed
	// for. A producer that sends a larger `n` has broken the bound.
	ChoicesPricedCount int64

	// HoldRaisedFrom is the serving catalog's own ceiling when HoldFloor
	// raised Amount above it (HoldRaised), zero for a free serving price.
	HoldRaisedFrom decimal.Decimal
	HoldRaised     bool

	// Problem explains an OutcomeUnboundable. It is safe to log and safe to
	// return to the client as the 422 detail: it names catalog and request shape,
	// never a peer or a host.
	Problem string

	// pricedUnits is the adjusted request shape, exposed through PricedUnits.
	// Unexported so nobody mistakes it for the caller's original input.
	pricedUnits Units
}

// Free reports whether the quote is the free-model case.
func (q Quote) Free() bool { return q.Outcome == OutcomeFree }

// ImagesPriced reports the image count the ceiling covers. A producer that sends
// more than this has broken the bound.
func (q Quote) ImagesPriced() int64 { return q.ImagesPricedCount }

// PricedUnits is the request shape this quote was computed for, EXACTLY as
// adjusted: every clamp applied, the safety margin already folded into
// InputTokens, and every non-token unit count carried through.
//
// It exists for the fallback path. A fallback has to be bounded by its OWN
// provider's prices, and comparing that bound against the frozen hold is only
// meaningful if both are computed for the same request — so the shape has to
// travel rather than being reconstructed from the fields a reader happens to
// remember (an earlier version rebuilt it by hand and silently dropped
// WebSearches and ReasoningUnits, which would have under-bounded the fallback for
// exactly the models that charge for them).
//
// Because the figures are already adjusted, a re-price MUST pass
// NoInputSafetyMargin, or the margin is applied twice.
func (q Quote) PricedUnits() Units { return q.pricedUnits }

// Boundable reports whether a ceiling exists at all.
func (q Quote) Boundable() bool { return q.Outcome != OutcomeUnboundable }

// unitSet is the set of price units a dialect's requests can consume. A catalog
// line outside the set is not an error — a chat model may carry a per_image line
// for its vision variant — but a line INSIDE the set that the request cannot
// bound is (see Compute).
func (d Dialect) unitSet() map[domainmodel.PriceUnit]bool {
	tokens := map[domainmodel.PriceUnit]bool{
		domainmodel.Per1KPromptTokens:          true,
		domainmodel.Per1KCompletionTokens:      true,
		domainmodel.Per1KCacheCreationTokens:   true,
		domainmodel.Per1KCacheCreation1hTokens: true,
		domainmodel.Per1KCacheReadTokens:       true,
		domainmodel.PerRequest:                 true,
		domainmodel.PerWebSearch:               true,
		domainmodel.PerInternalReasoning:       true,
	}
	switch d {
	case DialectImages:
		return map[domainmodel.PriceUnit]bool{
			domainmodel.PerImage:   true,
			domainmodel.PerRequest: true,
		}
	case DialectTranscription:
		return map[domainmodel.PriceUnit]bool{
			domainmodel.Per1KAudioInputSeconds: true,
			domainmodel.PerRequest:             true,
		}
	case DialectWebTools:
		return map[domainmodel.PriceUnit]bool{
			domainmodel.PerWebSearch: true,
			domainmodel.PerRequest:   true,
		}
	case DialectRealtime:
		for _, u := range domainmodel.VoiceTokenUnits() {
			tokens[u] = true
		}
		return tokens
	default:
		return tokens
	}
}

// Compute produces the ceiling.
func Compute(in Input) Quote {
	safetyBP := in.Config.safetyBP()

	lines, problem := collapse(in.Catalog.Lines)
	if problem != "" {
		return unboundable(in, problem)
	}
	if len(lines) == 0 {
		// AZ-27 with the reason stated: an unpriced model cannot be bounded,
		// because the bound is a function of the price. The C0 pricing-readiness
		// check deactivates unpriced models at boot, so reaching this means a model
		// lost its price under a running process; this refusal keeps it from being
		// charged until the next boot takes it out of service.
		return unboundable(in, "the price catalog carries no usable price line for this model, "+
			"so there is no rate to bound the request against")
	}

	consumable := in.Dialect.unitSet()

	// EVERY UNIT THE REQUEST WILL CONSUME MUST BE PRICED, not merely one of them.
	//
	// The previous rule was "at least one relevant line exists", and it was unsound
	// in both directions:
	//
	//   - A catalog with a completion line and NO prompt or cache line priced the
	//     entire input side at zero. A long-prompt request against such a row is
	//     authorized for its output only, and the prompt cost — which for a
	//     200k-token context is most of the bill — becomes platform loss on every
	//     request.
	//   - A catalog with a single zero-valued per_request line and no token lines
	//     produced a total of zero and was classified FREE. A token model would then
	//     be served as a free model: never charged, and (worse) admitted through
	//     FREE_STATUS_APPROVED, which AT-4 makes permanently undebitable.
	//
	// So the check is now on the units the request ACTUALLY consumes, and an absent
	// one is unboundable rather than zero. A model that really is free carries
	// explicit zero lines — which is a statement someone made, as opposed to a
	// silence nobody noticed.
	if missing := missingRequiredUnits(in, lines); len(missing) > 0 {
		return unboundable(in, fmt.Sprintf(
			"the catalog does not price %s for this model, and a %s request consumes %s; an "+
				"absent price line is not a price of zero, so the cost cannot be bounded. A model "+
				"that is genuinely free carries explicit zero-valued lines",
			strings.Join(missing, " or "), in.Dialect, strings.Join(missing, " and ")))
	}

	// per_internal_reasoning is the one unit whose count a caller may genuinely be
	// unable to bound. It is refused only when the catalog charges for it — a model
	// with no such line is unaffected.
	if _, charged := lines[domainmodel.PerInternalReasoning]; charged && consumable[domainmodel.PerInternalReasoning] {
		if in.Units.ReasoningUnits == nil {
			return unboundable(in, "the catalog charges per internal-reasoning unit and this request "+
				"cannot bound how many it will use; AZ-27 refuses what cannot be bounded rather "+
				"than authorizing a guess")
		}
	}

	q := Quote{
		Amount:          decimal.Zero,
		MaxOutputSource: MaxOutputNotApplicable,
	}

	// CHOICE MULTIPLICITY, and it is a real multiplier on the output side.
	//
	// The OpenAI dialects accept `n` (and Responses its equivalent): one request,
	// n independently generated completions, each up to max_tokens, all billed. A
	// ceiling computed for a single completion is exceeded n-fold by a request that
	// asks for n — systematically, on every such request. Zero and one are the same
	// thing here; anything higher multiplies.
	choices := in.Units.Choices
	if choices <= 0 {
		choices = 1
	}
	q.ChoicesPricedCount = choices

	if in.Dialect == DialectTranscription {
		return computeTranscription(in, lines, q)
	}
	if in.Dialect == DialectWebTools {
		return computeWebTools(in, lines, q)
	}
	if in.Dialect == DialectImages {
		if in.Units.Images <= 0 {
			return unboundable(in, "an image request must declare how many images it may produce; "+
				"an unbounded count is an unbounded cost")
		}
		q.ImagesPricedCount = in.Units.Images
	} else {
		bound := boundOutput(in)
		if !bound.OK {
			return unboundable(in, bound.Why)
		}
		q.EffectiveMaxOutputTokens = bound.Tokens
		q.MaxOutputSource = bound.Source
		q.MustApplyMaxOutputTokens = bound.MustSend
		q.ClampedMaxOutputTokens = bound.Clamped
	}

	// Two figures, because the fallback re-price needs the pre-clamp one: see
	// q.pricedUnits below.
	inflatedInput, ok := inflateInput(in, safetyBP)
	if !ok {
		// Same failure and the same answer as the output side above. Unreachable from
		// an HTTP body today — the prompt figure is a characters-over-four estimate, so
		// a token count this large would need a request larger than any address space —
		// but the margin is applied to whatever a caller of this package supplies, and
		// "no caller can currently reach it" is not a bound.
		return unboundable(in, fmt.Sprintf(
			"the input reserve (estimate %d tokens, opaque body %d bytes, safety margin %d basis points) "+
				"cannot be represented as a non-negative 64-bit token count (AZ-27)",
			in.Units.InputTokens, in.Units.InputBytes, safetyBP))
	}
	q.EffectiveInputTokens = clampInputToContext(in, inflatedInput)

	total := decimal.Zero

	// The prompt side is priced at the HIGHEST of the prompt and cache rates.
	//
	// Anthropic-style cache writes are dearer than ordinary prompt tokens (1.25x
	// is typical), and at admission nobody knows how the prompt will be split
	// between fresh, cache-write and cache-read tokens. A ceiling computed at the
	// ordinary prompt rate would therefore be exceeded by any request that writes
	// cache — routinely, not exceptionally — and each one would trip AZ-29's
	// breaker. Taking the maximum is the only figure that bounds every split.
	//
	// The one-hour cache-write rate is in the set too. Settlement prices 1h writes
	// at that line (or, without one, at the ordinary cache-write rate), so leaving
	// it out would let a request that writes a 1h cache settle above its ceiling.
	// The cost is that a model WITH a 1h line reserves at that rate on every
	// request, including ones that only write 5m caches; reading the body's
	// cache_control.ttl to avoid that is a separate decision.
	inputUnits := []domainmodel.PriceUnit{
		domainmodel.Per1KPromptTokens,
		domainmodel.Per1KCacheCreationTokens,
		domainmodel.Per1KCacheCreation1hTokens,
		domainmodel.Per1KCacheReadTokens,
	}
	// A realtime turn's input is any mix of text, audio and image tokens, and
	// its output any mix of text and audio, in a split nobody knows before the
	// turn; the dearest rate on each side bounds every split.
	if in.Dialect == DialectRealtime {
		inputUnits = append(inputUnits, domainmodel.Per1KAudioInputTokens, domainmodel.Per1KAudioCacheReadTokens,
			domainmodel.Per1KImageInputTokens, domainmodel.Per1KImageCacheReadTokens)
	}
	promptRate := maxRate(lines, inputUnits...)
	if !promptRate.IsZero() {
		total = total.Add(perThousand(promptRate, q.EffectiveInputTokens))
	}
	if in.Dialect == DialectRealtime {
		if rate := maxRate(lines, domainmodel.Per1KCompletionTokens, domainmodel.Per1KAudioOutputTokens); !rate.IsZero() {
			total = total.Add(perThousandChoices(rate, q.EffectiveMaxOutputTokens, choices))
		}
	} else if rate, ok := lines[domainmodel.Per1KCompletionTokens]; ok && consumable[domainmodel.Per1KCompletionTokens] {
		// x choices, each up to the output bound.
		//
		// THE TWO COUNTS ARE MULTIPLIED IN DECIMAL, NOT IN int64, and that is the fix
		// for a real money defect. `q.EffectiveMaxOutputTokens * choices` in native
		// int64 wrapped silently, and neither factor is bounded on this path:
		// boundOutput returns the caller's own max_tokens VERBATIM whenever the catalog
		// declares no max_completion_tokens (a documented normal state — see
		// Catalog.MaxCompletionTokens), and `choices` is floored at one but has no
		// ceiling of its own here. So max_tokens near 2^62 with n=2 wrapped the product
		// negative, perThousand read any non-positive count as nothing to charge for,
		// and the output side — the whole cost of a generation — priced at ZERO. With
		// no prompt tokens to carry the total the quote came out FREE, which is worse
		// than a small number: FREE is admitted through FREE_STATUS_APPROVED with no
		// hold at all, and the request was then forwarded carrying its original
		// oversized max_tokens (MustApplyMaxOutputTokens is false when the caller's own
		// figure was the one priced). That was unmetered spend admitted on an overflow.
		//
		// Multiplying in decimal is the honest fix rather than refusing on the int64
		// product, because the two are not the same question. A token COUNT that does
		// not fit in int64 does not mean the COST is unbounded — the cost is
		// rate x tokens x choices, computed here in arbitrary precision, and for a
		// catalog whose completion rate is an explicit zero it is exactly zero no
		// matter how large the counts are. Refusing on the intermediate count would
		// have turned a genuinely free model into a 422. What is actually unbounded is
		// an AMOUNT the wire cannot carry, and that is checked once, below, on the
		// figure that will really be sent.
		total = total.Add(perThousandChoices(rate, q.EffectiveMaxOutputTokens, choices))
	}
	if rate, ok := lines[domainmodel.PerRequest]; ok && consumable[domainmodel.PerRequest] {
		n := in.Units.Requests
		if n <= 0 {
			n = 1
		}
		total = total.Add(perUnit(rate, n))
	}
	if rate, ok := lines[domainmodel.PerImage]; ok && consumable[domainmodel.PerImage] {
		total = total.Add(perUnit(rate, in.Units.Images))
	}
	if rate, ok := lines[domainmodel.PerWebSearch]; ok && consumable[domainmodel.PerWebSearch] {
		total = total.Add(perUnit(rate, in.Units.WebSearches))
	}
	if rate, ok := lines[domainmodel.PerInternalReasoning]; ok && consumable[domainmodel.PerInternalReasoning] {
		total = total.Add(perUnit(rate, *in.Units.ReasoningUnits))
	}

	q.Amount = atCanonicalScale(total)

	// AN AMOUNT THE WIRE CANNOT CARRY IS NOT A BOUND, and this is the check the
	// int64 arithmetic above was standing in for.
	//
	// Both sides store money as numeric(24,12) (ADR-0003 preamble): 24 significant
	// digits with 12 after the point, so twelve digits are left for the whole part.
	// A ceiling past that is not merely large — it cannot be written to the column
	// the hold lives in, so it would be rejected by the database AFTER core had
	// committed to it, surfacing as a 500 about a numeric field rather than a
	// statement about the request.
	//
	// Scale was already handled at the other end of the same problem
	// (atCanonicalScale, and the coordinator's exponent check); this is the
	// magnitude half, and it had no guard anywhere before. It is what makes the
	// refusal a statement about MONEY rather than about an intermediate token
	// count — which is the AZ-27 question: an amount that cannot be represented
	// cannot bound anything, and the answer is a 422 before any hold rather than a
	// hold nobody can store.
	//
	// It cannot refuse an amount the billing wire could have carried, which is the
	// honest form of the claim: a 200k-token request against the dearest model on
	// the market is a few dollars, and this bites at a trillion. A request whose
	// ceiling genuinely exceeds it is refused because no hold of that size can
	// exist, not because the figure was awkward.
	//
	// GreaterThan rather than GreaterOrEqual: the maximum is itself representable.
	// Comparing AFTER atCanonicalScale is deliberate — RoundCeil cannot push a value
	// at or below the maximum past it (the maximum already carries all Scale digits),
	// while a raw value above it rounds to 1000000000000.000000000000 and is caught.
	if q.Amount.GreaterThan(maxRepresentableAmount) {
		return unboundable(in, fmt.Sprintf(
			"this request's ceiling is %s, which exceeds the largest amount the billing wire "+
				"can carry (%s at the canonical numeric(24,%d) scale); an amount that cannot be "+
				"represented cannot bound anything, so AZ-27 refuses it rather than authorizing "+
				"a figure the hold cannot store",
			q.Amount.String(), maxRepresentableAmount.String(), Scale))
	}

	if q.Amount.IsZero() {
		q.Outcome = OutcomeFree
	} else {
		q.Outcome = OutcomePriced
	}
	// THE HOLD COVERS THE DEAREST OFFERING THE ROUTER MAY PICK,
	// whatever the serving offering charges: a free serving price is raised
	// too (and becomes a priced hold), because a request admitted at nothing
	// could still be served by a priced sibling. The snapshot keeps the
	// serving lines, zero included, which the settlement rates at, and
	// records the serving ceiling beside the raised amount.
	if q.Outcome != OutcomeUnboundable && in.HoldFloor.GreaterThan(q.Amount) {
		q.HoldRaisedFrom = q.Amount
		q.HoldRaised = true
		q.Amount = atCanonicalScale(in.HoldFloor)
		q.Outcome = OutcomePriced
	}

	// The adjusted shape, recorded so a fallback can be re-priced against its own
	// catalog for the SAME request.
	//
	// THE PROMPT FIGURE IS POST-MARGIN BUT PRE-CONTEXT-CLAMP, and that distinction
	// is a money fix rather than a nicety. EffectiveInputTokens has been clamped to
	// THIS catalog's context length; carrying that into a fallback re-price would
	// price the fallback's prompt at the PRIMARY's context limit. So an oversized
	// prompt that fails on a small-context primary and falls back to a
	// large-context provider would be re-priced on the small number while the
	// unchanged prompt is sent and accepted — passing the hold comparison while
	// costing far more than the hold. Compute re-applies the clamp using whichever
	// catalog it is given, which is the only figure that bounds the fallback.
	q.pricedUnits = Units{
		// InputBytes is intentionally omitted: inflatedInput already includes
		// the byte budget and envelope. A fallback must not add them again.
		InputTokens:    inflatedInput,
		Choices:        choices,
		Images:         q.ImagesPricedCount,
		Requests:       in.Units.Requests,
		WebSearches:    in.Units.WebSearches,
		ReasoningUnits: in.Units.ReasoningUnits,
	}
	// The OUTPUT bound is carried post-clamp on purpose, and the asymmetry is
	// deliberate: unlike the prompt, the outbound request will actually CARRY this
	// figure (MustApplyMaxOutputTokens), so it is a property of the request as sent
	// rather than of the catalog that priced it.
	if q.EffectiveMaxOutputTokens > 0 {
		v := q.EffectiveMaxOutputTokens
		q.pricedUnits.MaxOutputTokens = &v
	}

	// AZ-27 APPLIED TO THE SETTLEMENT'S OWN ARITHMETIC: a ceiling that cannot be
	// SETTLED is a ceiling that cannot be bounded.
	//
	// The settlement validates its money record at 1e-12 in an int64, which tops out
	// near $9.22M (billingsettle.MaxRepresentable). Above that the settler refuses —
	// and so does every finalizer pass, forever, because the refusal is deterministic.
	// The customer's hold and their usage-limit reservation would then have no
	// resolver at all.
	//
	// Refusing at ADMISSION is the same rule one step earlier, and it is the step
	// where a refusal is a 422 the caller can act on rather than a hold nobody can
	// clear. Reaching it at all means a catalog is mispriced by orders of magnitude:
	// no single generation costs nine million dollars.
	if q.Amount.GreaterThan(maxSettleableAmount) {
		return unboundable(in, fmt.Sprintf(
			"the computed ceiling of %s exceeds the largest amount a settlement can "+
				"represent (%s); authorizing it would create a hold that no settlement and "+
				"no finalizer could ever resolve", q.Amount, maxSettleableAmount))
	}

	q.PricingVersion = PricingVersionOf(in.Catalog.Lines)
	q.Snapshot = snapshotOf(in, safetyBP, q)
	return q
}

// maxSettleableAmount mirrors billingsettle.MaxRepresentable: int64's ceiling at the
// 12-digit storage scale, about $9.22M.
//
// IT IS RESTATED RATHER THAN IMPORTED because this package must not depend on the
// settlement package — the ceiling is computed at admission, long before a
// settlement exists, and the import would be a cycle in the reading order as well as
// in the build. The conformance is pinned by a test rather than by the type system,
// which is the honest trade: a constant that drifts is caught, and a dependency that
// should not exist is not created.
var maxSettleableAmount = decimal.NewFromInt(math.MaxInt64).Div(decimal.New(1, 12))

// MaxSettleableAmount exposes the bound so billingsettle can assert the two packages
// agree. It is a function rather than an exported variable so nothing can reassign
// it: a caller that lowered it would silently start refusing admissions, and one
// that raised it would recreate the unsettleable hold.
func MaxSettleableAmount() decimal.Decimal { return maxSettleableAmount }

// outputBound is boundOutput's answer.
type outputBound struct {
	Tokens   int64
	Source   MaxOutputSource
	MustSend bool
	Clamped  bool
	OK       bool
	Why      string
}

// boundOutput resolves the effective output-token bound, or explains why there
// is none.
//
// MustSend is true whenever the caller's request does not ALREADY carry the figure
// that was priced — which is both the clamp case and the injection case. See
// Quote.MustApplyMaxOutputTokens for why treating injection as "nothing to apply"
// was a systematic overage rather than a cosmetic slip.
func boundOutput(in Input) outputBound {
	catalogCap := in.Catalog.MaxCompletionTokens

	if in.Units.MaxOutputTokens != nil && *in.Units.MaxOutputTokens > 0 {
		bound := *in.Units.MaxOutputTokens
		if catalogCap > 0 && bound > catalogCap {
			// THE CLAMP OF AZ-27, and a real clamp rather than a note: the caller asked
			// for more than the model can produce, so the outbound request must carry
			// the reduced figure. Pricing the reduced figure while forwarding the
			// original would bound less than the request can do.
			return outputBound{Tokens: catalogCap, Source: MaxOutputFromCatalogCap,
				MustSend: true, Clamped: true, OK: true}
		}
		// The caller's own figure was priced, so there is nothing to change.
		return outputBound{Tokens: bound, Source: MaxOutputFromRequest, OK: true}
	}

	if injected := InjectedMaxOutputTokens(in.Dialect); injected > 0 {
		bound, source := injected, MaxOutputInjectedDefault
		if catalogCap > 0 && bound > catalogCap {
			bound, source = catalogCap, MaxOutputFromCatalogCap
		}
		// MustSend: the caller declared NOTHING, so unless the producer puts this
		// figure on the outbound request the provider is bounded only by its own
		// native maximum — while the hold is bounded by this one.
		return outputBound{Tokens: bound, Source: source, MustSend: true, OK: true}
	}

	// Nothing may be injected — passthrough. The only remaining bound is what the
	// catalog says the model can produce.
	//
	// MustSend is FALSE here and that is not an oversight: the forward is
	// byte-for-byte, so there is nothing the producer may change. The bound holds
	// because it is the provider's own declared maximum — the request cannot exceed
	// it without the provider exceeding its own limit.
	if catalogCap > 0 {
		return outputBound{Tokens: catalogCap, Source: MaxOutputFromCatalogCap, OK: true}
	}

	return outputBound{Source: MaxOutputNotApplicable, Why: "the request declares no output " +
		"limit, this route forwards bytes unchanged so none may be injected, and the catalog " +
		"declares no max_completion_tokens to clamp to; there is nothing left to bound the " +
		"cost with (AZ-27)"}
}

// inflateInput applies the safety margin. It is separate from the context clamp
// because a fallback re-price needs the margin WITHOUT the primary catalog's
// clamp — see Quote.pricedUnits.
//
// It reports false when the margin cannot be applied without overflowing, which
// Compute turns into AZ-27's refusal. The previous `if inflated < tokens` guard
// was not a guard: it caught only a wrap that landed BELOW the original count, and
// int64 wrap-around lands wherever the low 64 bits fall. `tokens * 2500` for
// tokens = 2^62 wraps to exactly 0 (2500 = 625 * 4, so the product is a whole
// multiple of 2^64), and tokens = 2^62+1 wraps to 2500 — both land at or ABOVE
// `tokens`, both sail past the guard, and both silently drop the entire safety
// margin instead of adding 25%. Under-bounding the prompt side is the money-leak
// direction, and it also travels: Quote.pricedUnits carries this pre-clamp figure
// to the fallback re-price, so a wrapped margin under-bounds the fallback too.
func inflateInput(in Input, safetyBP int64) (int64, bool) {
	tokens := in.Units.InputTokens
	if tokens < 0 {
		tokens = 0
	}
	if in.Units.InputBytes < 0 {
		return 0, false
	}
	if in.Units.InputBytes > 0 {
		envelope := in.Config.inputEnvelopeTokens(in.Units.InputBytes)
		if envelope < 0 {
			return 0, false
		}
		tokens = max(tokens, in.Units.InputBytes)
		if tokens > math.MaxInt64-envelope {
			return 0, false
		}
		tokens += envelope
	}
	if safetyBP <= 0 {
		return tokens, true
	}
	if tokens == 0 {
		return 0, true
	}

	// THE MARGIN IS COMPUTED IN DECIMAL, so that an intermediate is never what
	// decides whether a request can be priced.
	//
	// This went through three versions and the first two were both wrong in the same
	// way. `tokens + (tokens*safetyBP+9999)/10000` wraps silently: 2500 is 625x4, so
	// tokens = 2^62 makes the product a whole multiple of 2^64 and it wraps to
	// exactly ZERO, landing at `inflated == tokens` — which the old
	// `if inflated < tokens` guard sailed straight past, silently dropping the entire
	// 25% margin and under-bounding the prompt. Refusing on that overflow instead
	// fixed the leak but bought a false refusal: `tokens * safetyBP` not fitting in
	// int64 says nothing about whether `tokens + margin` fits, and for tokens just
	// past MaxInt64/2500 the final figure is about 4.6e15 — comfortably
	// representable, and refused anyway.
	//
	// Arbitrary precision removes the intermediate from the question entirely. Shift
	// rather than Div because the divisor is a power of ten, so the scaling is exact
	// and Ceil is then rounding the true value rather than a value Div had already
	// rounded to its own precision. Rounded UP, so the snapshot records a whole
	// number of tokens and the amount stays exact at Scale.
	//
	// What remains refusable is only the honest case: a total that genuinely will not
	// fit in int64. `safetyBP` is operator-supplied and taken verbatim, so that is
	// reachable by configuration rather than only by an absurd prompt.
	margin := decimal.NewFromInt(tokens).
		Mul(decimal.NewFromInt(safetyBP)).
		Shift(-4).
		Ceil()
	if margin.GreaterThan(decimal.NewFromInt(math.MaxInt64 - tokens)) {
		return 0, false
	}
	return tokens + margin.IntPart(), true
}

// clampInputToContext caps the prompt figure at what the model can physically
// accept. The margin can never inflate past the provider's own limit.
func clampInputToContext(in Input, inflated int64) int64 {
	if in.Catalog.ContextLength > 0 && inflated > in.Catalog.ContextLength {
		return in.Catalog.ContextLength
	}
	return inflated
}

// missingRequiredUnits names the price units this request will consume that the
// catalog does not price at all.
//
// "Will consume" is deliberately narrow — it is not the whole unit set for the
// dialect. A chat request with no output bound consumes no completion tokens, and
// demanding a completion line for it would refuse a model that is correctly priced
// for what the request actually does. So each entry below is conditioned on the
// request shape, and every one of them is a unit whose absence would otherwise be
// silently priced at zero.
//
// per_request, per_web_search and per_internal_reasoning are deliberately NOT
// required: a model that does not charge for them is the normal case, and their
// absence means "this model does not have that fee" rather than "somebody forgot a
// row". The distinction is that the token and image units are what the request is
// FOR — a generation always consumes them — while the others are optional extras.
func missingRequiredUnits(in Input, lines map[domainmodel.PriceUnit]decimal.Decimal) []string {
	has := func(units ...domainmodel.PriceUnit) bool {
		for _, u := range units {
			if _, ok := lines[u]; ok {
				return true
			}
		}
		return false
	}

	var missing []string
	switch in.Dialect {
	case DialectWebTools:
		// A web call is priced by exactly one flat line: per_web_search for a
		// search, per_request for a fetch. Either bounds it completely.
		if !has(domainmodel.PerWebSearch, domainmodel.PerRequest) {
			missing = append(missing, string(domainmodel.PerWebSearch)+" or "+string(domainmodel.PerRequest))
		}
		return missing
	case DialectTranscription:
		if !has(domainmodel.Per1KAudioInputSeconds) {
			missing = append(missing, string(domainmodel.Per1KAudioInputSeconds))
		}
		return missing
	case DialectRealtime:
		// Both modalities on both sides: a voice turn hears and speaks audio and
		// may also read and write text, so each must carry its own price.
		for _, u := range []domainmodel.PriceUnit{domainmodel.Per1KPromptTokens, domainmodel.Per1KCompletionTokens,
			domainmodel.Per1KAudioInputTokens, domainmodel.Per1KAudioOutputTokens} {
			if !has(u) {
				missing = append(missing, string(u))
			}
		}
		return missing
	default:
		// values not listed above need no handling here
	}
	if in.Dialect == DialectImages {
		// per_image OR per_request. A flat per-request charge fully bounds an image
		// request whose count is already clamped, so demanding per_image as well
		// would refuse a catalog that prices the request completely — over-refusal
		// rather than under-bounding, but still a refusal of legitimate traffic.
		if !has(domainmodel.PerImage, domainmodel.PerRequest) {
			missing = append(missing, string(domainmodel.PerImage))
		}
		return missing
	}

	// The prompt side: any of the token-input rates will do, because the ceiling
	// prices the prompt at the maximum of whichever are present.
	if (in.Units.InputTokens > 0 || in.Units.InputBytes > 0) && !has(
		domainmodel.Per1KPromptTokens,
		domainmodel.Per1KCacheCreationTokens,
		domainmodel.Per1KCacheCreation1hTokens,
		domainmodel.Per1KCacheReadTokens) {
		missing = append(missing, string(domainmodel.Per1KPromptTokens))
	}
	// The output side is required UNCONDITIONALLY for a text dialect, and the
	// unconditional form is the fix rather than the strict reading.
	//
	// An earlier version required it only when the caller "may produce output",
	// computed as `MaxOutputTokens == nil || *MaxOutputTokens > 0`. That leaves a
	// hole at exactly one value: a caller who sends max_tokens=0 explicitly is read
	// as producing nothing, so no completion line is demanded — and then boundOutput
	// falls through to the injection branch and prices 4096 output tokens at a rate
	// that is absent, i.e. at zero. The generation happens and its output side is
	// free.
	//
	// Every text generation produces output; a model that charges nothing for it
	// carries an explicit zero line, which is the same rule the prompt side follows.
	if !has(domainmodel.Per1KCompletionTokens) {
		missing = append(missing, string(domainmodel.Per1KCompletionTokens))
	}
	return missing
}

// collapse turns the catalog's line list into a unit -> micro-USD map, taking the
// MAXIMUM when a unit is listed twice.
//
// Duplicates are a catalog error, but the two ways of resolving one are not
// equally safe: last-wins or first-wins picks an arbitrary rate, and if the
// arbitrary choice is the lower one the ceiling under-bounds every request. The
// maximum is the only resolution that keeps the result a bound.
func collapse(lines []domainmodel.PriceLine) (map[domainmodel.PriceUnit]decimal.Decimal, string) {
	out := map[domainmodel.PriceUnit]decimal.Decimal{}
	for _, l := range lines {
		// A unit this build cannot price, or a negative amount, refuses the
		// whole price: the one line check admission's billable check uses
		// too (domainmodel.PriceLineRefusal).
		if refusal := domainmodel.PriceLineRefusal(l); refusal != "" {
			return nil, refusal
		}
		v := decimal.NewFromInt(int64(l.Amount))
		if prior, seen := out[l.Unit]; !seen || v.GreaterThan(prior) {
			out[l.Unit] = v
		}
	}
	return out, ""
}

func maxRate(lines map[domainmodel.PriceUnit]decimal.Decimal, units ...domainmodel.PriceUnit) decimal.Decimal {
	best := decimal.Zero
	for _, u := range units {
		if v, ok := lines[u]; ok && v.GreaterThan(best) {
			best = v
		}
	}
	return best
}

// atCanonicalScale forces an amount to EXACTLY Scale fraction digits.
//
// TWO SEPARATE THINGS HAVE TO BE TRUE HERE, and the second one is why this is a
// helper rather than a call to RoundCeil.
//
// ROUNDING DIRECTION. Rounding a ceiling DOWN would produce a bound the request
// can exceed by the rounding error, and the settlement guard reads any excess as a
// genuine overage — a breaker trip manufactured by the last digit. So RoundCeil.
//
// EXPONENT. RoundCeil alone is not enough, and this was a real defect the ceiling
// tests caught. decimal.Div computes to DivisionPrecision (16) digits, so a
// per-token price produces an amount whose exponent is -16 even when digits 13-16
// are all zero — and shopspring's RoundCeil RETURNS THE ORIGINAL VALUE when the
// rescale would be lossless, so the exponent stays -16. The coordinator then
// refuses the admission outright: it checks `MaxAmount.Exponent() < -CanonicalMoneyScale`
// because a value carrying more precision than numeric(24,12) would be silently
// rounded on the wire, so core and billing would disagree about the figure every
// settlement is validated against. The effect would have been every ENFORCED
// admission refused 422 for a ceiling that was in fact perfectly representable.
//
// Rendering at StringFixed(Scale) and parsing back is what pins the exponent,
// and it pins it to exactly the string the wire will carry — which is the
// property the protocol's string comparison actually needs (ADR-0001 §6).
func atCanonicalScale(d decimal.Decimal) decimal.Decimal {
	rounded, err := decimal.NewFromString(d.RoundCeil(Scale).StringFixed(Scale))
	if err != nil {
		// Unreachable: StringFixed always emits a parseable fixed-point rendering.
		return d.RoundCeil(Scale)
	}
	return rounded
}

// SHIFT RATHER THAN DIV, in all three helpers below.
//
// Both denominators are exact powers of ten (1e9 for the per-1000-token rates,
// 1e6 for the whole-unit ones), and Shift moves the decimal exponent rather than
// performing a division — so the result is EXACT. decimal.Div computes to
// DivisionPrecision (16 fractional digits) and rounds there, which is a real
// difference for a ceiling: it rounds in an unspecified direction, so a value
// infinitesimally above a boundary can come back sitting exactly on it. Every
// other rounding decision in this package is deliberately upward (atCanonicalScale
// uses RoundCeil, because a ceiling rounded DOWN is a bound the request can
// exceed), and a rounding step nobody chose sitting underneath it would undo that
// — including, now, at the magnitude bound, where it decides whether an amount is
// refusable at all.

// perThousand prices a token count at a per-1000-token micro-USD rate.
func perThousand(microPer1K decimal.Decimal, tokens int64) decimal.Decimal {
	if tokens <= 0 {
		return decimal.Zero
	}
	return microPer1K.Mul(decimal.NewFromInt(tokens)).Shift(-microUSDPer1KExp)
}

// perThousandChoices prices `tokens` output tokens on each of `choices`
// completions.
//
// The two counts are multiplied in DECIMAL rather than being combined into one
// int64 first, and that is the whole point of the helper: `tokens * choices` in
// native int64 wraps silently, and a wrapped count reads as "nothing to charge
// for" — pricing the entire output side of a generation at zero. Arbitrary
// precision has no such edge, and it keeps the arithmetic honest in the other
// direction too: an enormous count against an explicitly zero rate is still
// exactly zero, so a genuinely free model stays free instead of being refused
// for an intermediate value that never mattered to the price.
func perThousandChoices(microPer1K decimal.Decimal, tokens, choices int64) decimal.Decimal {
	if tokens <= 0 || choices <= 0 {
		return decimal.Zero
	}
	return microPer1K.
		Mul(decimal.NewFromInt(tokens)).
		Mul(decimal.NewFromInt(choices)).
		Shift(-microUSDPer1KExp)
}

// perUnit prices a whole-unit count at a micro-USD rate.
func perUnit(micro decimal.Decimal, count int64) decimal.Decimal {
	if count <= 0 {
		return decimal.Zero
	}
	return micro.Mul(decimal.NewFromInt(count)).Shift(-microUSDPerUSDExp)
}

func unboundable(in Input, problem string) Quote {
	return Quote{
		Outcome:         OutcomeUnboundable,
		Amount:          decimal.Zero,
		PricingVersion:  PricingVersionOf(in.Catalog.Lines),
		MaxOutputSource: MaxOutputNotApplicable,
		Problem:         problem,
	}
}

// PricingVersionOf content-addresses a price-line list.
//
// Content addressing rather than a catalog counter is a deliberate choice, and
// the reason is AT-40: an attempt keeps the pricing version it was admitted under
// forever, and a settlement rated at a different version is a different financial
// statement. A counter can be bumped without the prices changing (and then two
// versions mean the same thing) or left alone while they change (and then one
// version means two things). A hash of the prices cannot do either.
//
// The hash itself is domainmodel.PricingHash, so catalog sync can compare prices
// without importing this package. The output is unchanged.
func PricingVersionOf(lines []domainmodel.PriceLine) string {
	return "pv1-" + domainmodel.PricingHash(lines)
}

// lineDTO is the canonical serialisation of one price line: sorted by unit,
// explicit currency, no map iteration order anywhere.
type lineDTO struct {
	Unit     string `json:"unit"`
	Amount   int64  `json:"amount_micro_usd"`
	Currency string `json:"currency"`
}

func canonicalLines(lines []domainmodel.PriceLine) []lineDTO {
	out := make([]lineDTO, 0, len(lines))
	for _, l := range lines {
		cur := l.Currency
		if cur == "" {
			cur = "USD"
		}
		out = append(out, lineDTO{Unit: string(l.Unit), Amount: int64(l.Amount), Currency: cur})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Unit != out[j].Unit {
			return out[i].Unit < out[j].Unit
		}
		if out[i].Amount != out[j].Amount {
			return out[i].Amount < out[j].Amount
		}
		return out[i].Currency < out[j].Currency
	})
	return out
}

// snapshotVersion is the `v` field of the pricing snapshot.
//
// It is a named constant rather than a literal because the snapshot is now READ
// as well as written: RateFromSnapshot rates a settlement's observed usage
// against the lines the snapshot froze (AT-40), and a reader that guessed the
// version would apply a schema this build has not been taught.
const snapshotVersion = 1

// snapshotDTO is the attempt's pricing snapshot.
type snapshotDTO struct {
	Version        int       `json:"v"`
	PricingVersion string    `json:"pricing_version"`
	Lines          []lineDTO `json:"lines"`
	Bound          boundDTO  `json:"bound"`
	Amount         string    `json:"amount"`
	Outcome        string    `json:"outcome"`
	// ServingAmount is the serving lines' own ceiling when the hold was
	// raised above it to cover a dearer offering; absent otherwise. PriceRef
	// names the offering versions the lines came from; absent for a legacy
	// price. Both are omitted when empty, so a legacy snapshot is byte for
	// byte what it was, and a reader that does not know them ignores them.
	ServingAmount string    `json:"serving_amount,omitempty"`
	PriceRef      *PriceRef `json:"price_ref,omitempty"`
}

type boundDTO struct {
	Dialect             string `json:"dialect"`
	InputBytes          int64  `json:"input_bytes,omitempty"`
	InputEnvelopeTokens int64  `json:"input_envelope_tokens,omitempty"`
	InputTokensEstimate int64  `json:"input_tokens_estimate"`
	InputTokensPriced   int64  `json:"input_tokens_priced"`
	InputSafetyBP       int64  `json:"input_safety_basis_points"`
	ContextLength       int64  `json:"context_length,omitempty"`
	MaxOutputTokens     int64  `json:"max_output_tokens"`
	MaxOutputSource     string `json:"max_output_source"`
	MaxOutputClamped    bool   `json:"max_output_clamped"`
	CatalogMaxOutput    int64  `json:"catalog_max_completion_tokens,omitempty"`
	Images              int64  `json:"images,omitempty"`
	Choices             int64  `json:"choices"`
	Requests            int64  `json:"requests"`
	WebSearches         int64  `json:"web_searches,omitempty"`
	ReasoningUnits      *int64 `json:"reasoning_units,omitempty"`
	AudioInputSeconds   int64  `json:"audio_input_seconds,omitempty"`
}

func snapshotOf(in Input, safetyBP int64, q Quote) []byte {
	requests := in.Units.Requests
	if requests <= 0 {
		requests = 1
	}
	snap := snapshotDTO{
		Version:        snapshotVersion,
		PricingVersion: q.PricingVersion,
		Lines:          canonicalLines(in.Catalog.Lines),
		Bound: boundDTO{
			Dialect:             string(in.Dialect),
			InputBytes:          in.Units.InputBytes,
			InputEnvelopeTokens: in.Config.inputEnvelopeTokens(in.Units.InputBytes),
			InputTokensEstimate: in.Units.InputTokens,
			InputTokensPriced:   q.EffectiveInputTokens,
			InputSafetyBP:       safetyBP,
			ContextLength:       in.Catalog.ContextLength,
			MaxOutputTokens:     q.EffectiveMaxOutputTokens,
			MaxOutputSource:     string(q.MaxOutputSource),
			MaxOutputClamped:    q.ClampedMaxOutputTokens,
			CatalogMaxOutput:    in.Catalog.MaxCompletionTokens,
			// The PRICED counts, not the caller's originals: the snapshot is the frozen
			// evidence a settlement is re-read against, so it has to record the shape
			// that was actually priced. An earlier version added the choices field to
			// the DTO and never assigned it, so every snapshot said `choices: 0` even
			// when the amount had been multiplied by n — leaving audit unable to
			// reconstruct the authorized shape.
			Images:            q.ImagesPricedCount,
			Choices:           q.ChoicesPricedCount,
			Requests:          requests,
			WebSearches:       in.Units.WebSearches,
			ReasoningUnits:    in.Units.ReasoningUnits,
			AudioInputSeconds: in.Units.AudioInputSeconds,
		},
		Amount:   q.Amount.StringFixed(Scale),
		Outcome:  string(q.Outcome),
		PriceRef: in.Ref,
	}
	if q.HoldRaised {
		snap.ServingAmount = q.HoldRaisedFrom.StringFixed(Scale)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil
	}
	return raw
}
