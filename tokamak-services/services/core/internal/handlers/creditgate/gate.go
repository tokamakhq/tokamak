package creditgate

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/billing"
)

// Deps is the gate's dependency set. Every member is a domain interface or a
// plain function, so the gate stays on the handlers side of the depguard fence.
type Deps struct {
	// Coordinator is the ADR-0002 §7 saga. It is a concrete domain type rather
	// than an interface because it IS the domain service; handlers calling domain
	// services directly is R1's shape.
	Coordinator *billingadmission.Coordinator

	// Subjects translates a verified numeric org id into the A0 BS-1 subject.
	//
	// IT IS NOT THE PAYER RESOLVER ANY MORE. The payer is the signed
	// `tokamak.billing.subject_id` claim (BS-3/PB-8/PB-9) — see principal(). This
	// port survives for the transition warning in unboundPayer, which names the
	// wallet the deleted org-id fallback would have debited so an operator can
	// size the affected population before raising the activation ceiling. It is
	// safe for it to be nil, and safe for it to fail: nothing it answers reaches a
	// money decision.
	Subjects billingadmission.SubjectResolver

	// Catalog resolves a model's full priced shape (lines plus token limits).
	Catalog pricing.CatalogSource

	// Enabled reports whether billing is switched on for this deployment at all.
	//
	// It is a FUNCTION rather than a bool because it is read per request and the
	// activation ceiling is a property of the live source, not a value copied at
	// wire time — and because the whole p99 story of this gate is that a DISABLED
	// deployment answers it without touching anything else.
	Enabled func() bool

	// Authority reports whether billing's per-org answer is acted on verbatim.
	// It is what distinguishes "fail closed on an unattributable request" from
	// "serve it exactly as the pre-billing system did".
	Authority func() bool

	// Reserver takes the usage-limit reservation on the paths the coordinator does
	// not: billing off process-wide, and billing on but this org not enrolled.
	//
	// The gate holds it so the RESERVATION happens in exactly one place regardless
	// of whether billing is on. When the coordinator admits, it reserves inside the
	// same transaction as the attempt row (AT-6); when it bypasses, there is no
	// transaction to join and the gate reserves directly. The alternative — each
	// producer branching on whether billing is enabled and calling a different pair
	// of functions in each arm — is the shape that leaves one arm untested, and the
	// untested arm leaks a reservation for the whole limit window.
	//
	// It is the SAME port the coordinator uses, deliberately: two reservation paths
	// through one port cannot disagree about what a reservation is, and the port is
	// substitutable, so a test can assert that a bypassed request still takes one.
	Reserver billingadmission.LimitReserver

	Ceiling billingceiling.Config

	// MaxImages clamps an image request's `n`. MaxWebSearches bounds the
	// per_web_search unit when a request enables search without declaring its own
	// limit.
	MaxImages   int64
	WebSearches int64

	// MaxChoices caps the OpenAI `n`. Zero disables the cap, which is safe only
	// because Compute prices whatever count it is given: the bound is still a bound,
	// it is just a larger one.
	MaxChoices int64

	// ── The settlement half (PR C2) ─────────────────────────────────────────

	// Settler is the AT-17 transaction. Like the coordinator it is the concrete
	// domain service rather than an interface, for the same reason: it IS the
	// domain, and a handler calling it directly is R1's shape.
	Settler *billingsettle.Settler

	// Usage is the pre-billing analytics recorder, and it is still here because the
	// BYPASSED path still needs it. A deployment with billing DISABLED must behave
	// exactly as it did before billing existed, which means the same estimated cost
	// and the same usage-limit finalize — so the gate keeps both tails and chooses
	// between them, rather than every producer branching on the mode.
	Usage *usagetracking.Service
	// PersistTimeout bounds the settlement tail. Zero takes the Responses producer's
	// own pre-existing bound, which is the value the default exists to preserve for
	// the four producers that had none.
	PersistTimeout time.Duration

	// Now is the clock the settlement is stamped with. Nil is time.Now.
	Now func() time.Time
}

// Gate is the admission seam.
type Gate struct {
	deps Deps
	log  zerolog.Logger
}

// New builds the gate.
func New(deps Deps, log zerolog.Logger) *Gate {
	if deps.Enabled == nil {
		// A gate that could not tell whether billing was on would have to guess, and
		// both guesses are wrong. Refusing to be optimistic: with no predicate the
		// gate is off, which is the pre-billing behaviour.
		deps.Enabled = func() bool { return false }
	}
	if deps.Authority == nil {
		deps.Authority = func() bool { return false }
	}
	if deps.MaxImages <= 0 {
		deps.MaxImages = 10
	}
	return &Gate{deps: deps, log: log.With().Str("component", "billing-credit-gate").Logger()}
}

// PricedWebSearches is the per_web_search bound THIS REQUEST's ceiling was
// computed for, so the producer that executes searches enforces exactly the number
// the hold covers.
//
// It is per-TICKET rather than a process-wide accessor, and that is the fix. An
// earlier version handed out the configured cap, so the loop enforced it even when
// billing was off, when the org was bypassed, and when the model's catalog carries
// no per_web_search line at all — turning legitimate searches into empty results
// for requests whose ceiling never charged for them.
//
// ZERO MEANS UNBOUNDED, which is the right answer for exactly those cases: if
// nothing was priced, there is nothing to enforce.
func (t Ticket) PricedWebSearches() int {
	if t.Bypassed() {
		return 0
	}
	return int(t.Quote.PricedUnits().WebSearches)
}

// Request is what a producer knows before it contacts a provider.
type Request struct {
	// Classification is the CI-enforced route classification. It is passed in
	// rather than looked up here so a producer cannot accidentally admit under
	// another's identity.
	Classification billingroute.Classification

	// Dialect selects the injected output default and the price units the request
	// can consume.
	Dialect billingceiling.Dialect

	// ModelKey is the PUBLIC model id, used for the catalog lookup. It must be the
	// id the catalog is keyed on, not the provider's own model string.
	ModelKey string

	// Catalog short-circuits the lookup when the producer has already resolved the
	// provider-model row. Both paths exist because they are genuinely different
	// situations: chat and messages hold the row by the time they gate, and the
	// Responses streaming path gates BEFORE any provider is selected (it has to —
	// that is the last point before the SSE stream opens).
	Catalog *pricing.Catalog

	// Prices are the serving offering's prices from the offering versions
	// (OfferingPricesOf), nil when PRICE_SOURCE is legacy. Authoritative
	// (offerings) they replace Catalog and the lookup; otherwise (shadow)
	// they are quoted beside them and only compared.
	Prices *OfferingPrices

	// ProviderKey names the provider the plan will contact first. Empty is
	// permitted only where the producer genuinely does not know yet; the
	// coordinator then refuses a credit-authorized admission, because the AZ-29
	// breaker cannot be evaluated without it.
	ProviderKey   string
	ProviderModel *string

	// Units is the countable request shape.
	Units billingceiling.Units

	// WebSearchEnabled says the request may perform server-side web searches, so
	// the per_web_search unit must be bounded even though the caller cannot say by
	// how many.
	//
	// It is a separate flag from Units.WebSearches because "the caller declared a
	// count" and "the caller enabled the capability without a count" need different
	// answers, and conflating them would apply the configured cap to EVERY request
	// against a search-priced model — over-reserving on ordinary traffic.
	WebSearchEnabled bool

	// RefuseChoicesAboveCap says the producer cannot reduce the outbound `n`, so a
	// count over the configured cap makes the request UNBOUNDABLE instead of being
	// clamped — which for a credit-authorized admission is a 422, and for an
	// uncharged one is nothing at all.
	//
	// Only passthrough sets it, and only because the bytes are the customer's:
	// clamping the price there would authorize the cap for a request that returns
	// the full count, and clamping the body would rewrite it, which is the one thing
	// passthrough promises not to do.
	RefuseChoicesAboveCap bool

	// UnboundableReason lets a producer report that IT could not establish a bound,
	// naming why. Non-empty makes the quote unboundable, exactly as an over-cap
	// choice count does — which for a credit-authorized admission is a 422 and for an
	// uncharged one is nothing at all.
	//
	// It exists because the producer sometimes knows something the ceiling cannot
	// see: passthrough reads cost-bearing fields out of a body the gate never
	// receives, and a field that is present but undecodable is positive evidence
	// that the request declares a bound this layer cannot compute.
	UnboundableReason string

	// Limit carries through what the existing usage-limit reservation needs, so the
	// reservation and the attempt commit in one transaction (AT-6).
	Limit billingadmission.LimitReserveRequest

	// ClientRequestID is the caller's optional, NON-unique correlation value
	// (A0 EX-5). It must never be used for idempotency or any money decision.
	ClientRequestID *string

	// ChargeExempt admits a request the platform will not charge for because the
	// organization's OWN provider key serves it (bring your own key,
	// domain/orgcredential). It is the bypass path — no attempt row, no hold, no
	// wallet — with one difference: the ceiling is still quoted, from Catalog
	// (the org's internal price), so the usage-limit reservation is taken at
	// that price and budgets keep working. A fallback to Tokamak capacity is a
	// SEPARATE admission without this flag, charged at list price.
	ChargeExempt bool
}

// Ticket is what a producer carries from admission through the provider call.
type Ticket struct {
	// ExecutionID is the A0 EX-1 canonical generation id, populated on EVERY
	// ticket — billed, shadowed and bypassed alike. It is the usage key (EX-3), and
	// a producer writes it onto its token_usage row unconditionally.
	ExecutionID uuid.UUID

	// Decision is the coordinator's answer. Bypassed means no attempt row exists
	// and the producer behaves exactly as it did before billing existed.
	Decision billingadmission.Decision

	// Quote is the ceiling that was computed, or the zero value on a bypassed
	// ticket. A producer that received a clamped output bound MUST apply it —
	// see ClampMaxOutputTokens.
	Quote billingceiling.Quote

	providerKey   string
	providerModel *string

	// dialect and units are the inputs the ceiling was computed from, kept so a
	// FALLBACK can be re-priced against its own catalog with the same request shape.
	// Without them the fallback would have to be dispatched on the primary's price,
	// which AT-13 forbids and which leaves the hold bounding the wrong provider.
	dialect billingceiling.Dialect
	units   billingceiling.Units

	// servedSnapshot and servedPricingVersion are the price lines the interaction
	// that actually ran was dispatched on. They are EMPTY until a fallback runs,
	// because until then the primary's quote is that interaction.
	//
	// They exist because settlement rates what happened, and after a fallback the
	// primary's snapshot is not the prices anything was served at. Rating a
	// fallback's usage at the primary's lines is a wrong charge in whichever
	// direction the two catalogs differ, and it also mis-keys the AZ-29 breaker:
	// AT-13 gives the fallback child its own pricing version precisely so a
	// mispriced fallback trips its own triple rather than a healthy route's.
	servedSnapshot       []byte
	servedPricingVersion string

	// shadow is set when PRICE_SOURCE=shadow quoted the request at the
	// offering versions; shadowSnapshot is that quote's snapshot, empty when
	// the offering has no sell price. Settlement re-rates the observed usage
	// at it and counts the difference. Never used for money.
	shadow         bool
	shadowSnapshot []byte
	// shadowLegacySnapshot is the legacy quote's snapshot the shadow
	// compared at admission, empty when unpriced: a bypassed ticket (billing
	// off, an exempt or unenrolled request) has no rating snapshot of its
	// own, and its settlement compares at this one.
	shadowLegacySnapshot []byte
	// shadowProducerChanged: shadowSnapshot is not the versions of the
	// upstream that served the request (OfferingPrices.ProducerChanged);
	// the settlement comparison is unavailable.
	shadowProducerChanged bool
}

// shadowState is PRICE_SOURCE=shadow's admission evidence, carried on the
// ticket to settlement (observeShadowAdmission).
type shadowState struct {
	on              bool
	snapshot        []byte
	legacySnapshot  []byte
	producerChanged bool
}

// carry puts s on t, a ticket admit returns, with the request's dialect the
// settlement rates the observed usage in. It changes nothing a ticket is
// charged, held or settled at.
func (s shadowState) carry(t Ticket, d billingceiling.Dialect) Ticket {
	if !s.on {
		return t
	}
	t.shadow, t.shadowSnapshot, t.shadowLegacySnapshot = true, s.snapshot, s.legacySnapshot
	t.shadowProducerChanged = s.producerChanged
	if t.dialect == "" {
		t.dialect = d
	}
	return t
}

// RatingSnapshot is the pricing snapshot a settlement must rate against, and the
// version that snapshot is.
//
// It is the FALLBACK's when one ran and the primary's otherwise, which is the
// AT-40 reading applied to the interaction that actually happened: the frozen
// version is frozen per provider interaction, not per attempt.
func (t Ticket) RatingSnapshot() ([]byte, string) {
	if len(t.servedSnapshot) > 0 {
		return t.servedSnapshot, t.servedPricingVersion
	}
	return t.Quote.Snapshot, t.Quote.PricingVersion
}

// Bypassed reports whether billing is inert for this request.
func (t Ticket) Bypassed() bool { return t.Decision.Bypassed || t.Decision.Attempt == nil }

// ReservationSettledByBilling reports whether the usage-limit reservation this
// request holds is finalized by a SETTLEMENT rather than by the producer.
//
// On an admitted attempt, every settlement — the one at the stream tail, the one
// after a non-streaming response, and the fenced finalizer's for an attempt that
// was stranded UNCERTAIN — finalizes the reservation at the figures it settled
// (Settler.commit, step 3). The producer's deferred lattice used to finalize it
// at the ADMISSION ESTIMATE whenever the request reached the provider and no
// in-handler settlement recorded usage — which is exactly every dispatch error
// with the client still connected, the paths AT-8 leaves to the finalizer. And
// FinalizeReservationGroup touches only rows still `reserved`, so once the
// producer had written the estimate the finalizer's correct figure was ignored
// forever. The producer therefore leaves the reservation alone whenever this is
// true; only a BYPASSED ticket, which no settlement will ever visit, is finalized
// at the estimate.
//
// The one lattice that applies it is passthrough.Forward's deferred exit
// (reservationExitFor): chat, messages, responses and the raw passthrough route
// all forward through it, so that defer is the producers' shared lattice rather
// than one of several. The image handler's own defer finalizes only when its
// record path did not, which is the same rule reached differently.
func (t Ticket) ReservationSettledByBilling() bool { return !t.Bypassed() }

// ReservationGroupID is the usage-limit reservation this request holds, from
// whichever side took it.
//
// One accessor AND one storage location, so a producer's compensating defer is
// identical in both modes: the coordinator and the gate both put their reservation
// on Decision.Limit. An earlier version had the gate keep its own field and the
// accessor choose between them, which is the shape where a later edit reads one and
// forgets the other — and the forgotten one leaks the reservation for the whole
// limit window.
func (t Ticket) ReservationGroupID() *string { return t.Decision.Limit.GroupID }

// UsageExecutionID hands the execution id to a usage row. Typed *uuid.UUID to
// match the column and UsageEvent; see Decision.UsageExecutionID.
func (t Ticket) UsageExecutionID() *uuid.UUID {
	if t.ExecutionID == uuid.Nil {
		return nil
	}
	id := t.ExecutionID
	return &id
}

// ClientRequestIDHeader is the request header a caller supplies its own
// correlation value on (A0 EX-5).
//
// It is NOT `X-Request-Id`. That header is core's own server-side correlation id,
// synthesized by middleware when the caller does not send one, and conflating the
// two would make every request carry a "caller-supplied" value the caller never
// supplied — which is the shape of a value somebody eventually keys on.
const ClientRequestIDHeader = "X-Client-Request-Id"

// maxClientRequestIDLen is the storage width of billing_attempts.client_request_id.
const maxClientRequestIDLen = 255

// clientRequestIDFrom reads the caller's correlation value, or nil.
//
// AN OVERSIZED OR UNPRINTABLE VALUE IS IGNORED, not truncated and not refused.
// Truncating would store a value the caller can never search for, which is worse
// than storing nothing; refusing would fail an inference request over a field
// that is explicitly optional and explicitly never an input to a money decision
// (A0 EX-5). Ignoring is the only option that cannot surprise anybody.
func clientRequestIDFrom(c *gin.Context) *string {
	if c == nil || c.Request == nil {
		return nil
	}
	v := strings.TrimSpace(c.GetHeader(ClientRequestIDHeader))
	if v == "" || len(v) > maxClientRequestIDLen {
		return nil
	}
	for _, r := range v {
		// Control characters have no business in a correlation value and would reach
		// a log line and an operator's terminal unescaped.
		if r < 0x20 || r == 0x7f {
			return nil
		}
	}
	return &v
}

// GenerationIDHeader is the response header every producer publishes the
// canonical generation id on (plan §4.6, "returned in response metadata").
//
// A HEADER IN ADDITION TO THE BODY FIELDS, because two producers have no body
// field to put it in and never will:
//
//   - PASSTHROUGH forwards the provider's bytes unaltered. That is the endpoint's
//     entire contract; adding a member would make it a transforming endpoint with
//     a misleading name.
//   - The DIRECT Anthropic stream forwards the provider's own SSE events, and its
//     `message_start` is upstream's object rather than one this build composes.
//
// A header is outside the body, so neither promise is broken, and it is set at
// ADMISSION — before any byte of any response has been written — so it is present
// on a stream from the first frame and on a passthrough forward before the
// upstream's own headers are copied over it (they are Added, not Set, so nothing
// collides).
const GenerationIDHeader = "X-Tokamak-Execution-Id"

// publishGenerationID puts the canonical generation id on the response.
//
// It is deliberately silent when the response has already started: a header set
// after WriteHeader is a header nobody receives, and pretending otherwise would
// make a debugging aid into a lie. In practice admission always precedes the
// first write — that is the point of admission.
func publishGenerationID(c *gin.Context, t Ticket) {
	if c == nil || c.Writer == nil || c.Writer.Written() {
		return
	}
	if id := t.GenerationID(); id != "" {
		c.Writer.Header().Set(GenerationIDHeader, id)
	}
}

// Budget headroom headers. Set at admission, before the first byte, so a
// streamed response carries them too. They report the tightest blocking USD
// budget after this request's own reservation, so an agent can show what is
// left and slow down before the 429.
const (
	BudgetRemainingHeader = "X-Tokamak-Budget-Remaining"
	BudgetResetHeader     = "X-Tokamak-Budget-Reset"
)

func publishBudgetHeadroom(c *gin.Context, h *billingadmission.BudgetHeadroom) {
	if h == nil || c == nil || c.Writer == nil || c.Writer.Written() {
		return
	}
	c.Writer.Header().Set(BudgetRemainingHeader, h.RemainingUSD.StringFixed(6))
	if !h.ResetAt.IsZero() {
		c.Writer.Header().Set(BudgetResetHeader, h.ResetAt.UTC().Format(time.RFC3339))
	}
}

// GenerationID renders the execution id for the CUSTOMER — the value plan §4.6
// returns in response metadata and `GET /v1/generation?id=` takes.
//
// It answers "" rather than a zero uuid when there is none, and that is the whole
// reason it exists instead of a bare `.String()` at seven call sites: a rendered
// `00000000-0000-0000-0000-000000000000` looks exactly like an id, and a client
// that stored one would query a generation that can never exist. Empty is
// omitted by every dialect's `omitempty`, so the absent case simply says nothing.
//
// A zero id means the gate never minted one — no producer path does that today,
// since the ticket carries an execution id on the bypassed path too, but a
// producer that constructs a zero Ticket in a test or a future degraded mode
// should publish silence rather than a lie.
func (t Ticket) GenerationID() string {
	if t.ExecutionID == uuid.Nil {
		return ""
	}
	return t.ExecutionID.String()
}

// ClampMaxOutputTokens reports the output bound the producer MUST put on the
// outbound request, and whether it has to.
//
// THE SECOND RETURN IS TRUE FOR AN INJECTED DEFAULT AS WELL AS FOR A CLAMP, and
// that distinction was a systematic money leak in the first version of this
// method. It returned Quote.ClampedMaxOutputTokens, which is true only when the
// caller asked for MORE than the model can produce — so a request that declared no
// output limit at all was priced at the injected 4096 default and then forwarded
// with no limit, leaving the provider bounded only by its own native maximum while
// the hold was bounded by 4096. rated_actual then exceeds authorized_amount on
// essentially every such request: AT-28d caps the customer debit, the platform eats
// the difference, and AZ-29 trips the breaker and takes the route offline.
//
// A producer that ignores a true return has broken the ceiling.
//
// It reports false for passthrough even when a bound exists, because nothing may
// be changed on a byte-for-byte forward — there the bound holds because it IS the
// provider's own declared maximum.
func (t Ticket) ClampMaxOutputTokens() (int64, bool) {
	if t.Bypassed() || t.Quote.EffectiveMaxOutputTokens <= 0 {
		return 0, false
	}
	return t.Quote.EffectiveMaxOutputTokens, t.Quote.MustApplyMaxOutputTokens
}

// ClampChoices reports the completion multiplicity the ceiling covers, and
// whether the producer must reduce the outbound `n` to it.
//
// Same rule as the output bound and the same consequence: `n` multiplies the
// billable output, so sending a larger one than was priced exceeds the hold by
// that factor.
func (t Ticket) ClampChoices() (int64, bool) {
	if t.Bypassed() || t.Quote.ChoicesPricedCount <= 0 {
		return 0, false
	}
	return t.Quote.ChoicesPricedCount, true
}

// Admit runs the plan §4.7 truth table for one request.
//
// THE ORDER OF THE STEPS IS THE DESIGN, and each step is placed where it is for a
// reason that costs something if moved:
//
//  1. IS BILLING ON AT ALL. Answered first, from a local predicate, with no
//     lookup and no I/O. The default deployment therefore pays one function call
//     and one UUID mint for the whole of this gate, which is what keeps the
//     pre-flight p99 budget of plan §4.3 honest for everyone who has not enabled
//     billing.
//  2. THE CEILING. Before the subject, because AZ-27's 422 is a statement about
//     the REQUEST and does not depend on who is asking: refusing it after an org
//     lookup would make an unpriceable request's answer depend on the caller's
//     provisioning state.
//  3. THE SUBJECT. Only now, and its failure is interpreted against the ceiling's
//     answer — which is what implements the plan §4.7 "legacy unbound key: free
//     only" row.
//  4. THE COORDINATOR. Everything after this point is ADR-0002's, including the
//     compensation lattice.
//
// A nil error means proceed. A *RefusalError is a differentiated refusal to render
// with WriteAdmissionRefusal; a *usagelimits.LimitExceededError is the existing 429;
// anything else is an infrastructure failure for the producer's normal error path.
func (g *Gate) Admit(ctx context.Context, c *gin.Context, req Request) (Ticket, error) {
	// Team attribution comes only from the signed credential, never a nominated
	// team or current membership. This covers billing-enabled and bypass paths.
	req.Limit.TeamID = nil
	if c != nil && c.Request != nil {
		req.Limit.TeamID = usagetracking.PrincipalTeamID(c.Request.Context())
	}
	usagelimitguard.ApplyAgentTags(c, &req.Limit.Agent, &req.Limit.Tags, &req.Limit.MalformedTagKeys)
	ticket, err := g.admit(ctx, c, req)
	if err == nil {
		publishGenerationID(c, ticket)
		publishBudgetHeadroom(c, ticket.Decision.Limit.Headroom)
		return ticket, nil
	}
	// EVERY ERROR LEAVING THIS METHOD IS EITHER A RENDERABLE REFUSAL OR THE TYPED
	// USAGE-LIMIT BREACH. Nothing else escapes, and that is a money fix rather than
	// tidiness.
	//
	// The producers' error ladders do not have a branch for "the gate failed", and
	// what they do with an unrecognised error is worse than dropping it: the chat
	// route falls through to BuildFallbackResponse and answers 200 with a synthetic
	// assistant message, and the messages route treats a non-nil error as "the
	// handler already wrote the response" and returns having written nothing at all.
	// So a database failure while inserting the attempt row would have been delivered
	// to the customer as model output, or as an empty 200 — failure reported as
	// success, which is exactly what this codebase guards against everywhere else.
	//
	// Wrapping here rather than adding a branch to five ladders is deliberate: the
	// gate knows which of its failures are refusals, and a producer that forgot the
	// branch would reintroduce the hole silently.
	if _, isRefusal := Refused(err); isRefusal {
		return Ticket{}, err
	}
	var breach *usagelimits.LimitExceededError
	if errors.As(err, &breach) {
		return Ticket{}, err
	}
	g.log.Error().Err(err).
		Str("producer", string(req.Classification.Producer)).
		Msg("admission failed for an infrastructure reason; answering 503 rather than letting " +
			"the producer's error ladder turn it into a success")
	return Ticket{}, &RefusalError{Refusal: lookup(billingadmission.CodeBillingUnavailable,
		"admission could not be completed: "+err.Error())}
}

// admit is Admit's body. See Admit for why its errors are wrapped on the way out.
func (g *Gate) admit(ctx context.Context, c *gin.Context, req Request) (Ticket, error) {
	if g == nil || g.deps.Coordinator == nil {
		// NO GATE WIRED: behave exactly as before billing existed.
		//
		// This is the state the handler constructors document as supported, and it is
		// reachable in tests that build a handler directly. An earlier version
		// returned an error here, which contradicted that documentation and would have
		// failed every request in such a build.
		//
		// The execution id is minted with uuid.New rather than through the
		// coordinator, which is the SAME value MintExecutionID produces when its id
		// source is absent — so this is not a second minter, it is the same fallback
		// reached one level up. No attempt row exists to key anything on either way.
		return Ticket{
			ExecutionID: uuid.New(),
			Decision:    billingadmission.Decision{Proceed: true, Bypassed: true},
		}, nil
	}
	if req.Classification.Producer == "" {
		// AT-41: an attempt with no producer is unmetered spend. A gate that admitted
		// without one would make the route-conformance registry advisory.
		return Ticket{}, fmt.Errorf("creditgate: a gated request must carry its route " +
			"classification (AT-41)")
	}

	// The caller's correlation value, read ONCE for all five producers.
	//
	// It is captured here rather than in each producer because it is a property of
	// the REQUEST, not of a dialect, and five copies of a header read is five
	// chances for one dialect to silently not support the search
	// `GET /v1/generations?client_request_id=` promises.
	//
	// A producer that already set the field wins: the header is a default, not an
	// override, so a future producer that learns the value from the request body
	// keeps it.
	if req.ClientRequestID == nil {
		req.ClientRequestID = clientRequestIDFrom(c)
	}

	// PRICE_SOURCE=shadow: the offering quote beside the legacy one, counted
	// and kept for the settlement's comparison, never admitted at.
	// Observed BEFORE the request's charge eligibility is decided, so an
	// organization's own key, billing off and an exempt request are compared
	// too: the soak measures the traffic, not only its charged share. EVERY ticket admission returns carries it, through this one
	// step, whichever branch below produced it.
	shadow := g.observeShadowAdmission(req)
	t, err := g.admitPriced(ctx, c, req)
	if err != nil {
		return t, err
	}
	return shadow.carry(t, req.Dialect), nil
}

// admitPriced is admit after the shadow observation: the charge eligibility,
// the ceiling, the subject and the coordinator. It never touches the shadow
// state; admit carries it on whatever ticket this returns.
func (g *Gate) admitPriced(ctx context.Context, c *gin.Context, req Request) (Ticket, error) {
	// ── 0. The org's own key serves it: meter, reserve, charge nothing. ──────
	if req.ChargeExempt {
		if quote, err := g.quote(req); err == nil && quote.Boundable() {
			req.Limit.EstimatedCostUSD = &quote.Amount
		}
		req.Limit.OrgKey = true
		reserveStart := time.Now()
		t, err := g.bypass(ctx, req)
		observeLimitReserve(c, reserveStart, err)
		return t, err
	}

	// ── 1. Billing off: mint the id, reserve the limit, do nothing else. ─────
	if !g.deps.Enabled() {
		reserveStart := time.Now()
		t, err := g.bypass(ctx, req)
		observeLimitReserve(c, reserveStart, err)
		return t, err
	}

	// ── 2. The ceiling. ─────────────────────────────────────────────────────
	//
	// An UNAVAILABLE catalog is not an error here: it produces an unboundable quote
	// and the coordinator refuses only if the admission kind needs a bound. What it
	// changes is the CODE — an unreadable catalog is a retryable 503 rather than the
	// non-retryable 422 an unpriced model gets — so the distinction is carried
	// rather than collapsed.
	quote, err := g.quote(req)
	catalogUnavailable := errors.Is(err, errCatalogUnavailable)
	if err != nil && !catalogUnavailable {
		return Ticket{}, err
	}
	// Reserve the priced ceiling against monetary budgets as well as the
	// wallet. These remain separate reservations and refusal types.
	if quote.Boundable() {
		req.Limit.EstimatedCostUSD = &quote.Amount
	}

	// ── 3. The subject. ─────────────────────────────────────────────────────
	subject, credential, err := g.principal(ctx, c)
	if err != nil {
		return g.unattributable(ctx, req, quote, err)
	}

	// ── 4. The coordinator. ─────────────────────────────────────────────────
	authorizeStart := time.Now()
	dec, err := g.deps.Coordinator.Admit(ctx, billingadmission.AdmitRequest{
		BillingSubjectID:  subject,
		CredentialID:      credential,
		ClientRequestID:   req.ClientRequestID,
		Classification:    req.Classification,
		MaxAmount:         quote.Amount,
		CostIsBoundable:   quote.Boundable(),
		UnboundableReason: quote.Problem,
		// An unreadable catalog is RETRYABLE; an unpriced model is not. Both are
		// unboundable, and only the coordinator knows whether being unboundable
		// matters for this org's mode — so the distinction travels with the flag
		// rather than being decided before the mode is known.
		UnboundableIsTransient: catalogUnavailable,
		PricingVersion:         quote.PricingVersion,
		Limit:                  req.Limit,
		FreeModel:              quote.Free(),
		ProviderKey:            req.ProviderKey,
	})
	observeCreditAuthorize(c, authorizeStart, dec, err)
	if err != nil {
		return Ticket{}, err
	}
	switch {
	case dec.LimitExceeded():
		// The existing typed error, rendered by the existing 429 writer with its
		// existing rate-limit headers. A usage limit and a credit limit are different
		// facts with different remedies.
		return Ticket{}, dec.Limit.Err
	case !dec.Proceed:
		if dec.Refusal != nil {
			g.log.Warn().Str("event", "billing_admission_refused").
				Str("request_id", c.GetString("request_id")).
				Str("billing_subject_id", subject).Str("model", req.ModelKey).
				Str("code", dec.Refusal.Code).Str("reason", dec.Refusal.Detail).
				Msg("billing admission refused")
		}
		return Ticket{}, &RefusalError{Refusal: dec.Refusal}
	case dec.Bypassed:
		// THE PER-ORG DISABLED CASE, and it needs the reservation taken here.
		//
		// The coordinator's DISABLED branch returns before it opens its transaction —
		// correctly, because there is nothing to write — which means it also reserves
		// nothing. The gate's own bypass() only runs when billing is off
		// PROCESS-wide, so an enabled deployment serving an org billing reports as
		// DISABLED fell between the two and reserved nothing at all: usage limits
		// silently switched off for every unenrolled org, which in a staged rollout is
		// most of them.
		//
		// The execution id from the coordinator is carried through rather than
		// re-minted, so there is still exactly one minter.
		reserveStart := time.Now()
		t, err := g.reserveForBypass(ctx, req, dec.ExecutionID)
		observeLimitReserve(c, reserveStart, err)
		return t, err
	}

	return Ticket{
		ExecutionID:   dec.ExecutionID,
		Decision:      dec,
		Quote:         quote,
		providerKey:   req.ProviderKey,
		providerModel: req.ProviderModel,
		dialect:       req.Dialect,
		units:         quote.PricedUnits(),
	}, nil
}

// bypass is the pre-billing path: mint the execution id, take the usage-limit
// reservation, contact nothing.
//
// The RESERVATION IS TAKEN HERE, not skipped, and that is the whole reason this
// helper exists rather than a one-line return. The coordinator's DISABLED branch
// returns before it opens its transaction, so nothing in the billing stack
// reserves — and a gate that simply returned "proceed" would have silently turned
// usage limits off for every deployment that has not enabled billing, which is all
// of them.
func (g *Gate) bypass(ctx context.Context, req Request) (Ticket, error) {
	return g.reserveForBypass(ctx, req, g.deps.Coordinator.MintExecutionID())
}

// reserveForBypass takes the usage-limit reservation for a request that will not
// be billed, under an execution id that has already been minted.
//
// It serves BOTH bypass routes — billing off process-wide, and billing on but this
// org not enrolled — because they need identical behaviour and having two copies is
// how one of them ended up reserving nothing.
func (g *Gate) reserveForBypass(ctx context.Context, req Request, executionID uuid.UUID) (Ticket, error) {
	t := Ticket{
		ExecutionID: executionID,
		Decision:    billingadmission.Decision{Proceed: true, Bypassed: true},
	}
	if g.deps.Reserver == nil {
		return t, nil
	}
	res, err := g.deps.Reserver.Reserve(ctx, req.Limit)
	if err != nil {
		return Ticket{}, err
	}
	if !res.Allowed {
		// A breach comes back as the typed *usagelimits.LimitExceededError on
		// LimitReservation.Err, and is returned unchanged so the existing 429 writer
		// renders it with its existing rate-limit headers.
		if res.Err != nil {
			return Ticket{}, res.Err
		}
		return Ticket{}, fmt.Errorf("creditgate: the usage-limit reservation was refused " +
			"without a typed reason")
	}
	// The reservation travels on the Decision, exactly where the coordinator puts
	// its own — so Ticket.ReservationGroupID has one place to look and a producer's
	// compensating defer cannot read the wrong one.
	t.Decision.Limit = res
	return t, nil
}

// quote computes the ceiling.
//
// IT NO LONGER REFUSES. An unboundable request comes back as a Quote whose Outcome
// is OutcomeUnboundable, and the COORDINATOR decides what that means — because
// whether it means anything depends on the admission kind, which only the
// coordinator knows.
//
// The previous version returned the 422 straight from here, which put it ahead of
// the per-org activation lookup and so applied it to orgs the truth table says to
// serve: an unenrolled (DISABLED) or shadowed org whose model happened to be
// unpriced was refused 422, when plan §4.7 row 1 says its request is allowed and
// not charged. AZ-27's refusal exists to stop an unbounded HOLD being taken, so it
// belongs where the decision to take a hold is made.
func (g *Gate) quote(req Request) (billingceiling.Quote, error) {
	cat, ok, err := g.catalogFor(req)
	var floor decimal.Decimal
	var ref *billingceiling.PriceRef
	if p := req.Prices; p != nil && p.Authoritative {
		// PRICE_SOURCE=offerings: the serving offering's sell price, the hold
		// raised to the dearest offering the router may pick, and the
		// versions recorded on the snapshot.
		floor = g.holdFloor(req, p.Holds)
		r := p.Ref
		ref = &r
	}
	return g.quoteCatalog(req, cat, ok, err, floor, ref, true)
}

// holdFloor is the highest priced ceiling of the request over holds, the
// sell prices of the offerings the router may pick. An unboundable
// or free one raises nothing: it is a candidate admission could not price
// either, and routing never falls back to it under this hold.
func (g *Gate) holdFloor(req Request, holds []pricing.Catalog) decimal.Decimal {
	floor := decimal.Zero
	for _, hold := range holds {
		q, err := g.quoteCatalog(req, hold, hold.Priced(), nil, decimal.Zero, nil, false)
		if err == nil && q.Outcome == billingceiling.OutcomePriced && q.Amount.GreaterThan(floor) {
			floor = q.Amount
		}
	}
	return floor
}

// shadowQuote is what the request would be admitted at from the offering
// versions (PRICE_SOURCE=shadow), computed beside the legacy quote and
// never used for money: hold is quoted at the offering offerings
// would serve (Prospective) raised to the dearest prospective candidate,
// as offerings admits it; served is the served offering's own sell price
// and versions, whose snapshot the settlement comparison rates the usage
// that offering produced at, never a replacement's.
func (g *Gate) shadowQuote(req Request) (hold, served billingceiling.Quote) {
	p := req.Prices
	ref := p.Ref
	served, _ = g.quoteCatalog(req, p.Catalog, p.Catalog.Priced(), nil, decimal.Zero, &ref, false)
	if p.Prospective == nil {
		hold, _ = g.quoteCatalog(req, p.Catalog, p.Catalog.Priced(), nil, g.holdFloor(req, p.Holds), &ref, false)
		return hold, served
	}
	hold, _ = g.quoteCatalog(req, *p.Prospective, p.Prospective.Priced(), nil, g.holdFloor(req, p.Holds), nil, false)
	return hold, served
}

// observeShadowAdmission is PRICE_SOURCE=shadow's comparison of the
// admission ceiling: the legacy quote (what admission uses) against the
// offering one (compared only), counted for every request that carries
// shadow prices. It returns the evidence settlement compares with: both
// snapshots, each empty when its side is unpriced. Nothing it computes
// reaches money.
func (g *Gate) observeShadowAdmission(req Request) shadowState {
	p := req.Prices
	if p == nil || p.Authoritative {
		return shadowState{}
	}
	legacy, err := g.quote(req)
	if err != nil {
		legacy = billingceiling.Quote{Outcome: billingceiling.OutcomeUnboundable}
	}
	hold, served := g.shadowQuote(req)
	observeShadowHold(legacy, hold)
	s := shadowState{on: true, producerChanged: p.ProducerChanged}
	if legacy.Boundable() {
		s.legacySnapshot = legacy.Snapshot
	}
	if served.Boundable() {
		s.snapshot = served.Snapshot
	}
	return s
}

// observeShadowHold counts the shadow comparison of the admission ceiling:
// the legacy quote (used) against the offering one (compared only). Two
// sides with no ceiling are no comparison at all: unavailable, never a
// match.
func observeShadowHold(legacy, offering billingceiling.Quote) {
	switch {
	case legacy.Boundable() && offering.Boundable():
		inferencemetrics.ObservePriceShadowAmounts(inferencemetrics.PriceStageHold, legacy.Amount, offering.Amount)
	case legacy.Boundable():
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultOfferingUnpriced)
	case offering.Boundable():
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultLegacyUnpriced)
	default:
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultUnavailable)
	}
}

// quoteCatalog computes the ceiling of req at cat (ok false: unpriced; err:
// the catalog could not be read), raised to floor and recording ref.
// logClamps is false for the extra quotes of the hold and the shadow, so a
// clamp is logged once per request.
func (g *Gate) quoteCatalog(req Request, cat pricing.Catalog, ok bool, err error, floor decimal.Decimal, ref *billingceiling.PriceRef, logClamps bool) (billingceiling.Quote, error) {
	if err != nil {
		// A catalog read failure DOES NOT REFUSE HERE, and the reason is the same
		// one that moved the 422 to the coordinator: whether a price is needed at all
		// depends on the admission kind, which only the coordinator knows.
		//
		// Refusing here 503'd every request for a per-org DISABLED or SHADOW subject
		// during a pricing-database blip — neither of which needs a priced hold, and
		// both of which the truth table says to serve. In a staged rollout that is
		// most of the traffic, so a read blip on one table became a near-total outage.
		//
		// So it comes back as an unboundable quote that is RETRYABLE, and the
		// coordinator refuses 503 only when the kind requires a bound.
		return billingceiling.Quote{
			Outcome:        billingceiling.OutcomeUnboundable,
			PricingVersion: billingceiling.PricingVersionOf(nil),
			Problem: "the price catalog could not be read, so the cost of this request " +
				"cannot be bounded",
		}, errCatalogUnavailable
	}
	if !ok {
		return billingceiling.Quote{
			Outcome: billingceiling.OutcomeUnboundable,
			// A pricing version is required even here: AdmitRequest.validate refuses an
			// admission without one (a settlement rated at a different version is a
			// different financial statement), and an unpriced model still has to reach
			// the coordinator so the truth table can decide whether being unpriced
			// matters for this org's mode. The version of an empty line set is a stable
			// hash, which is the honest value — this model is priced by nothing.
			PricingVersion: billingceiling.PricingVersionOf(nil),
			Problem: fmt.Sprintf("model %q has no usable price in the catalog, so the cost of "+
				"this request cannot be bounded", req.ModelKey),
		}, nil
	}

	units := req.Units
	if units.Requests <= 0 {
		units.Requests = 1
	}
	// CHOICE MULTIPLICITY, clamped rather than refused, for the same reason the
	// image count is: `n` multiplies the billable output, so an unbounded one is an
	// unbounded cost — but the fix is one integer, and serving the capped number is
	// a result the caller can act on where a 422 would not be.
	if units.Choices <= 0 {
		units.Choices = 1
	}
	//
	// UNBOUNDABLE, not clamped, for the one producer that cannot rewrite its own
	// outbound request. Passthrough forwards the customer's bytes unchanged, so
	// clamping the PRICE while forwarding the original `n` would authorize the cap
	// for a request that returns the full count — the exact under-bound AZ-27 exists
	// to prevent — and clamping the BODY would break the byte-for-byte promise.
	unboundable := req.UnboundableReason
	if g.deps.MaxChoices > 0 && units.Choices > g.deps.MaxChoices {
		if req.RefuseChoicesAboveCap {
			// Reported as an unboundable QUOTE rather than refused outright, for the same
			// reason the catalog-read failure below is: whether a bound is needed at all
			// depends on the admission kind, and only the coordinator knows it. Refusing
			// here would 422 a SHADOW or unenrolled org's request, which the truth table
			// says to serve — it is observed, never charged, so its `n` costs nothing to
			// leave unbounded.
			unboundable = fmt.Sprintf(
				"this request asks for %d completions and the configured per-request maximum "+
					"is %d; a byte-for-byte forwarded request cannot have its count reduced, so "+
					"it cannot be served at a bounded cost", units.Choices, g.deps.MaxChoices)
		} else {
			if logClamps {
				g.log.Warn().
					Int64("requested_choices", units.Choices).
					Int64("cap", g.deps.MaxChoices).
					Msg("clamping the completion count to the configured per-request cap; `n` " +
						"multiplies the billable output, so an unbounded count is an unbounded " +
						"cost (AZ-27)")
			}
			units.Choices = g.deps.MaxChoices
		}
	}
	if req.Dialect == billingceiling.DialectImages {
		if units.Images <= 0 {
			units.Images = 1
		}
		if units.Images > g.deps.MaxImages {
			// CLAMPED, not refused. /v1/images/* validates nothing about `n` today, so
			// an over-large count is a caller mistake rather than an attack, and serving
			// the capped number is the behaviour a caller can act on — a 422 would tell
			// them their request shape is unbillable when the fix is one integer.
			if logClamps {
				g.log.Warn().
					Int64("requested_images", units.Images).
					Int64("cap", g.deps.MaxImages).
					Msg("clamping the image count to the configured per-request cap; an unbounded " +
						"count is an unbounded cost (AZ-27)")
			}
			units.Images = g.deps.MaxImages
		}
	}
	if req.WebSearchEnabled && units.WebSearches <= 0 && g.deps.WebSearches > 0 {
		// Applied only when the request ENABLED the capability, and only bites when
		// the catalog actually charges for the unit (Compute ignores a count for a
		// unit with no price line). Both conditions matter: without the first, every
		// ordinary request against a search-priced model would reserve five searches
		// it cannot perform.
		units.WebSearches = g.deps.WebSearches
	}

	quote := billingceiling.Compute(billingceiling.Input{
		Dialect: req.Dialect,
		Catalog: billingceiling.Catalog{
			Lines:               cat.Lines,
			MaxCompletionTokens: cat.MaxCompletionTokens,
			ContextLength:       cat.ContextLength,
		},
		Units:     units,
		Config:    g.deps.Ceiling,
		HoldFloor: floor,
		Ref:       ref,
	})
	// ONLY A PRICED QUOTE IS OVERRIDDEN, and the two outcomes left alone are left
	// alone for opposite reasons.
	//
	// UNBOUNDABLE is already the answer, so there is nothing to say. FREE is the
	// important one: the catalog priced every unit this request consumes at zero, so
	// there is no amount for a bound to bound. Overriding it would have turned a
	// genuinely free row into a 422 — the request would go through
	// FREE_STATUS_APPROVED and be charged nothing either way, so a cap on the
	// billable count has nothing to protect. That is the three-way outcome earning
	// its keep: "priced at zero" and "priced by nobody" produce the same number and
	// must not produce the same decision.
	if unboundable != "" && quote.Outcome == billingceiling.OutcomePriced {
		// The pricing version is kept: AdmitRequest.validate requires one even for a
		// refusal, and the honest value is the version this request WOULD have been
		// rated at.
		quote = billingceiling.Quote{
			Outcome:        billingceiling.OutcomeUnboundable,
			PricingVersion: quote.PricingVersion,
			Snapshot:       quote.Snapshot,
			Problem:        unboundable,
		}
	}
	return quote, nil
}

func (g *Gate) catalogFor(req Request) (pricing.Catalog, bool, error) {
	if p := req.Prices; p != nil && p.Authoritative {
		// THE SERVING OFFERING'S SELL PRICE, AND NOTHING ELSE. An
		// offering with no sell price is not priced: it never borrows the
		// key's other rows' rate as the legacy lookup below does, so a
		// credit-authorized request on it is refused 422 rather than charged
		// another offering's price.
		return p.Catalog, p.Catalog.Priced(), nil
	}
	if req.Catalog != nil && req.Catalog.Priced() {
		return *req.Catalog, true, nil
	}
	if g.deps.Catalog == nil || req.ModelKey == "" {
		return pricing.Catalog{}, false, nil
	}
	return g.deps.Catalog.LookupCatalog(req.ModelKey)
}

// principal resolves the billing subject and the credential identity.
//
// THE PAYER IS THE SIGNED `tokamak.billing.subject_id` CLAIM AND NOTHING ELSE.
// It is NOT derived from `tokamak.principal.organization_id`, and the difference
// is a cost-shifting hole rather than a stylistic preference:
//
// Auth resolves the subject through an ADMISSIBILITY subquery, not a join on
// `users.active_organization_id` (services/auth/.../postgres/store.go,
// `sessionIdentityColumns`). The subject is emitted only while an ACTIVE
// membership in a live, non-archived org still exists; when it does not, auth
// emits an EMPTY SUBJECT — and deliberately leaves the numeric organization_id
// alone, because that claim is the RBAC/analytics scope (PB-8) and narrowing it
// would change authorization rather than billing.
//
// So `organization_id` present + subject absent is auth's FAIL-CLOSED ANSWER,
// and the shape it takes in practice is a user removed from the org they were
// last active in: `users.active_organization_id` survives the removal
// (membership_sync.go does not clear it), the `/v1/chat/` policy row declares no
// permission so nothing re-checks membership, and translating the numeric claim
// here converted that answer into a charge against a wallet the caller no longer
// belongs to — indefinitely, on the one path with no RBAC check to catch it. The
// same credential on `GET /v1/billing/credits` is refused 503
// `principal_provisioning` by billing's own resolver: the money service refused
// to name the payer while core charged it.
//
// An absent claim therefore returns billing.ErrSubjectUnresolvable — the
// UNBOUND-PRINCIPAL sentinel — so unattributable() applies the plan §4.7 /
// contract PB-3 row it already owns: free-models-only, and 503
// `principal_provisioning` for a paid request under AUTHORITY. Nothing in either
// arm debits a wallet, which is the whole point.
//
// `Deps.Subjects` survives for ONE job, and it is not deciding the payer: it
// names, in the transition warning below, the wallet the deleted fallback would
// have debited. See unboundPayer.
func (g *Gate) principal(ctx context.Context, c *gin.Context) (subject, credential string, err error) {
	if c == nil {
		return "", "", fmt.Errorf("creditgate: no request context, so no verified principal")
	}
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		return "", "", fmt.Errorf("creditgate: no verified principal on the request")
	}
	credential = credentialID(ar.Principal)
	// Read EXACTLY, with no normalisation beyond the trim the JWT reader already
	// applied (accept_gateway_jwt.go). BS-2 makes the subject opaque and
	// case-sensitive, so anything more would validate one string and bill another.
	if subject = strings.TrimSpace(ar.Principal.BillingSubjectID); subject != "" {
		return subject, credential, nil
	}
	return "", credential, g.unboundPayer(ctx, ar.Principal)
}

// unboundPayer is the fail-closed answer for a principal whose signed payer
// claim is absent, plus the ONE-RELEASE TRANSITION WARNING for it.
//
// # Why a warning and not a feature flag
//
// The staged-rollout switch for this behaviour ALREADY EXISTS and is the
// activation ceiling: unattributable() serves these requests exactly as the
// pre-billing system did (unbilled, with the usage-limit reservation still
// taken) until a deployment sets the ceiling to AUTHORITY. A second flag would
// mean two switches with "charge the wrong organization" as one of the states
// between them, and a flag whose off position re-enables a cost-shifting hole is
// a flag that never gets turned on.
//
// What an operator actually needs before flipping the ceiling is the SIZE of the
// affected population and the identities in it, so that is what this logs — at
// WARN, with a stable event name, and only when `organization_id` is present.
// A principal with no organization at all reached the same sentinel before this
// change, so there is nothing new to warn about; a principal WITH one is exactly
// the case the old fallback silently charged.
//
// NO I/O. The first cut also looked up the wallet the deleted fallback would
// have debited, to put it on the line — a synchronous, untimed store call on
// every request from this population, on the admission hot path, for a log
// field. The numeric organization id is on the line and is the same fact one
// join away; an operator sizing the population has it, and a degraded store no
// longer adds latency to exactly the requests that are already being refused.
func (g *Gate) unboundPayer(_ context.Context, p contract.Principal) error {
	if p.OrgID > 0 {
		g.log.Warn().
			Str("event", "billing.payer_claim_absent").
			Str("principal", credentialID(p)).
			Int64("organization_id", p.OrgID).
			Msg("this principal carries a numeric organization but no signed billing-subject " +
				"claim, so it is not an admissible payer for that organization (auth emits an empty " +
				"subject when the active membership is gone). Paid requests are refused " +
				"principal_provisioning under AUTHORITY; core no longer derives the payer from the " +
				"numeric claim (BS-3/PB-8/PB-9)")
	}
	return fmt.Errorf("%w: the delegation token carries no %s claim",
		billing.ErrSubjectUnresolvable, billingcontract.ClaimBillingSubjectID)
}

// credentialID is the A0 PB-7 inference-capable principal identity.
//
// IT IS THE PRINCIPAL, NOT THE API KEY, AND THAT IS A KNOWN GAP RATHER THAN A
// CHOICE. The delegation JWT carries `tokamak.principal.type` and a numeric
// subject; it does NOT carry the canonical api-key id — that claim arrives with
// A2a, which adds the key class and the canonical key id to the token. Until then
// the best verified identity core holds for an api-key caller is the owning user,
// so the value is `<type>:<id>`.
//
// It is safe to record what we have because nothing keys money on it: the money
// key is charge_event_id and the attribution key is billing_subject_id. This field
// is for attribution and support ("which credential made this call"), so an
// identity at user granularity is less useful than one at key granularity but is
// not wrong. What would be wrong is inventing a key id, or leaving the field empty
// — the coordinator requires it precisely so that an attempt always names some
// principal.
func credentialID(p contract.Principal) string {
	t := string(p.Type)
	if t == "" {
		t = string(contract.PrincipalUnknown)
	}
	return t + ":" + strconv.FormatInt(p.ID, 10)
}

// unattributable implements the plan §4.7 rows for a request whose billing subject
// cannot be resolved.
//
// The three answers are different and the difference matters:
//
//   - CEILING SHADOW (billing consulted, capped at SHADOW): proceed unbilled with a
//     counter. An observation soak must not become an outage: 503-ing every request
//     from a user with no organization would take the deployment down in order to
//     collect data, and the data collected would be about the outage.
//
//   - AUTHORITY plus a FREE model: proceed unbilled. This is the plan §4.7 "legacy
//     unbound key (pre-A2b migration)" row read literally — "free only; excluded
//     from enrollment". No attempt row is written because there is no subject to
//     attribute one to, and Attempt.Validate would refuse one without it.
//
//   - AUTHORITY plus a PAID model: refuse 503 principal_provisioning (A0 PP-2).
//     A paid request nobody can be billed for is not admissible, and the code says
//     what is true — the credential's provisioning is incomplete, and it is worth
//     retrying once it completes. It is deliberately not a 402: the customer has
//     no balance problem.
func (g *Gate) unattributable(ctx context.Context, req Request, quote billingceiling.Quote, cause error) (Ticket, error) {
	authority := g.deps.Authority()
	free := quote.Free()

	// A MISSING VERIFIED PRINCIPAL IS NOT AN UNBOUND PRINCIPAL, and collapsing the
	// two is a hole in both directions.
	//
	// The plan §4.7 / PB-3 row is about a credential that carries NO payer claim —
	// "legacy unbound key (pre-A2b migration)", or a caller auth has ruled out as
	// an admissible payer for its active org. Both are structural facts about the
	// credential, and both arrive as billing.ErrSubjectUnresolvable from
	// principal(). A request with no gin context or no AuthorizedRequest at all is
	// something else entirely: it is a wiring or middleware failure, the caller may
	// be perfectly well bound to a frozen or indebted org, and treating it as
	// "unbound" would serve its free traffic without ever consulting the status
	// lease and (under the SHADOW ceiling) its PAID traffic with no subject, no
	// attempt, no reservation and no clamp.
	//
	// So only the structural case takes the row's exemption. Everything else is an
	// unknown, and every unknown here fails closed.
	//
	// (Before C1 this branch also caught a transient organization-store error from
	// the org-id → subject translation. That translation is no longer on the payer
	// path, so that failure class is gone by construction rather than by check.)
	if !errors.Is(cause, billing.ErrSubjectUnresolvable) {
		g.log.Error().Err(cause).
			Str("producer", string(req.Classification.Producer)).
			Msg("no verified principal to resolve a billing subject from; refusing rather than " +
				"treating a missing identity as an unbound principal")
		return Ticket{}, &RefusalError{Refusal: lookup(billingadmission.CodeBillingUnavailable,
			"this request's billing subject could not be established")}
	}

	if !authority || free {
		g.log.Warn().Err(cause).
			Str("producer", string(req.Classification.Producer)).
			Bool("authority", authority).
			Bool("free_model", free).
			Msg("proceeding unbilled: this credential carries no billing subject, and the plan " +
				"§4.7 / PB-3 unbound-principal row admits it without an attempt row")
		// The usage-limit reservation is STILL taken. An unbound principal is
		// exempt from billing, not from limits — and skipping it here would have made
		// "no organization" a way to bypass every usage policy.
		return g.reserveForBypass(ctx, req, g.deps.Coordinator.MintExecutionID())
	}

	g.log.Warn().Err(cause).
		Str("producer", string(req.Classification.Producer)).
		Msg("refusing a paid request from a credential with no billing subject (A0 PP-2)")
	return Ticket{}, &RefusalError{Refusal: principalProvisioning(
		"this credential is not bound to a billing subject, so a paid request cannot be attributed")}
}

// ── Dispatch ────────────────────────────────────────────────────────────────

// ProviderCall is the producer's outbound call.
//
// THE KEY IS COMMITTED BEFORE THE CALL AND NO PRODUCER FORWARDS IT YET. That is a
// known, named gap rather than an oversight, and it is worth stating precisely
// because the parameter looks like it is being used and is not:
//
// The coordinator mints the key and commits it with the provider child BEFORE the
// outbound call (AT-7/AT-13), so core can always ask again about the same
// interaction. What it does NOT yet do is present the key to the provider. None of
// core's provider clients has a way to send one — ChatCompletionClient,
// AnthropicMessagesClient and the image service all take no idempotency parameter
// — so there is nothing to thread it into without changing every client's
// signature and knowing, per provider, which header it honours (OpenAI documents
// `Idempotency-Key`; Anthropic's Messages API does not).
//
// THE CONSEQUENCE, stated so it is not rediscovered: if a provider serves a
// request and the response is lost, a retry is a NEW billable generation at the
// provider while core records one interaction. Core's own accounting stays correct
// — one attempt, one child, one settlement — so the customer is charged once; the
// second generation is the PROVIDER's charge to the platform, i.e. platform loss.
// It is bounded by the retry count and it is not a double-charge to the customer,
// which is why it is tolerable for C1 and why it is not tolerable indefinitely.
//
// The image path is the sharpest instance: callWithRetry retries up to three times
// inside ONE Dispatch, so all three present no key at all.
//
// TODO(C2): add an idempotency parameter to the provider clients that honour one
// and pass this key through, keeping it stable across retries and taking the newly
// minted one for a fallback.
type ProviderCall func(ctx context.Context, requestKey uuid.UUID) error

// Dispatch wraps the outbound provider call in saga steps S5 through S7.
//
// IT IS NOT OPTIONAL FOR AN ADMITTED TICKET, and the reason is a money leak rather
// than tidiness. An attempt left at ADMITTED while its provider call goes out is
// indistinguishable, from the row, from one that was never dispatched — so the
// reaper is entitled to compensate it, which releases the customer's hold for a
// request the provider served. AT-7 costs a transaction to make that distinction
// durable, and skipping this call throws the transaction away.
//
// On a bypassed ticket it simply runs the call, with a minted request key, so the
// producer's provider-idempotency plumbing is identical in both modes. A code path
// that only exists once billing is on is a code path nobody has run.
func (g *Gate) Dispatch(ctx context.Context, t Ticket, fn ProviderCall) error {
	if fn == nil {
		return fmt.Errorf("creditgate: Dispatch needs a provider call")
	}
	if g == nil || g.deps.Coordinator == nil {
		return fn(ctx, uuid.New())
	}
	plan := billingadmission.ProviderPlan{
		ProviderKey:     t.providerKey,
		ProviderModel:   t.providerModel,
		PricingVersion:  t.Quote.PricingVersion,
		PricingSnapshot: t.Quote.Snapshot,
	}
	if plan.ProviderKey == "" {
		// OpenProviderCall refuses a plan with no provider, because the child record
		// could not say who was contacted. On a bypassed ticket there is no child, so
		// a placeholder is harmless and keeps the two paths identical.
		plan.ProviderKey = "unresolved"
	}
	return g.deps.Coordinator.Dispatch(ctx, t.Decision, plan,
		func(ctx context.Context, key billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			err := fn(ctx, key.Key)
			// The provider's own request id is not surfaced by any of core's provider
			// clients today, so the contact carries none and first-byte receipt is the
			// evidence (AT-26 permits that, and the child was committed before the call
			// either way). C2's finalizer is what needs the id; wiring it through every
			// client belongs with the code that reads it.
			return billingadmission.ProviderContact{
				ProviderKey:   plan.ProviderKey,
				ProviderModel: plan.ProviderModel,
			}, err
		})
}

// DispatchFallback is Dispatch for a SECOND provider interaction after the first
// has resolved (AT-13).
//
// It is a separate method rather than a flag on Dispatch because the two must not
// be confusable at a call site. A retry has to present the COMMITTED request key,
// or a provider that honours request idempotency bills the generation twice; a
// fallback has to present a NEW one, because it is genuinely a second interaction
// and two children sharing a key would be one interaction recorded twice — which a
// settlement summing the children would double-count. Defaulting to "retry" is the
// safe half of that choice, so turning duplication ON is an explicit call.
// ErrFallbackExceedsHold means the fallback provider's own ceiling is larger than
// the hold the attempt froze, so dispatching to it would let the request cost more
// than was authorized.
//
// The caller's correct response is to STOP falling back and surface the primary's
// error: the attempt keeps its hold and settles against the primary's failed
// child, which is what AT-14 already makes platform loss.
var ErrFallbackExceedsHold = errors.New(
	"creditgate: the fallback provider's ceiling exceeds the authorization the attempt holds, " +
		"so contacting it would exceed the hold")

// THE TICKET IS TAKEN BY POINTER, and that is not a micro-optimisation. The
// fallback's own price lines are computed HERE, and settlement has to rate against
// them: a fallback rated at the primary's lines is a wrong charge and a
// misdirected breaker trip (see Ticket.RatingSnapshot). The producer holds the
// only ticket, so this is where the served interaction's identity has to be
// recorded — returning it instead would make remembering it the producer's job,
// and a producer that forgot would silently rate at the wrong prices.
func (g *Gate) DispatchFallback(
	ctx context.Context,
	t *Ticket,
	fallback FallbackPlan,
	fn ProviderCall,
) error {
	if fn == nil {
		return fmt.Errorf("creditgate: DispatchFallback needs a provider call")
	}
	if t == nil {
		return fmt.Errorf("creditgate: DispatchFallback needs the ticket it is falling back on")
	}
	if g == nil || g.deps.Coordinator == nil {
		return fn(ctx, uuid.New())
	}
	providerKey := fallback.ProviderKey
	if providerKey == "" {
		providerKey = t.providerKey
	}

	// THE FALLBACK'S OWN PRICE, AND THE FALLBACK'S OWN BOUND.
	//
	// The previous version inherited the primary's pricing version and snapshot,
	// which was wrong twice over. AT-13 gives each child its own pricing version
	// precisely because a fallback priced at the parent's would be rated against a
	// catalog that never applied to it — and the breaker key derived from it would
	// name the wrong triple, so a mispriced fallback would trip the PRIMARY's
	// pricing version and take a healthy route offline.
	//
	// Worse, the hold only ever bounded the PRIMARY. A dearer fallback exceeds it on
	// every request, and the excess is platform loss (AT-28d) with no breaker trip
	// that names the provider responsible. So the fallback's ceiling is recomputed
	// here and CHECKED against the frozen authorization: over it, the fallback is
	// refused rather than served on a hold that does not cover it.
	plan := billingadmission.ProviderPlan{
		ProviderKey:     providerKey,
		ProviderModel:   fallback.ProviderModel,
		PricingVersion:  t.Quote.PricingVersion,
		PricingSnapshot: t.Quote.Snapshot,
		Fallback:        true,
	}
	if !t.Bypassed() {
		// A CATALOG IS MANDATORY for an admitted ticket's fallback.
		//
		// An earlier version made the re-price conditional on one being supplied,
		// which meant a fallback with no catalog silently inherited the primary's
		// pricing version and was dispatched with NO hold comparison at all — the
		// exact defect the re-price exists to close, reachable by omitting a field.
		// A fallback whose price cannot be established cannot be shown to fit the
		// hold, and AZ-27's rule is that what cannot be bounded is refused.
		if fallback.Catalog == nil || !fallback.Catalog.Priced() {
			return fmt.Errorf("%w: the fallback provider's catalog was not supplied, so its "+
				"cost cannot be compared against the hold", ErrFallbackExceedsHold)
		}
		quote := billingceiling.Compute(billingceiling.Input{
			Dialect: t.dialect,
			Catalog: billingceiling.Catalog{
				Lines:               fallback.Catalog.Lines,
				MaxCompletionTokens: fallback.Catalog.MaxCompletionTokens,
				ContextLength:       fallback.Catalog.ContextLength,
			},
			Units: t.units,
			// The margin is DISABLED: t.units already carries the inflated prompt
			// figure, so applying it again would compound it and refuse fallbacks that
			// are in fact within the hold.
			Config: billingceiling.Config{
				InputSafetyBasisPoints: billingceiling.NoInputSafetyMargin,
			},
		})
		if !quote.Boundable() {
			return fmt.Errorf("%w: the fallback provider's cost cannot be bounded: %s",
				ErrFallbackExceedsHold, quote.Problem)
		}
		if held := t.Decision.Attempt.AuthorizedAmount; held != nil && quote.Amount.GreaterThan(*held) {
			g.log.Warn().
				Str("execution_id", t.ExecutionID.String()).
				Str("fallback_provider", providerKey).
				Str("fallback_ceiling", quote.Amount.String()).
				Str("authorized", held.String()).
				Msg("refusing the fallback: its ceiling exceeds the hold the attempt froze, so " +
					"contacting it would cost more than was authorized")
			return fmt.Errorf("%w: fallback ceiling %s against a hold of %s",
				ErrFallbackExceedsHold, quote.Amount, held)
		}
		plan.PricingVersion = quote.PricingVersion
		plan.PricingSnapshot = quote.Snapshot
	}

	// THE SERVED INTERACTION IS RECORDED BEFORE THE CALL, not after it succeeds.
	// A fallback that failed part-way still consumed the fallback's tokens at the
	// fallback's prices, and AT-14 makes that cost platform loss — which has to be
	// rated at the lines it was actually incurred on or the loss figure is wrong.
	t.servedSnapshot = plan.PricingSnapshot
	t.servedPricingVersion = plan.PricingVersion

	return g.deps.Coordinator.Dispatch(ctx, t.Decision, plan,
		func(ctx context.Context, key billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			err := fn(ctx, key.Key)
			return billingadmission.ProviderContact{
				ProviderKey:   providerKey,
				ProviderModel: fallback.ProviderModel,
			}, err
		})
}

// FallbackPlan is what the producer knows about the provider it is falling back
// to.
//
// Catalog is what makes the bound checkable. Without it the fallback is dispatched
// on the primary's pricing version and against a hold that was never computed for
// it — so it is optional only for the bypassed path, where there is no hold to
// exceed.
type FallbackPlan struct {
	ProviderKey   string
	ProviderModel *string
	Catalog       *pricing.Catalog
}

// AbandonBeforeDispatch compensates a ticket the producer decided, after
// admission, not to dispatch — a late validation failure, a model deny-list, a
// local policy rejection.
//
// It exists because the alternative is leaving the attempt for the reaper, and the
// reaper's compensation is correct but slow: the customer's hold stays reserved
// for the sweep interval on a request that was never going to run.
func (g *Gate) AbandonBeforeDispatch(ctx context.Context, t Ticket, reason string) {
	if g == nil || g.deps.Coordinator == nil || t.Bypassed() {
		return
	}
	if err := g.deps.Coordinator.AbandonBeforeDispatch(ctx, t.Decision.Attempt,
		t.Decision.Limit, reason); err != nil && !errors.Is(err, context.Canceled) {
		g.log.Warn().Err(err).
			Str("execution_id", t.ExecutionID.String()).
			Str("reason", reason).
			Msg("could not compensate an admitted attempt that was never dispatched; the reaper " +
				"will pick it up from its pre-dispatch state")
	}
}
