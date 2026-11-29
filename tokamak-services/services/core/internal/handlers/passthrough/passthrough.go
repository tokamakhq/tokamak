// Package passthrough is the gin glue for byte-for-byte provider forwarding.
//
// The forwarding itself lives in internal/infra/inference (it needs endpoint
// selection and provider key resolution). This package holds only the web-layer
// half — pulling the captured raw body off the request context and handing the
// ResponseWriter over — so the infra layer never has to import gin.
package passthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/capturehook"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/guardrailhook"
	"tokamak/core/internal/handlers/requestprompthook"
	"tokamak/core/internal/handlers/sessionroute"
	"tokamak/core/internal/handlers/trafficguard"
	"tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/handlers/usagemeta"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// Forwarder is the narrow surface this package needs from
// inference.InferenceProvider, declared here so callers can fake it in tests.
type Forwarder interface {
	ForwardPassthrough(ctx context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error)
}

// UsageRecorder is called once, after the response has been streamed (or the
// forward failed), with the outcome status and whatever the upstream reported.
//
// It fires when usage was found OR the outcome was a failure (status >= 400,
// including the synthesized 502 when the upstream was unreachable) — a
// successful response with no reported usage still records nothing, because
// zeros would look like a real measurement of a free request. Failed requests
// carry an error_class with zero tokens instead of vanishing from analytics.
//
// It receives the A0 EX-1 execution id so the usage row carries the canonical
// generation id (EX-3). It is a parameter rather than something the caller
// captures, because the id is minted by the admission gate INSIDE Forward and the
// caller has no other way to see it.
//
// IT RETURNS WHETHER IT TOOK OWNERSHIP OF THE USAGE-LIMIT RESERVATION, and the
// return value is the whole point of the signature.
//
// Writing the usage row FINALIZES the reservation, so Forward must not also
// discharge it — finalizing twice double-counts. But it was a void callback, and
// Forward suppressed its deferred discharge purely on the strength of having
// CALLED one: a recorder that then wrote no row (no usage service wired in) left
// the reservation outstanding for the whole limit window with nothing to release
// it. "I was called" and "I now own this" are not the same claim, and only the
// recorder can make the second one.
//
// TRUE means: the group is mine, on every path I can still take, including a
// failed row write. FALSE means Forward's defer still owns it. RecordUsage below
// is the reference implementation, and it answers FALSE for the failure-only
// rows main added — those carry no reservation group, so the defer stays in
// charge and the capacity is accounted exactly once.
type UsageRecorder func(status int, usage *inference.PassthroughUsage, ids UsageIdentity) bool

// UsageIdentity is what a usage row must carry beyond the token counts.
//
// ReservationGroupID is here, and its absence was a leak. usagetracking.Record
// FINALIZES the usage-limit reservation as part of writing the row, keyed on the
// group on the event — so a recorder that did not receive the group wrote a row
// that finalized nothing, while Forward's deferred discharge had already been
// suppressed on the strength of the row being written. Every successful passthrough
// with reported usage therefore left its reservation outstanding for the whole
// limit window.
type UsageIdentity struct {
	Stream bool
	// ExecutionID is the A0 EX-1 canonical generation id (EX-3). Typed *uuid.UUID
	// to match the column and usagetracking.UsageEvent, so the id this process
	// minted is never rendered to text and reparsed on the way to the row.
	ExecutionID *uuid.UUID

	// ReservationGroupID is the usage-limit reservation the row discharges.
	ReservationGroupID *string

	// CredentialSource and PoolCredentialID say which secret served the forward
	// (domain/credentialsource), for token_usage attribution.
	CredentialSource string
	PoolCredentialID *int64

	// ProviderPricing is the admitted provider model's catalog price lines, so
	// the recorder can write the cost to serve beside the price charged. Nil
	// when the model carries no line; the row's provider_cost_usd is then NULL.
	ProviderPricing *domainmodel.Pricing
	// ShadowCostPricing is the serving offering's cost version under
	// PRICE_SOURCE=shadow (shadowCostOf), priced beside ProviderPricing and
	// only compared; nil in every other mode.
	ShadowCostPricing *domainmodel.Pricing
	// ShadowCostUnavailable: ShadowCostPricing is not the cost version of
	// the upstream that served the request (shadowCostUnavailable); the
	// cost comparison counts unavailable.
	ShadowCostUnavailable bool
	// SellPricing is the price the request is SOLD at, the admitted row's
	// Pricing (the sell price under PRICE_SOURCE=offerings, the legacy price
	// otherwise): an unbilled transcription's estimate is its seconds at this
	// price, never at the cost to serve. Nil when unpriced.
	SellPricing *domainmodel.Pricing
	// Dialect is the producer's own (costDialect): the units the cost to
	// serve and an unbilled estimate are rated in (RateUsage). Empty rates
	// tokens, as a text request.
	Dialect billingceiling.Dialect
	// OrganizationID is the authoritative payer, from the admission's subject.
	// Without it a multi-org caller's row reads organization_id NULL and the
	// org's pool summary (and every org-filtered usage view) misses it.
	OrganizationID *uint
	// Gate and Ticket are the settlement seam (PR C2). They travel HERE rather than
	// being reached for by each of the three callers because the recorder is the
	// place the settlement happens, and the recorder is shared: giving each caller
	// its own way to settle would be three copies of one money decision.
	//
	// Both are zero in the pre-billing shape (no gate wired), which is what keeps
	// the existing passthrough tests meaningful without a billing stack — the
	// recorder then writes the analytics row on its own, exactly as before.
	Gate   *creditgate.Gate
	Ticket creditgate.Ticket

	// UpstreamModel is the provider model id the body was rewritten to, "" when
	// the public id went out unchanged; Source is the usage row's source column
	// ("" means UsageSource). Both mirror the Admission that produced the forward.
	UpstreamModel string
	Source        string

	// BYOK is set when the organization's own key served the forward: the row
	// is metered at the internal price and charged nothing.
	BYOK *BYOKMetering
}

// BYOKMetering is how a row an organization's own provider key served is
// metered (domain/orgcredential): at InternalPricing — the owner's price, or
// Tokamak's list price when the owner set none — with the list value beside
// it, provider cost zero (the upstream bills the org directly) and cost basis
// byok_internal.
type BYOKMetering struct {
	OrgCredentialID int64
	InternalPricing domainmodel.Pricing
	ListPricing     *domainmodel.Pricing
	PricingVersion  string
}

// orgKeyFallbackKey marks a request whose org key failed and which is being
// served by Tokamak capacity instead, so its row says so.
const orgKeyFallbackKey = "tokamak.byok.fallback"

// MarkOrgKeyFallback tags the rest of the request as a fallback from a failed
// organization key: the platform-served row it writes carries
// credential_source org_key_fallback, and is charged as any platform row is.
func MarkOrgKeyFallback(c *gin.Context) {
	if c != nil {
		c.Set(orgKeyFallbackKey, true)
	}
}

func servedSource(c *gin.Context, cred *credentialsource.Credential) string {
	src := credentialsource.SourceOf(cred)
	if src == credentialsource.SourceProviderKey && c != nil && c.GetBool(orgKeyFallbackKey) {
		return string(credentialsource.SourceOrgKeyFallback)
	}
	return string(src)
}

// upstreamModelOf is the model id the UPSTREAM sees, which is what a 429 from
// that upstream is about.
//
// UpstreamModel is set only when the body had to be rewritten to a
// provider-specific name; otherwise the caller's own string went out unchanged.
// Scoping a cooldown by the caller's name when a rewrite happened would park a
// model the provider never refused and leave the refused one running.
func upstreamModelOf(adm Admission) string {
	if adm.UpstreamModel != "" {
		return adm.UpstreamModel
	}
	return adm.ModelKey
}

// Admission is the billing PR C1 gate for a forward.
//
// IT LIVES HERE RATHER THAN IN THE THREE CALLERS, and that placement is the point.
// Passthrough is a BRANCH inside the chat, messages and responses handlers, not a
// route — so gating it at each call site would be three copies of one money
// decision, and the copy that drifts is the one nobody notices. plan §10 lists it
// as a producer in its own right for the same reason.
//
// A zero Admission (nil Gate) is the pre-billing behaviour: forward, and record
// usage with no execution id. That keeps the existing passthrough tests meaningful
// without a billing stack.
type Admission struct {
	// Credential, when set, replaces the provider row's own key on the forward
	// (the Claude Pool sets it; nil is today's behaviour). OnOutcome, when set,
	// receives the upstream status and headers once the forward has a status
	// line, so the credential source can record the verdict.
	Credential *credentialsource.Credential
	OnOutcome  func(status int, header http.Header, errorBody string)

	Gate *creditgate.Gate

	// Limits is the usage-limit service, needed so Forward can DISCHARGE the
	// reservation admission took. Without it the reservation stays outstanding for
	// the whole limit window on every forward.
	Limits *usagelimits.Service

	UserID         uint
	OrganizationID *uint

	// ModelKey is the model string the CALLER sent, which is what the price
	// catalog is keyed on. Passthrough never rewrites it, so it is also what lands
	// on the usage row.
	ModelKey string

	ProviderModel *domainmodel.ProviderModel
	Provider      *domainmodel.Provider

	// EstimatedInputTokens is the caller's prompt estimate. Zero is honest for a
	// forward — the body is opaque bytes this layer does not parse — and the
	// ceiling then rests on the output bound alone, which for passthrough comes
	// from the catalog's max_completion_tokens because nothing may be injected into
	// bytes that must go out unchanged.
	EstimatedInputTokens int64

	// DeclaredMaxOutputTokens is the output limit found in the caller's body. Nil
	// means none was found, and the ceiling then clamps to the catalog cap or
	// refuses 422 if there is none. Forward fills it from the body when the caller
	// left it unset.
	DeclaredMaxOutputTokens *int64

	// Choices is the `n` found in the body. Forward fills it; a caller does not set
	// it.
	//
	// It MULTIPLIES the billable output, and passthrough is the one dialect that
	// cannot clamp it — the bytes go out unchanged — so a value over the configured
	// cap makes the request UNBOUNDABLE rather than being reduced. The alternative
	// is pricing an unbounded count, which AZ-27 forbids. An org that is never
	// charged still gets served: whether an unbounded shape matters is the
	// coordinator's decision, not this layer's.
	Choices int64

	// UnreadableCostField names a cost-bearing body field that is present but could
	// not be decoded. Forward fills it; a caller does not set it. Non-empty makes the
	// request unboundable, for the same reason and with the same consequences as an
	// over-cap choice count.
	UnreadableCostField string

	// RetryCredential, when set, lets a credential source rotate on an upstream
	// 401/403/429 before anything is written to the client (the Claude Pool).
	// See inference.PassthroughRequest.RetryCredential.
	RetryCredential func(status int, header http.Header, errorBody string) (*credentialsource.Credential, bool)

	// AllowEmptyBody forwards a request that carried no body at all (GET and
	// DELETE on the Responses dialect). Without it a missing body fails closed,
	// because for a generation an empty body means the capture never happened.
	AllowEmptyBody bool

	// Archive, when set, receives the request bytes as sent and what came back,
	// once the forward has completed. It is how request archival observes a
	// forward without the forward buffering anything for it beyond
	// ArchiveCaptureBytes of the response.
	Archive func(usage *inference.PassthroughUsage, requestBody []byte)

	// UpstreamModel, when set, replaces the body's `model` with the provider's own
	// model id (RewriteBody). Empty means the public id IS the provider's id and
	// the bytes go out untouched. It is also what the usage row records as
	// routing_target, so analytics can tell the requested model from the executed
	// one.
	UpstreamModel string

	// EnsureStreamUsage forces `stream_options.include_usage` on a streaming
	// body so the OpenAI dialect reports usage (RewriteBody). Metering, not
	// transformation — see the rule in docs/architecture/overview.md.
	EnsureStreamUsage bool

	// Classification, when set, admits under the host route's own producer
	// instead of the generic passthrough one, so a chat forward is still a chat
	// completion in every billing table. Source is the usage row's `source`
	// column for the same reason (default UsageSource).
	Classification *billingroute.Classification
	Source         string

	// BYOK, when set, says the organization's own key serves this forward:
	// admission is ChargeExempt (no hold, no charge, the budget reserved at the
	// internal price) and the row is metered by BYOKMetering.
	BYOK *BYOKMetering
	// AbandonOnRejection, when set, hands an upstream rejection (or a capacity
	// refusal) back to the caller instead of relaying it, before anything is
	// written — Forward then returns an *AbandonedError and records nothing, so
	// the caller can fall back to Tokamak capacity.
	AbandonOnRejection func(status int) bool

	// Images, when set, says this forward is an Images API request for that
	// many images (the body's `n`, 1 when absent): admission prices the
	// per_image unit (billingceiling.DialectImages) instead of an output-token
	// bound, which an image body does not have. ImagesCap is the most a single
	// request may ask for; the bytes go out unchanged, so a count above it
	// makes the request unboundable rather than being clamped.
	Images    int64
	ImagesCap int64

	// AudioSeconds, when set, says this forward is a duration-billed
	// transcription whose audio is at most that many seconds long: admission
	// prices per_1k_audio_input_seconds for it (billingceiling
	// DialectTranscription) and settlement rates the seconds upstream reports.
	AudioSeconds int64
	// AudioUnbounded names why the audio's duration could not be read. It
	// makes the transcription unboundable: a charged organization is refused
	// (422), an uncharged one is served.
	AudioUnbounded string

	// Output, when set, rewrites the successful answer for the client: the
	// transcription route asks upstream for JSON (which carries usage) and
	// renders the `text` format the caller asked for. Usage is still metered
	// from the provider's own bytes. Output guardrails, when an organization
	// has them, run after it.
	Output inference.ResponseFilter

	// RewriteBody, when set, replaces RewriteBody (the JSON `model` edit) for
	// a body that is not a JSON object — the Images API's multipart edits
	// form, whose `model` field is rewritten in place. It receives the raw
	// body and the provider's model id, and is called only when UpstreamModel
	// is set.
	RewriteBody func(raw []byte, upstreamModel string) ([]byte, error)

	// Screen, when set, is how a body that is not JSON is shown to
	// guardrails: it returns the JSON the hook screens in place of the raw
	// body, and a function that applies the screened JSON (a masked or
	// cloaked prompt) back onto the raw body. Nil means the raw body is JSON
	// and is screened as is. A block is written by the hook either way.
	Screen func(raw []byte) (screenable []byte, apply func(screened []byte) ([]byte, error))
}

// AbandonedError is Forward's answer when AbandonOnRejection took the upstream's
// rejection back. Nothing was written to the client.
type AbandonedError struct {
	Status    int
	ErrorBody string
}

func (e *AbandonedError) Error() string {
	return fmt.Sprintf("the forward was abandoned after upstream %d", e.Status)
}

// largerLimit is the output bound two independent readings of one body agree on:
// the bigger of them.
//
// It has to be the bigger. The body goes out unchanged with every spelling it
// carries, the provider honours whichever it recognises, and this layer cannot know
// which — so the only bound that holds for all of them is the dearest one.
func largerLimit(a, b *int64) *int64 {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *b > *a:
		return b
	default:
		return a
	}
}

// Forward proxies the request to the provider, byte-for-byte except for the two
// edits RewriteBody documents.
//
// Named Forward rather than Handle so it does not trip the route-manifest
// linter, which treats any `.Handle(` call outside the registrar package as a
// direct gin route registration (R11).
//
// Returns handled=false only when the raw body was never captured (no
// CaptureRawBody on the route, or a body past middlewares.MaxRawBodyBytes) or
// the caller passed no forwarder/provider. Failing closed that way matters —
// forwarding a body we did not capture would send an empty request upstream.
//
// When handled=true the response has already been written, including on error,
// so the caller must return immediately without touching the ResponseWriter.
func Forward(
	ctx context.Context,
	c *gin.Context,
	fwd Forwarder,
	provider *domainmodel.Provider,
	path string,
	record UsageRecorder,
	adm Admission,
) (bool, error) {
	if fwd == nil || provider == nil {
		return false, nil
	}
	// The model gate let this request skip traffic-guard because it named a
	// model nothing could serve. Forwarding it would serve a request no
	// capacity scope admitted; refuse it instead (fails closed).
	if trafficguard.ExemptedAsUnknownModel(c) {
		log.Error().Str("provider", provider.DisplayName).Str("path", path).
			Msg("[passthrough] request exempted from traffic-guard as an unknown model reached a forward; refusing")
		inferencemetrics.ObserveReject(inferencemetrics.StageGuard, trafficlimit.RefusalCode(trafficguard.ErrUnknownModelForward))
		trafficguard.WriteError(c, trafficguard.ErrUnknownModelForward)
		return true, nil
	}

	raw, ok := middlewares.RawBody(c)
	if !ok && !adm.AllowEmptyBody {
		log.Warn().
			Str("provider", provider.DisplayName).
			Str("path", path).
			Msg("[passthrough] no raw body captured; nothing to forward")
		return false, nil
	}

	// ── Admission, BEFORE the forward. ──────────────────────────────────────
	//
	// It has to be before, and not merely early: ForwardPassthrough writes the
	// upstream status line the moment it has one (inference/passthrough.go), and
	// after that nothing can be written — no refusal envelope, no error body. This
	// is the last point at which a 402 is expressible on this path.
	//
	// handled=TRUE with the refusal as the error, deliberately. It is the same
	// contract the forward-failure branch below already uses: nothing has been
	// written, so the caller renders it — and handled=false would instead fall
	// through to the transforming path, serving a request billing just refused.

	// First, the two fields in the body that change what the forward can COST. They
	// are read here rather than by the callers because all three would otherwise
	// have to parse the same bytes for the same reason — and the one that forgot
	// would under-bound its requests silently.
	// THE MAXIMUM OF WHAT THE CALLER RESOLVED AND WHAT THE BODY SAYS, not "the
	// caller's if it has one".
	//
	// Preferring the caller's value was an under-bound. Each of the three dialect
	// handlers reads its OWN spelling — chat reads max_tokens, responses reads
	// max_output_tokens — and passes that in; the body may carry another spelling
	// with a larger value, and the forward sends all of them. A body with
	// max_tokens 100 and max_output_tokens 900 was therefore bounded at 100 while a
	// provider honouring the larger field could produce 900.
	shape := shapeOf(c, raw)
	adm.DeclaredMaxOutputTokens = largerLimit(adm.DeclaredMaxOutputTokens, shape.MaxOutputTokens)
	adm.Choices = shape.Choices
	adm.UnreadableCostField = shape.Unreadable
	// The session id the agent put in its own body (Claude Code's
	// metadata.user_id, Codex's prompt_cache_key), read once here and handed
	// to the recorder through the context so usagemeta does not walk the
	// bytes a second time. A label for Insights's join; the body is untouched.
	c.Set(usagemeta.ClientSessionKey, usagemeta.BodySession(c, raw))

	// Guardrails (domain/guardrail), screened once per request BEFORE the body is
	// rewritten, reserved or admitted, so a block costs nothing. A mask or
	// cloak replaces raw: the rewrite, the archive and data capture all see the
	// protected bytes, never the caller's originals. This is the one documented
	// edit beyond the two below, and only when the organization configured it.
	screenInput, applyScreen := raw, func(screened []byte) ([]byte, error) { return screened, nil }
	if adm.Screen != nil {
		screenInput, applyScreen = adm.Screen(raw)
	}
	screenModel := shape.Model
	if screenModel == "" {
		screenModel = adm.ModelKey
	}
	screenStart := time.Now()
	guard := guardrailhook.Screen(c, capturehook.OrgOf(c, adm.OrganizationID), screenInput, path, screenModel)
	if guard.Handled {
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionGuardrailInput, inferencemetrics.OutcomeRejected, screenStart)
		return true, nil
	}
	middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionGuardrailInput, inferencemetrics.OutcomeOK, screenStart)
	if !bytes.Equal(guard.Body, screenInput) || adm.Screen == nil {
		protected, applyErr := applyScreen(guard.Body)
		if applyErr != nil {
			return true, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
				"the screened request could not be applied to the body", applyErr, "d4b8e7c2-1a3f-4c5e-8b9d-2e6f7a8c9b0d")
		}
		raw = protected
	}
	// Prompt summaries for a session the client named no id for: the first
	// user message and a person's new turn, read off the protected bytes and
	// staged in the background (handlers/requestprompthook). Nothing for an
	// organization with prompt summaries off.
	requestprompthook.Observe(c, capturehook.OrgOf(c, adm.OrganizationID), adm.UserID, raw)
	outputFilter := adm.Output
	upstreamHeader := c.Request.Header
	if guard.Output != nil {
		outputFilter = inference.ChainFilters(adm.Output, guard.Output)
		// The filter reads plain bytes; ask the provider for an unencoded answer.
		upstreamHeader = upstreamHeader.Clone()
		upstreamHeader.Set("Accept-Encoding", "identity")
	}

	// The two permitted edits, applied to a copy; `raw` stays what the caller sent
	// for the estimate above and for anything that logs it.
	body := raw
	switch {
	case adm.RewriteBody != nil:
		if adm.UpstreamModel != "" {
			rewritten, rewriteErr := adm.RewriteBody(raw, adm.UpstreamModel)
			if rewriteErr != nil {
				return true, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
					"request body could not be rewritten for the provider", rewriteErr, "a3c9f0e1-7b2d-4e8f-9a16-5d4c3b2a1f0e")
			}
			body = rewritten
		}
	case adm.UpstreamModel != "" || (adm.EnsureStreamUsage && shape.Stream):
		rewritten, rewriteErr := RewriteBody(raw, adm.UpstreamModel, adm.EnsureStreamUsage && shape.Stream)
		if rewriteErr != nil {
			return true, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
				"request body must be a single JSON object", rewriteErr, "6f1c2d3e-4a5b-4c6d-8e9f-0a1b2c3d4e5f")
		}
		body = rewritten
	}

	var capacityLease *trafficlimit.Lease
	// Same per-dialect dispatch as trafficguard.Middleware: path is the
	// upstream suffix ("/systemone"), and a System One body bounded at the
	// guard must not be refused as unbounded here.
	// traffic-guard usually parsed the raw body for the same estimate; its
	// plan is reused for the (possibly rewritten) body, which gives the same
	// figure TokenReservationForDialect(path, body) would (trafficlimit
	// ReservationPlan), without a second decode.
	tokens := trafficguard.ReservationFor(c, path, raw, body)
	// This is an ANONYMOUS INTERFACE ASSERTION, which means a signature change
	// on the other side compiles cleanly here and silently stops reserving
	// capacity at runtime. TestTheCapacityLimiterAssertionStillMatches pins it.
	if limiter, ok := fwd.(interface {
		ReservePassthrough(context.Context, *domainmodel.Provider, *credentialsource.Credential, int64, string) (*credentialsource.Credential, *trafficlimit.Lease, error)
	}); ok {
		var capacityErr error
		capacityStart := time.Now()
		adm.Credential, capacityLease, capacityErr = limiter.ReservePassthrough(ctx, provider, adm.Credential, tokens, upstreamModelOf(adm))
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionProviderCapacity, trafficguard.CapacityOutcome(capacityErr), capacityStart)
		if capacityErr != nil {
			if adm.AbandonOnRejection != nil && adm.AbandonOnRejection(http.StatusTooManyRequests) {
				return true, &AbandonedError{Status: http.StatusTooManyRequests}
			}
			inferencemetrics.ObserveReject(inferencemetrics.StageCooldown, trafficlimit.RefusalCode(capacityErr))
			trafficguard.WriteError(c, capacityErr)
			return true, nil
		}
		defer capacityLease.Release()
	}
	ticket, admitErr := admitForward(ctx, c, path, adm, body)
	if admitErr != nil {
		return true, admitErr
	}

	// THE RESERVATION HAS TO BE DISCHARGED ON EVERY EXIT, and this defer is the
	// whole of that obligation for this producer.
	//
	// Admission takes a usage-limit reservation whenever a gate is wired in — in
	// both of the gate's modes, so a live deployment always has one to release. With
	// no gate at all (adm.Gate nil, the pre-billing shape kept for the tests) the
	// ticket is zero, the group is nil, and every call below is a no-op: the guard
	// helpers and AbandonBeforeDispatch are all nil-tolerant, so this defer costs
	// nothing rather than needing a mode check of its own.
	//
	// Without this, every forward — successful or failed — left the reservation
	// outstanding until the limit window expired, which for the default five-hour
	// window means a handful of passthrough requests could exhaust a customer's
	// quota for the rest of the day.
	//
	// The arms are the distinction every producer makes, and it is a real one: if
	// the upstream WAS reached, the capacity was genuinely consumed and the
	// reservation must be FINALIZED (cancelling would hand back capacity for work
	// that happened); if it was not, it must be CANCELLED. `record` finalizes it
	// itself when the upstream reported usage, so this only runs when it did not.
	//
	// WHO FINALIZES IT is decided by the ticket, not here — reservationExitFor.
	// This defer is the shared lattice for chat, messages, responses and the raw
	// passthrough route alike (all four forward through this function), and it
	// used to finalize at the ADMISSION ESTIMATE on every reach-without-usage exit.
	// For an admitted attempt those exits are exactly the ones AT-8 leaves to the
	// fenced finalizer — the attempt strands UNCERTAIN and is settled later against
	// evidence — and FinalizeReservationGroup touches only rows still `reserved`,
	// so the estimate written here made the finalizer's real figure unwritable
	// forever. An admitted ticket's reservation therefore belongs to whichever
	// settlement commits it (Settler.commit, step 3), and this defer leaves it
	// alone; only a BYPASSED ticket, which no settlement will ever visit, is
	// finalized at the estimate. Temporarily over-reserved beats permanently
	// under-counted.
	upstreamReached := false
	usageRecorded := false
	defer func() {
		if usageRecorded {
			return
		}
		group := ticket.ReservationGroupID()
		switch reservationExitFor(ticket, upstreamReached) {
		case reservationCancelled:
			// cancelled below
		case reservationLeftToSettlement:
			return
		case reservationFinalizedAtEstimate:
			usagelimitguard.FinalizeGroup(context.Background(), adm.Limits, group,
				usagelimits.Amount{Requests: 1, TotalTokens: adm.EstimatedInputTokens})
			return
		}
		usagelimitguard.CancelGroup(context.Background(), adm.Limits, group)
		// AT-8 permits compensation only before the dispatch boundary, and
		// AbandonBeforeDispatch refuses past it — so this is safe to call
		// unconditionally and does nothing when the forward was actually issued.
		adm.Gate.AbandonBeforeDispatch(context.Background(), ticket,
			"the passthrough forward was never issued")
	}()

	var (
		status int
		usage  *inference.PassthroughUsage
	)
	// Data capture decides here, before the forward, so the forward keeps a
	// response head only for a request that will be recorded. nil for every
	// organization with capture off (docs/reference/data-capture.md).
	pending := capturehook.Begin(c, capturehook.OrgOf(c, adm.OrganizationID))
	defer pending.Release()
	// main's dispatch clock, kept: it is what fills DurationMs on the 502 path,
	// where the upstream never reported anything of its own.
	dispatchStart := time.Now()
	// billing_dispatch is the gate's pre-dispatch saga step, and the closure's
	// entry is the end of admission (stage=total). Both are observed once, at
	// the moment the forward is about to go upstream.
	dispatched := false
	err := dispatch(ctx, adm, ticket, func(ctx context.Context) error {
		if !dispatched {
			dispatched = true
			if adm.Gate != nil {
				middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionBillingDispatch, inferencemetrics.OutcomeOK, dispatchStart)
			}
			middlewares.ObserveAdmissionDispatch(c)
		}
		var callErr error
		capture := 0
		if adm.Archive != nil {
			capture = ArchiveCaptureBytes
		}
		if n := pending.CaptureBytes(); n > capture {
			capture = n
		}
		status, usage, callErr = fwd.ForwardPassthrough(ctx, c.Writer, inference.PassthroughRequest{
			Provider:        provider,
			CapacityLease:   capacityLease,
			CapacityTokens:  tokens,
			Path:            path,
			Body:            body,
			Header:          upstreamHeader,
			Method:          c.Request.Method,
			Credential:      adm.Credential,
			Model:           upstreamModelOf(adm),
			ResponseHeader:  executionHeader(ticket),
			RetryCredential: adm.RetryCredential,
			CaptureBody:     capture,
			Stream:          shape.Stream,
			// The routing-only session key: the endpoint is hashed
			// from it with bounded load, so a session's turns stay on the
			// replica holding its prefix. Internal; nothing is sent upstream.
			SessionKey: sessionroute.EndpointKey(c),

			AbandonOnRejection: adm.AbandonOnRejection,
			Output:             outputFilter,
		})
		// AFTER the call, and conditioned on it. Setting this before the forward
		// meant a connection-level failure — DNS, refused connection, a TLS
		// handshake that never completed — still took the FinalizeGroup arm of the
		// defer above, charging the customer's quota a request and its estimated
		// input tokens for work no provider ever did. The defer's own comment says
		// the opposite ("if it was not [reached], it must be CANCELLED"), so the
		// code contradicted its own stated rule.
		//
		// ForwardPassthrough errors ONLY when no status was ever obtained from the
		// upstream — so an error here means the provider was not reached, and the
		// reservation must be handed back rather than consumed. Usually nothing
		// has been written either; the one exception is a CommittedStreamError,
		// where core had already started the stream for a slow upstream and has
		// ended it with an error event (see the error branch below).
		upstreamReached = callErr == nil
		return callErr
	})
	if !dispatched && err != nil && adm.Gate != nil {
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionBillingDispatch, inferencemetrics.OutcomeError, dispatchStart)
	}
	var abandoned *inference.AbandonedError
	if errors.As(err, &abandoned) {
		// The caller asked for this answer back (an org key that cannot serve):
		// nothing was written and no usage row is owed — the request is about to
		// be served, and recorded, another way. The credential source still
		// observes what the upstream said.
		if adm.OnOutcome != nil {
			adm.OnOutcome(abandoned.Status, abandoned.Header, abandoned.ErrorBody)
		}
		return true, &AbandonedError{Status: abandoned.Status, ErrorBody: abandoned.ErrorBody}
	}
	// A client that went away is not an org key that failed: never re-admit
	// (and charge) a request nobody is waiting for.
	// Nor one whose stream core already started (early commit): the client has
	// a 200 and its error event; there is nothing left to serve another way.
	var committed *inference.CommittedStreamError
	if err != nil && !errors.As(err, &committed) && c.Request.Context().Err() == nil && adm.AbandonOnRejection != nil && adm.AbandonOnRejection(http.StatusBadGateway) {
		// The org key's upstream could not be reached at all; the caller serves
		// the request another way, so there is no failure row to write here.
		log.Warn().Err(err).Str("provider", provider.DisplayName).Msg("[passthrough] org-key forward failed; handing back for fallback")
		if adm.OnOutcome != nil {
			adm.OnOutcome(http.StatusBadGateway, nil, "")
		}
		return true, &AbandonedError{Status: http.StatusBadGateway}
	}
	if err != nil {
		// Nothing was written on this path, so an error envelope is still safe to
		// send — except after a CommittedStreamError: core had already started
		// the stream for a slow upstream (with the execution id among its
		// headers) and ended it with an error event, so nothing more is written.
		var committed *inference.CommittedStreamError
		streamStarted := errors.As(err, &committed)
		log.Error().Err(err).
			Str("provider", provider.DisplayName).
			Str("path", path).
			Bool("stream_started", streamStarted).
			Msg("[passthrough] forward failed")
		// The ticket was admitted, so its execution id is owed to the caller even
		// though no upstream answered; the 502 the route renders carries it.
		if !streamStarted {
			for name, values := range executionHeader(ticket) {
				for _, v := range values {
					c.Writer.Header().Set(name, v)
				}
			}
		}
		// The upstream never produced a status; 502 is what the caller's
		// route renders for a ForwardError, and analytics records the same
		// so failed passthrough requests stop being invisible.
		// The recorder now returns ownership, and this call deliberately discards
		// it: the forward never reached the upstream, so the row carries no
		// reservation group and the defer above is what cancels the hold.
		if record != nil {
			record(http.StatusBadGateway, &inference.PassthroughUsage{
				DurationMs: int(time.Since(dispatchStart).Milliseconds()),
			}, UsageIdentity{
				Stream:                shape.Stream,
				ExecutionID:           ticket.UsageExecutionID(),
				CredentialSource:      servedSource(c, adm.Credential),
				PoolCredentialID:      poolCredentialID(adm.Credential),
				OrganizationID:        adm.OrganizationID,
				UpstreamModel:         adm.UpstreamModel,
				Source:                adm.Source,
				ProviderPricing:       providerPricingOf(adm.ProviderModel),
				ShadowCostPricing:     shadowCostOf(adm.ProviderModel),
				ShadowCostUnavailable: shadowCostUnavailable(adm.ProviderModel),
				SellPricing:           sellPricingOf(adm.ProviderModel),
				Dialect:               costDialect(adm),
				BYOK:                  adm.BYOK,
			})
		}
		// The failed forward is a capture record too: status 0 (or the
		// committed stream's 200) with transport_error / the error class.
		failed := usage
		if failed == nil {
			failed = &inference.PassthroughUsage{DurationMs: int(time.Since(dispatchStart).Milliseconds()), ErrorClass: "transport_error"}
		}
		pending.Finish(c, capturehook.Forward{Route: c.Request.URL.Path, Raw: raw, ForwardedModel: adm.UpstreamModel,
			IncludeUsageForced: adm.EnsureStreamUsage && shape.Stream, Status: status, Usage: captureUsage(failed),
			ExecutionID: ticket.UsageExecutionID(), Stream: shape.Stream, Provider: provider.DisplayName,
			CredentialSource: servedSource(c, adm.Credential)})
		// A stream core had already started for a slow upstream: the client
		// holds a 200 and has been sent an error event in its own dialect, so
		// there is nothing left to render. Everything above — the 502 row, the
		// reservation handed back — is the same as for any failed forward.
		if streamStarted {
			return true, nil
		}
		return true, &ForwardError{Cause: err}
	}

	// The credential that produced the answer the client saw. RetryCredential may
	// have rotated past adm.Credential; a rotation to the provider key reports nil.
	served := adm.Credential
	if usage != nil && adm.RetryCredential != nil {
		served = usage.Credential
	}
	if adm.OnOutcome != nil && status > 0 {
		var hdr http.Header
		var errBody string
		if usage != nil {
			hdr = usage.ResponseHeader
			errBody = usage.ErrorBody
		}
		adm.OnOutcome(status, hdr, errBody)
	}
	// THE RECORDER IS CALLED EVEN WHEN THE UPSTREAM REPORTED NO USAGE, and the guard
	// that used to stop that (`usage != nil && usage.Found`) was a hold left standing.
	//
	// A forward whose upstream answered without a usage block still consumed the
	// customer's authorization, and with the call skipped the attempt stayed
	// PROVIDER_ACCEPTED until the finalizer swept it — a hold reserved for the sweep
	// interval on every such forward. The settler classifies "the provider served the
	// request and evidenced nothing" as the conservative release AT-39's default rule
	// requires, and it cannot do that if nobody asks it.
	//
	// The recorder still DECLINES ownership of the reservation when there is nothing
	// to record and no gate to settle with, which is what keeps the defer above in
	// charge on the pre-billing path.
	if record != nil {
		// usageRecorded is what the recorder ANSWERED, not the fact that it was
		// called. A recorder that declines ownership leaves the defer below in charge,
		// which is the only way the reservation cannot be lost between the two.
		//
		// The condition is main's, wider than C1's `usage.Found`: a failed forward
		// now records a row too. That row carries no reservation group (RecordUsage
		// only hands the group over when the upstream actually reported counts), so
		// it answers false and the defer below finalizes — analytics gains the
		// failure row without the capacity being discharged twice.
		usageRecorded = record(status, usage, UsageIdentity{
			Stream:                shape.Stream,
			ExecutionID:           ticket.UsageExecutionID(),
			CredentialSource:      servedSource(c, served),
			PoolCredentialID:      poolCredentialID(served),
			BYOK:                  adm.BYOK,
			OrganizationID:        adm.OrganizationID,
			ProviderPricing:       providerPricingOf(adm.ProviderModel),
			ShadowCostPricing:     shadowCostOf(adm.ProviderModel),
			ShadowCostUnavailable: shadowCostUnavailable(adm.ProviderModel),
			SellPricing:           sellPricingOf(adm.ProviderModel),
			Dialect:               costDialect(adm),
			// The group travels WITH the row, because Record finalizes the reservation
			// as part of writing it. Suppressing the defer below without handing the
			// group over is what left every successful forward's reservation
			// outstanding.
			ReservationGroupID: ticket.ReservationGroupID(),
			// And the settlement seam: the recorder settles rather than writing an
			// analytics row on its own whenever a gate admitted this forward.
			Gate:          adm.Gate,
			Ticket:        ticket,
			UpstreamModel: adm.UpstreamModel,
			Source:        adm.Source,
		})
	}
	// Archival LAST, and never able to take the usage row down with it: the row
	// is the fact that matters and has just been written; the archive is a copy.
	// Only forwards that obtained a status line are archived — a transport
	// failure has no response to file, and its 502 is already on the usage row.
	if adm.Archive != nil && status > 0 {
		archiveSafely(adm.Archive, usage, body)
	}
	// Capture after that, for EVERY forward — a transport failure, a
	// synthesised 502 and a cancelled stream are records too. Finish is one
	// non-blocking channel send; the response is already with the client.
	pending.Finish(c, capturehook.Forward{
		Route:              c.Request.URL.Path,
		Raw:                raw,
		ForwardedModel:     adm.UpstreamModel,
		IncludeUsageForced: adm.EnsureStreamUsage && shape.Stream,
		Status:             status,
		Usage:              captureUsage(usage),
		ExecutionID:        ticket.UsageExecutionID(),
		Stream:             shape.Stream,
		Provider:           provider.DisplayName,
		CredentialSource:   servedSource(c, served),
	})
	return true, nil
}

// captureUsage hands the capture hook what the forward observed.
func captureUsage(u *inference.PassthroughUsage) *capturehook.Usage {
	if u == nil {
		return nil
	}
	return &capturehook.Usage{Found: u.Found, UpstreamStatus: u.UpstreamStatus, ErrorClass: u.ErrorClass,
		FinishReason: u.FinishReason, ErrorBody: u.ErrorBody, Model: u.Model, PromptTokens: u.PromptTokens,
		CompletionTokens: u.CompletionTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
		CacheWrite1hTokens: u.CacheWrite1hTokens, DurationMs: u.DurationMs, FirstByteMs: u.FirstByteMs,
		ResponseHeader: u.ResponseHeader, BodyHead: u.BodyHead}
}

// archiveSafely runs an Archive hook without letting a panic in it reach the
// request path.
func archiveSafely(hook func(*inference.PassthroughUsage, []byte), usage *inference.PassthroughUsage, body []byte) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("panic", r).Msg("[passthrough] archive hook panicked; the forward is unaffected")
		}
	}()
	hook(usage, body)
}

// executionHeader is the one header a forward adds to the provider's response:
// the canonical generation id (A0 EX-1), so a caller can look the settled charge
// up on GET /v1/generation without the body having been touched. Nil when no gate
// minted an id (the pre-billing shape), so nothing is added.
func executionHeader(ticket creditgate.Ticket) http.Header {
	id := ticket.UsageExecutionID()
	if id == nil {
		return nil
	}
	return http.Header{ExecutionIDHeader: []string{id.String()}}
}

// ExecutionIDHeader carries the generation id on every forwarded response.
const ExecutionIDHeader = "X-Tokamak-Execution-Id"

// ArchiveCaptureBytes bounds the response head kept for an Archive hook. The
// forward never buffers the response for its own sake; this is the one place a
// bounded copy is retained, and only when archival asked for it.
const ArchiveCaptureBytes = 256 << 10

// GateRequest is the credit-gate request a forward made with adm would admit
// through: the translation from an Admission (and the body's cost fields) into
// ceiling units. Exported so a dialect handler can pin, in its own tests, that
// the Admission it builds prices what it means to — the Images API's count,
// for one — without standing up a gate.
func GateRequest(adm Admission, body []byte) creditgate.Request {
	return forwardGateRequest(adm, body)
}

// admitForward is the seam Forward admits through.
//
// It is a variable so a test can observe the Admission that ACTUALLY reaches
// admission, which is the only way to prove the body-shape merge is wired in
// rather than merely correct in isolation: a test that calls parseBodyShape and
// largerLimit itself passes just as happily if Forward stops assigning their
// result. The gate is a concrete *creditgate.Gate, so there is no interface to
// substitute instead.
var admitForward = admit

// admit runs the credit gate for a forward, or returns the zero ticket when
// billing is not wired in.
func admit(ctx context.Context, c *gin.Context, _ string, adm Admission, body []byte) (creditgate.Ticket, error) {
	if adm.Gate == nil {
		return creditgate.Ticket{}, nil
	}
	return adm.Gate.Admit(ctx, c, forwardGateRequest(adm, body))
}

// forwardGateRequest is the admission request a forward makes.
//
// Split out of admit so it can be asserted without a live gate: the gate is a
// concrete *creditgate.Gate needing a coordinator and a billing peer, and the
// translation from a parsed body into ceiling units is the part that decides what
// the request costs.
// costDialect is the dialect the forward is admitted in (forwardGateRequest's
// branches), which its cost to serve is rated in (RateUsage).
func costDialect(adm Admission) billingceiling.Dialect {
	switch {
	case adm.Images > 0:
		return billingceiling.DialectImages
	case adm.AudioSeconds > 0:
		return billingceiling.DialectTranscription
	}
	return billingceiling.DialectPassthrough
}

func forwardGateRequest(adm Admission, body []byte) creditgate.Request {
	classification := billingroute.MustLookupProducer(billingroute.ProducerPassthrough)
	if adm.Classification != nil {
		classification = *adm.Classification
	}
	if adm.Images > 0 {
		return imagesGateRequest(adm, classification)
	}
	if adm.AudioSeconds > 0 {
		return transcriptionGateRequest(adm, classification)
	}
	return creditgate.Request{
		Classification: classification,
		// Passthrough forwards bytes unchanged, so it is the ONE dialect that may
		// not have an output limit injected. Its bound comes from the caller's own
		// declared limit or the catalog's max_completion_tokens, and a model with
		// neither is refused 422 rather than admitted unbounded (AZ-27).
		Dialect:     billingceiling.DialectPassthrough,
		ModelKey:    adm.ModelKey,
		Catalog:     creditgate.CatalogOf(adm.ProviderModel, nil),
		Prices:      creditgate.OfferingPricesOf(adm.ProviderModel),
		ProviderKey: providerKeyOf(adm.Provider),
		Units: billingceiling.Units{
			InputBytes:      int64(len(body)),
			InputTokens:     adm.EstimatedInputTokens,
			MaxOutputTokens: adm.DeclaredMaxOutputTokens,
			// The body's own `n`, priced in full. The gate CLAMPS it for the dialects
			// that build their own outbound request; this one forwards the caller's,
			// so it is priced as declared and RefuseChoicesAboveCap below is what
			// keeps the declared value from being unbounded.
			Choices:  adm.Choices,
			Requests: 1,
		},
		// Passthrough cannot reduce `n` — the bytes are the customer's — so a count
		// over the cap makes the request unboundable rather than clamping its price
		// to a number the forward will not honour.
		RefuseChoicesAboveCap: true,
		UnboundableReason:     unreadableFieldReason(adm.UnreadableCostField),
		ChargeExempt:          adm.BYOK != nil,
		Limit: billingadmission.LimitReserveRequest{
			UserID:              adm.UserID,
			OrganizationID:      adm.OrganizationID,
			Provider:            providerKeyOf(adm.Provider),
			Model:               strings.ToLower(adm.ModelKey),
			Source:              sourceOf(adm.Source),
			EstimatedInputToks:  adm.EstimatedInputTokens,
			EstimatedOutputToks: 0,
		},
	}
}

// imagesGateRequest is forwardGateRequest for an Images API forward.
//
// The cost unit is an image, not a token: the ceiling prices the catalog's
// per_image / per_request lines for the declared count (DialectImages) and
// has no output bound to find. The count is priced as DECLARED and never
// clamped — the body is the customer's — so one above ImagesCap is reported
// unboundable, which a charged organization sees as a 422 and an uncharged
// one as nothing at all. An edit's image bytes are not a prompt, so the
// input reserve is the handler's text estimate alone.
func imagesGateRequest(adm Admission, classification billingroute.Classification) creditgate.Request {
	unboundable := unreadableFieldReason(adm.UnreadableCostField)
	if unboundable == "" && adm.ImagesCap > 0 && adm.Images > adm.ImagesCap {
		unboundable = fmt.Sprintf("this request asks for %d images and the body is forwarded byte-for-byte, "+
			"so the count cannot be reduced to the %d images one request may produce", adm.Images, adm.ImagesCap)
	}
	return creditgate.Request{
		Classification: classification,
		Dialect:        billingceiling.DialectImages,
		ModelKey:       adm.ModelKey,
		Catalog:        creditgate.CatalogOf(adm.ProviderModel, nil),
		Prices:         creditgate.OfferingPricesOf(adm.ProviderModel),
		ProviderKey:    providerKeyOf(adm.Provider),
		Units: billingceiling.Units{
			InputTokens: adm.EstimatedInputTokens,
			Images:      adm.Images,
			Requests:    1,
		},
		UnboundableReason: unboundable,
		ChargeExempt:      adm.BYOK != nil,
		Limit: billingadmission.LimitReserveRequest{
			UserID:              adm.UserID,
			OrganizationID:      adm.OrganizationID,
			Provider:            providerKeyOf(adm.Provider),
			Model:               strings.ToLower(adm.ModelKey),
			Source:              sourceOf(adm.Source),
			EstimatedInputToks:  adm.EstimatedInputTokens,
			EstimatedOutputToks: 0,
		},
	}
}

// transcriptionGateRequest is forwardGateRequest for a duration-billed
// transcription: the seconds bound is the whole cost (DialectTranscription),
// and there is no output bound to find.
func transcriptionGateRequest(adm Admission, classification billingroute.Classification) creditgate.Request {
	return creditgate.Request{
		Classification: classification,
		Dialect:        billingceiling.DialectTranscription,
		ModelKey:       adm.ModelKey,
		Catalog:        creditgate.CatalogOf(adm.ProviderModel, nil),
		Prices:         creditgate.OfferingPricesOf(adm.ProviderModel),
		ProviderKey:    providerKeyOf(adm.Provider),
		Units: billingceiling.Units{
			AudioInputSeconds: adm.AudioSeconds,
			Requests:          1,
		},
		UnboundableReason: firstNonEmpty(adm.AudioUnbounded, unreadableFieldReason(adm.UnreadableCostField)),
		ChargeExempt:      adm.BYOK != nil,
		Limit: billingadmission.LimitReserveRequest{
			UserID:         adm.UserID,
			OrganizationID: adm.OrganizationID,
			Provider:       providerKeyOf(adm.Provider),
			Model:          strings.ToLower(adm.ModelKey),
			Source:         sourceOf(adm.Source),
		},
	}
}

// dispatch wraps the outbound forward in saga steps S5 through S7 when a gate is
// present, and runs it plainly when one is not.
// reservationExit is what Forward's deferred lattice does with the usage-limit
// reservation when the recorder did not discharge it.
type reservationExit int

const (
	// reservationCancelled: the upstream was never reached, so the capacity was
	// never consumed and the reservation is handed back.
	reservationCancelled reservationExit = iota
	// reservationFinalizedAtEstimate: the upstream was reached, the ticket is
	// BYPASSED (no attempt, so no settlement will ever visit it), and the producer
	// is the only party left to discharge the reservation — at the admission
	// estimate, the best figure it has.
	reservationFinalizedAtEstimate
	// reservationLeftToSettlement: the upstream was reached on an ADMITTED attempt.
	// The reservation belongs to whichever settlement commits the attempt — the
	// in-handler one, or the fenced finalizer for an attempt stranded UNCERTAIN —
	// and the producer must not write a figure the settlement can then never
	// replace.
	reservationLeftToSettlement
)

// reservationExitFor is the defer's decision, factored out of the closure so it
// can be pinned without standing up a gate. See the defer in Forward for why an
// admitted ticket's reservation is not the producer's to finalize.
func reservationExitFor(ticket creditgate.Ticket, upstreamReached bool) reservationExit {
	switch {
	case !upstreamReached:
		return reservationCancelled
	case ticket.ReservationSettledByBilling():
		return reservationLeftToSettlement
	default:
		return reservationFinalizedAtEstimate
	}
}

func dispatch(ctx context.Context, adm Admission, ticket creditgate.Ticket, fn func(context.Context) error) error {
	if adm.Gate == nil {
		return fn(ctx)
	}
	return adm.Gate.Dispatch(ctx, ticket, func(ctx context.Context, _ uuid.UUID) error {
		// The core-minted request key is deliberately NOT forwarded upstream. The
		// forward is byte-for-byte and its headers are the caller's: adding an
		// idempotency header would change the request the customer sent, which is
		// exactly what passthrough exists not to do. The key stays core-side as the
		// committed identity of the interaction, which is what a crash-retry needs.
		return fn(ctx)
	})
}

func providerKeyOf(p *domainmodel.Provider) string {
	if p == nil {
		return ""
	}
	return p.DisplayName
}

// firstNonEmpty is the first of values that is not empty, or "".
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// unreadableFieldReason turns a field name into the ceiling's reason string, and
// the empty name into the empty reason (nothing wrong, nothing to report).
func unreadableFieldReason(field string) string {
	if field == "" {
		return ""
	}
	return fmt.Sprintf(
		"this request's %q field could not be read as a number, and the body is forwarded "+
			"byte-for-byte — so the provider may honour a value this gateway cannot bound",
		field)
}

// bodyShape is what the ceiling needs from a forward body that this layer
// otherwise treats as opaque bytes.
//
// PARSING IT IS NOT A CONTRADICTION OF PASSTHROUGH. Passthrough's promise is that
// the bytes are FORWARDED unchanged, not that they are never read: the usage
// scanner already reads the response for the same reason. What the promise does
// forbid is MUTATION, which is why the choice count below is refused rather than
// clamped — clamping would mean rewriting the customer's body.
type bodyShape struct {
	MaxOutputTokens *int64
	Choices         int64

	// Model is the caller's `model` when it is a string, and Stream whether the
	// body asked for SSE. Both are read for the same reason as the cost fields —
	// the bytes are forwarded, not decoded — and neither is a cost field, so a
	// missing or odd value here never makes the request unboundable.
	Model  string
	Stream bool

	// Unreadable names a cost-bearing field that is PRESENT but could not be
	// interpreted. It is not the same as absent, and treating it as absent was a real
	// under-bound: the body still goes out unchanged, so a `max_tokens` this layer
	// could not read is a limit the provider may well honour.
	//
	// It carries through to the ceiling as an unboundable request, which for a
	// charged org is a 422 and for an uncharged one is nothing at all.
	Unreadable string

	// ClientSession is usagemeta.ClientSessionFromBody's answer, read in the
	// same walk instead of a second decode of the body.
	// bodySessionScan reproduces that function exactly; a test pins it.
	ClientSession string
}

// parseBodyShape extracts the two fields that change what a forward can cost.
//
// It reads all three dialects' spellings because a passthrough provider may be
// serving any of them, and a field this layer fails to find is a field priced at
// its default — which for `n` means pricing one completion for a request that may
// produce twenty.
//
// IT WALKS THE OBJECT KEY BY KEY rather than decoding it into anything, and each
// of the three reasons is a bound that was not holding.
//
// EVERY FIELD INDEPENDENTLY. A single Unmarshal into a struct made every
// cost-bearing field hostage to every other one: `"max_tokens": "512"` (a string,
// which some clients send) failed the whole decode, and the empty shape it
// returned was priced as "no limit declared and one completion" while forty
// completions were forwarded.
//
// EVERY OCCURRENCE OF A DUPLICATE KEY. JSON does not forbid `{"n":40,"n":1}`, and
// decoding into a map or a struct keeps only the LAST — while an upstream parser
// that keeps the first would produce forty. This layer cannot know which the
// provider does, so it takes the MAXIMUM over all occurrences, which is the only
// value that bounds both readings.
//
// CASE-INSENSITIVELY, because encoding/json's own struct matching is: `MAX_TOKENS`
// bound a struct field and would silently vanish from an exact-match map, taking
// the declared limit with it.
//
// A body that is not a JSON object at all yields the zero shape and the ceiling
// falls back to the catalog's own bounds. That is honest degradation rather than a
// refusal, and it has to be: multipart and audio passthrough bodies are not JSON,
// and 422-ing them would take those endpoints offline. A field that is PRESENT but
// unreadable is different — nothing declared is not evidence of a small request,
// but an undecodable limit is positive evidence of one this layer cannot bound —
// and is reported through Unreadable.
func parseBodyShape(raw []byte) bodyShape {
	var session bodySessionScan
	out := walkBodyShape(raw, &session)
	out.ClientSession = session.result()
	return out
}

// walkBodyShape is parseBodyShape's walk. Every member it decodes is also
// shown to session, which stops at exactly the members ClientSessionFromBody
// would have read (the two walks use the same decoder calls, so they end at
// the same malformed byte).
func walkBodyShape(raw []byte, session *bodySessionScan) bodyShape {
	dec := json.NewDecoder(bytes.NewReader(raw))
	open, err := dec.Token()
	if err != nil {
		return bodyShape{}
	}
	if d, ok := open.(json.Delim); !ok || d != '{' {
		return bodyShape{}
	}

	out := bodyShape{}

	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			// Truncated or malformed past this point, so this layer cannot claim to
			// have seen every cost field. Conservative rather than optimistic: what was
			// read is kept, and the request is marked unboundable.
			out.Unreadable = malformedBody
			return out
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if valErr := dec.Decode(&value); valErr != nil {
			out.Unreadable = malformedBody
			return out
		}
		session.observe(key, value)

		// EqualFold, not ToLower, because encoding/json matches struct field names by
		// UNICODE CASE FOLDING and this has to agree with it. They differ: a key
		// spelled `max_tokenſ` (U+017F LONG S) binds a field tagged `max_tokens` under
		// json's fold and survives ToLower unchanged, so a lowercase comparison would
		// have missed a limit the provider's own decoder will honour.
		if strings.EqualFold(key, "model") {
			var m string
			if json.Unmarshal(value, &m) == nil {
				out.Model = m
			}
			continue
		}
		if strings.EqualFold(key, "stream") {
			out.Stream = bytes.Equal(bytes.TrimSpace(value), []byte("true"))
			continue
		}
		folded := foldCostField(key)
		switch folded {
		case "max_tokens", "max_completion_tokens", "max_output_tokens":
			// The LARGEST declared limit wins across BOTH spellings and duplicates. The
			// provider honours one of them and this layer cannot know which, so the
			// bound has to cover the dearest possibility: a ceiling computed on the
			// smaller value would be exceeded by a provider that honoured the larger.
			n, ok := count(value)
			if !ok {
				out.Unreadable = folded
				continue
			}
			if n <= 0 {
				continue
			}
			if out.MaxOutputTokens == nil || n > *out.MaxOutputTokens {
				limit := n
				out.MaxOutputTokens = &limit
			}
		case "n":
			n, ok := count(value)
			if !ok {
				out.Unreadable = "n"
				continue
			}
			if n > out.Choices {
				out.Choices = n
			}
		}
	}

	// More() returning false is NOT proof the object closed. It also returns false
	// at EOF and at either closing delimiter, so `{"n":2` and `{"n":2]` both walked
	// out of the loop looking complete — and a body this layer only partly read is a
	// body it cannot claim to have seen every cost field in. The bytes still reach
	// upstream parsers of varying leniency, so AZ-27 wants the conservative answer.
	closing, closeErr := dec.Token()
	if closeErr != nil {
		out.Unreadable = malformedBody
		return out
	}
	if d, ok := closing.(json.Delim); !ok || d != '}' {
		out.Unreadable = malformedBody
		return out
	}
	// And nothing may follow it. Trailing content means the document is not the
	// single object it was read as, and whatever else is there was not inspected.
	if _, tailErr := dec.Token(); tailErr != io.EOF {
		out.Unreadable = malformedBody
		return out
	}
	return out
}

// bodySessionScan is usagemeta.ClientSessionFromBody folded into the shape
// walk: the same keys, the same "later value replaces" rules, and the same
// early stop once both a metadata session and a prompt_cache_key are found.
type bodySessionScan struct {
	fromMetadata, cacheKey string
	done                   bool
}

func (s *bodySessionScan) observe(key string, value json.RawMessage) {
	if s.done {
		return
	}
	switch {
	case strings.EqualFold(key, "prompt_cache_key"):
		var v string
		if json.Unmarshal(value, &v) == nil {
			if id, ok := usagemeta.Label(v, usagemeta.MaxClientSessionIDLength); ok {
				s.cacheKey = id
			}
		}
	case strings.EqualFold(key, "metadata"):
		s.fromMetadata = usagemeta.SessionFromMetadata(value)
	}
	if s.fromMetadata != "" && s.cacheKey != "" {
		s.done = true
	}
}

func (s *bodySessionScan) result() string {
	if s.fromMetadata != "" {
		return s.fromMetadata
	}
	return s.cacheKey
}

// ── one parse per request ─────────────────────────────
//
// The model gate, the dialect handler and Forward all read the body's shape
// (model, stream, output bounds, the client session). They used to parse the
// same bytes three times; the first reader now parses and the rest reuse it.

const bodyShapeKey = "tokamak.passthrough.body_shape"

type bodyShapeMemo struct {
	raw   []byte
	shape bodyShape
}

// sameBytes reports whether a and b are the same slice (not merely equal
// contents): the memo is only ever reused for the very buffer it was built
// from.
func sameBytes(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// shapeOf is parseBodyShape(raw), computed once per request and buffer. The
// client session it read is handed to usagemeta (RememberBodySession), so
// the routing session key and the usage row reuse it instead of decoding the
// body again. It does not set ClientSessionKey: Forward still does, as
// before, so usage attribution order is unchanged.
func shapeOf(c *gin.Context, raw []byte) bodyShape {
	if c == nil {
		return parseBodyShape(raw)
	}
	if v, ok := c.Get(bodyShapeKey); ok {
		if m, ok := v.(*bodyShapeMemo); ok && sameBytes(m.raw, raw) {
			return m.shape
		}
	}
	shape := parseBodyShape(raw)
	c.Set(bodyShapeKey, &bodyShapeMemo{raw: raw, shape: shape})
	if captured, ok := middlewares.RawBody(c); ok && sameBytes(captured, raw) {
		usagemeta.RememberBodySession(c, shape.ClientSession)
	}
	return shape
}

const jsonObjectKey = "tokamak.passthrough.is_json_object"

type jsonObjectMemo struct {
	raw []byte
	ok  bool
}

// IsJSONObjectRequest is IsJSONObject for the request's body, validated at
// most once per request and buffer (the model gate and the dialect handler
// both ask).
func IsJSONObjectRequest(c *gin.Context, raw []byte) bool {
	if c == nil {
		return IsJSONObject(raw)
	}
	if v, ok := c.Get(jsonObjectKey); ok {
		if m, ok := v.(*jsonObjectMemo); ok && sameBytes(m.raw, raw) {
			return m.ok
		}
	}
	ok := IsJSONObject(raw)
	c.Set(jsonObjectKey, &jsonObjectMemo{raw: raw, ok: ok})
	return ok
}

// ModelOfRequest is ModelOf for the request's body, parsed at most once per
// request (the model gate and the dialect handlers both ask).
func ModelOfRequest(c *gin.Context, raw []byte) string {
	return shapeOf(c, raw).Model
}

// malformedBody is the Unreadable value for a body whose structure, rather than
// one field, defeated the reader.
const malformedBody = "<malformed body>"

// foldCostField canonicalises a body key to the cost field it names, or "".
//
// It exists so the match agrees with encoding/json's own, which folds by Unicode
// simple case-folding rather than by lowercasing — the two differ on characters
// like U+017F LONG S, and the difference is a declared limit this layer would
// otherwise not see while the provider's decoder does.
func foldCostField(key string) string {
	for _, name := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "n"} {
		if strings.EqualFold(key, name) {
			return name
		}
	}
	return ""
}

// count reads one occurrence of a cost-bearing field.
//
// (0, true) is absent or null. ok=false is present and undecodable, which is
// reported as unboundable rather than treated as absent.
//
// IT ROUNDS A FRACTIONAL VALUE UP, and accepts one at all, because `100.0` is what
// several JSON serializers emit for an integer and refusing it would 422 ordinary
// traffic. Rounding UP is the direction that keeps the value a bound: `100.5`
// becomes 101, which covers a provider that truncates and one that rounds.
//
// A value past int64 is UNREADABLE rather than clamped. It is not a number this
// layer can bound anything with, and silently substituting MaxInt64 would produce
// a ceiling nobody could pay.
func count(v json.RawMessage) (int64, bool) {
	if len(v) == 0 || string(v) == "null" {
		return 0, true
	}
	// A QUOTED value is not a number, even when its contents look like one.
	// encoding/json will happily read `"512"` into a json.Number, and accepting it
	// would be an under-bound rather than a convenience: a provider whose parser
	// rejects the string ignores the field and applies its OWN default, which can be
	// larger than the 512 this layer would then have bounded at. Unreadable is the
	// honest answer — the field is present and this layer cannot say what it means.
	if v[0] == '"' {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(v, &num); err != nil {
		return 0, false
	}
	if n, err := num.Int64(); err == nil {
		return n, true
	}

	// EXACT ARITHMETIC FROM HERE, not float64, because float64 loses exactly the
	// digits that decide the answer. `100.00000000000000001` rounds DOWN to 100
	// before any ceiling can be taken; `9223372036854775808` and math.MaxInt64 both
	// become the same float, so the range check passed and the conversion overflowed
	// to a negative int64 — which then read as "no limit declared" and left the
	// request unbounded. Every one of those is an under-bound, and AZ-27 pays for it
	// as platform loss.
	if !safeToEvaluate(string(num)) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(string(num))
	if !ok {
		return 0, false
	}
	// AN INTEGER-VALUED NUMBER OR NOTHING. `100.0` is accepted because several JSON
	// serializers emit an integer that way and refusing it would 422 ordinary
	// traffic; a GENUINE fraction is refused, because no provider takes a fractional
	// token count and so nobody can say what one means.
	//
	// Rounding a fraction up instead looked conservative and was not: `1e-400` ceils
	// to 1, so a body declaring a nonsense limit would have been authorized for a
	// single token while a provider that ignored the field generated its full
	// default. Unreadable is the answer that cannot be gamed.
	if !r.IsInt() {
		return 0, false
	}
	q := new(big.Int).Quo(r.Num(), r.Denom())
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// maxNumberLiteral bounds a cost field's raw JSON digits, and maxNumberExponent
// bounds its scale. A real token limit is four or five characters with no
// exponent at all; both are generous by orders of magnitude.
const (
	maxNumberLiteral  = 40
	maxNumberExponent = 100
)

// safeToEvaluate reports whether a JSON number literal is small enough to hand to
// big.Rat.
//
// THE LENGTH ALONE IS NOT THE BOUND, and believing it was left a hole. `1e1000000`
// is nine characters and inside big.Rat's own limit, so SetString happily builds
// 10^1000000 — some three million bits — for a body that fits in a tweet. That is
// CPU and memory amplification on the request path, before admission, and it lands
// on DISABLED, SHADOW and unenrolled requests too: a billing inspection nobody is
// charged for becoming an outage.
//
// So the EXPONENT is bounded explicitly. 10^100 is already far past int64, so
// nothing inside the bound can be a usable limit that this refuses, and nothing
// outside it costs more than a string scan to reject. Refusing is safe in both
// directions: unreadable is 422 for a credit-authorized row and nothing at all for
// an uncharged one.
func safeToEvaluate(lit string) bool {
	if len(lit) > maxNumberLiteral {
		return false
	}
	i := strings.IndexAny(lit, "eE")
	if i < 0 {
		return true
	}
	exp := strings.TrimLeft(strings.TrimLeft(lit[i+1:], "+-"), "0")
	if exp == "" {
		return true // an exponent of zero, however it was spelled
	}
	if len(exp) > 3 {
		return false // at least 1000, without needing to parse it
	}
	n, err := strconv.Atoi(exp)
	return err == nil && n <= maxNumberExponent
}

// EstimateBodyTokens is the prompt estimate for an OPAQUE forward body.
//
// It exists because passing nothing was a real under-bound: the ceiling then
// priced the entire input side at zero, so a forward's hold covered only its
// output bound and any request with a substantial prompt exceeded it — quietly, on
// every request, until AZ-29's breaker took the route offline.
//
// The body is exactly the bytes that will be sent upstream, so its size is the one
// thing this layer knows without parsing, and the same characters-over-four
// heuristic the metered paths use (usagelimits.EstimateJSONTokens) turns it into a
// figure comparable with theirs. It is an ESTIMATE and inherits the same caveat as
// theirs. This figure remains useful for usage-limit estimates. Billing also
// receives the raw byte count and applies its own envelope allowance and safety
// margin; the usage heuristic alone must not determine the credit hold.
//
// Zero is returned only when no body was captured, which is also the case in which
// Forward refuses to forward at all.
func EstimateBodyTokens(c *gin.Context) int64 {
	raw, ok := middlewares.RawBody(c)
	if !ok || len(raw) == 0 {
		return 0
	}
	return usagelimits.EstimateJSONStringTokens(raw)
}

// ForwardError wraps a passthrough forward failure.
//
// Callers that would otherwise substitute a friendly fallback response must
// detect this and surface a real error status instead. A passthrough caller
// explicitly opted out of every response transformation, so handing them a
// synthetic 200 "having trouble reaching the model" body would hide a real
// upstream failure behind a success — the exact opposite of what the flag asks
// for.
type ForwardError struct {
	Cause error
}

func (e *ForwardError) Error() string {
	if e == nil || e.Cause == nil {
		return "passthrough forward failed"
	}
	return fmt.Sprintf("passthrough forward failed: %v", e.Cause)
}

// ClientMessage is what may be shown to the caller. Deliberately generic:
// client.Do failures surface as *url.Error, whose string embeds the full target
// URL — scheme, internal hostname or IP, and port. Returning Error() verbatim
// would tell any authenticated caller the admin-configured provider's internal
// address every time it is briefly unreachable. The detailed cause is logged
// server-side in Forward.
func (e *ForwardError) ClientMessage() string {
	return "upstream request failed"
}

func (e *ForwardError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// UsageSource tags token_usage rows produced by a passthrough forward.
//
// Distinct from the normal "proxy" source on purpose: their counts come from the
// upstream's own accounting rather than anything core measured, so anyone reading
// usage data needs to be able to tell them apart.
const UsageSource = "passthrough"

// RecordUsage writes one token_usage row for a forwarded request. Shared by
// every endpoint that honours the flag so the rows are identical in shape.
//
// Every forwarded outcome remains a request fact, including successful responses
// without usage. usage_reported=false distinguishes unknown counts and cost from
// measured zeroes; the provider's finish reason and error class remain intact.
//
// Capture follows the response. Production Submit durably journals the event
// before accepting it; a persistence failure is logged rather than changing the
// response the client has already received.
//
// It returns whether it took OWNERSHIP of the usage-limit reservation, which is
// why it needs the limit service. Writing the row finalizes the reservation, and
// finalizing twice double-counts, so exactly one of this function and Forward's
// defer must discharge it — the return value is how they agree which. Every path
// that answers true discharges the group itself, including the ones where the row
// is never written.
func RecordUsage(
	c *gin.Context,
	svc *usagetracking.Service,
	limits *usagelimits.Service,
	userID uint,
	model string,
	providerName string,
	status int,
	usage *inference.PassthroughUsage,
	ids UsageIdentity,
) bool {
	if usage == nil || !usage.Found {
		reported := false
		event := usagetracking.UsageEvent{
			Stream: ids.Stream, OrganizationID: ids.OrganizationID, TeamID: principalTeamOf(c),
			CredentialSource: ids.CredentialSource, PoolCredentialID: ids.PoolCredentialID,
			UserID: userID, Model: model, Provider: providerName, RoutingTarget: routingTargetOf(model, ids),
			ExecutionID: executionID(ids), RecordTokenUsage: true, Source: sourceOf(ids.Source),
			Status: &status, ErrorClass: usagetracking.ClassifyStatus(status), FinishReason: "usage_not_reported", UsageReported: &reported,
		}
		if usage != nil && usage.FinishReason != "" {
			event.FinishReason = usage.FinishReason
		}
		if usage != nil && usage.ErrorClass != "" {
			event.ErrorClass = usage.ErrorClass
		}
		applyBYOK(&event, ids.BYOK, ids.Dialect, nil)
		observeShadowCostUnavailable(ids.ShadowCostPricing)
		applyLatencyAndUpstream(&event, usage)
		if c != nil {
			usagemeta.Collect(c).Apply(&event)
			event.UpstreamRequestID = upstreamRequestIDOf(c, usage)
		}
		if ids.Gate != nil {
			report, err := ids.Gate.Settle(c.Request.Context(), ids.Ticket, creditgate.SettleOutcome{
				Outcome: passthroughOutcome(status, usage), ServingProvider: providerName, UsageKnown: false, Usage: event,
			})
			if err != nil {
				log.Error().Err(err).Msg("[passthrough] unknown-usage settlement pending")
			}
			return report.LimitSettled
		}
		if svc != nil {
			svc.Submit(event)
		}
		return false
	}

	if svc == nil && ids.Gate == nil {
		// Neither a usage service nor a gate: the row will never be written, and the
		// finalize that rides on writing it will never happen either. Forward handed
		// ownership over the moment it called this function, so returning silently
		// here would leak the reservation for the whole limit window.
		//
		// FINALIZE, not cancel: this branch is reached only after the upstream was
		// reached and reported real counts. When it reported none (a failure-only
		// row) there is no group to hand back and the caller's defer still owns it.
		if !usage.Found {
			return false
		}
		// ALL FOUR CLASSES. A cached forward consumes the cache-read tokens as
		// surely as the uncached ones, so finalizing at prompt+completion let a
		// heavily cached caller run 128k tokens against a limit that recorded 12.
		//
		// UNLESS THE REPORT CONTRADICTS ITSELF. The gated path two branches down
		// refuses to rate an inconsistent report; this path has no gate and used
		// to sum the four raw figures regardless, so a negative or overlapping
		// upstream count finalized the quota below (or above) what was consumed.
		// LimitTokens applies the unrated rule here: the headline pair plus the
		// disjoint cache-write class, clamped at zero.
		usagelimitguard.FinalizeActualGroup(context.Background(), limits,
			ids.ReservationGroupID, usage.LimitTokens(), decimal.Zero)
		return true
	}
	errorClass := usagetracking.ClassifyStatus(status)
	if usage.ErrorClass != "" {
		errorClass = usage.ErrorClass
	}
	if !usage.Found && errorClass == "" {
		// Neither counts nor a recordable failure. Nothing was handed over.
		return false
	}
	// Passthrough is byte-for-byte: the client saw exactly what the upstream
	// returned, so status IS the upstream's status. It is still recorded a
	// second time as upstream_status, because the synthesized-502 path below
	// (no status line ever obtained) leaves that column NULL — and "did the
	// upstream answer at all" is the question an analyst asks first when a
	// provider misbehaves. Without the second column every passthrough row
	// read as "never reached", which is what sent the 2026-09-04 dev
	// investigation into the gateway and Cloudflare before anyone curled the
	// provider directly.
	statusVal := status
	reported := true
	event := usagetracking.UsageEvent{
		Stream:   ids.Stream,
		UserID:   userID,
		Model:    model,
		Provider: providerName,
		// A0 EX-1/EX-3, from the ONE minter. It falls back to a fresh mint only when
		// no gate was wired in (the pre-billing configuration), because migration
		// the schema relies on this column being populated unconditionally.
		ExecutionID:   executionID(ids),
		RoutingTarget: routingTargetOf(model, ids),
		InputTokens:   usage.PromptTokens,
		OutputTokens:  usage.CompletionTokens,
		// THE CACHE CLASSES, which this producer could not even decode before. Under
		// Anthropic's schema they are DISJOINT from input_tokens, so a cached Claude
		// Code forward reporting 120k cache-read, 8k cache-creation and 4 input was
		// billed for four prompt tokens — about $0.000012 against a real ~$0.066 —
		// and `token_usage.cache_read_tokens` was 0 on every passthrough row, so no
		// dashboard showed the gap.
		CacheReadTokens:     usage.CacheReadTokens,
		CacheCreationTokens: usage.CacheWriteTokens,
		// The 1h part of the cache writes, a subset of CacheCreationTokens.
		CacheCreation1hTokens: usage.CacheWrite1hTokens,
		// The four classes are recorded as the provider SAID them — the evidence of
		// an anomaly when they disagree — but the TOTAL is the figure the limit is
		// finalized at (the row's writer finalizes the reservation from it, and so
		// does the bypassed-ticket finalize below), so a contradicted report does
		// not sum its impossible parts into the quota.
		TotalTokens:   usage.LimitTokens(),
		Status:        &statusVal,
		ErrorClass:    errorClass,
		FinishReason:  usage.FinishReason,
		UsageReported: &reported,
		// Same container as every other capture path. Passthrough is
		// byte-for-byte on the RESPONSE, not on attribution — the spend is
		// still the credential's, and the credential still belongs to a team.
		TeamID: usagetracking.PrincipalTeamID(c.Request.Context()),
		// Record FINALIZES the reservation as part of writing the row, so the group
		// has to be on the event. Without it the row was written, Forward's deferred
		// discharge was suppressed because it had been, and nothing released the
		// reservation.
		//
		// ONLY when the upstream reported counts. A failure-only row discharges
		// nothing — Forward's defer owns that reservation, and this function answers
		// false to say so.
		UsageLimitReservationGroupID: reservationFor(ids, usage),
		RecordTokenUsage:             true,
		Source:                       sourceOf(ids.Source),
	}
	event.CredentialSource = ids.CredentialSource
	event.PoolCredentialID = ids.PoolCredentialID
	event.OrganizationID = ids.OrganizationID
	// Cost to serve, from the provider model's catalog lines and the counts the
	// upstream reported. Only the row with counts can be priced; the failure row
	// above stays NULL, as does every request whose model has no price line.
	cost, priced := RateUsage(ids.Dialect, ids.ProviderPricing, usage)
	if ids.ShadowCostUnavailable {
		observeShadowCostUnavailable(ids.ShadowCostPricing)
	} else {
		observeShadowCost(ids.Dialect, ids.ShadowCostPricing, cost, priced, usage)
	}
	if priced {
		event.ProviderCostUSD = &cost
	}
	// A transcription has no token figures for the catalog estimate to
	// price, so an unbilled row carries its seconds' price explicitly: at
	// the price it is SOLD at, which under PRICE_SOURCE=offerings is not the
	// cost to serve.
	if usage.AudioSeconds > 0 {
		if sell, ok := RateUsage(ids.Dialect, ids.SellPricing, usage); ok {
			event.CostUSD = sell
			event.HasExplicitCost = true
		}
	}
	applyBYOK(&event, ids.BYOK, ids.Dialect, usage)
	// The failure-only row above always carried latency and the request
	// metadata; this row — the one every SUCCESSFUL forward writes — carried
	// neither, so token_usage had duration, user agent, request id and api key
	// on its 502s and NULL on its 200s (every success row, while every
	// failure row carried them). Latency monitoring, per-key attribution and
	// request-id lookups all keyed off the wrong half of the table.
	applyLatencyAndUpstream(&event, usage)
	// The metadata includes the caller's workload class (X-Tokamak-Workload-Class):
	// stamping it here is what puts the class on the rows that recorded tokens.
	if c != nil {
		usagemeta.Collect(c).Apply(&event)
		event.UpstreamRequestID = upstreamRequestIDOf(c, usage)
	}
	// ── SETTLE, synchronously (ADR-0002 AT-16/AT-17) ─────────────────────────
	//
	// The fire-and-forget goroutine that used to write this row is GONE. AT-16 names
	// it directly: a settlement dropped because the process restarted mid-goroutine
	// is a charge nobody can reconstruct or a hold nobody releases, and the
	// goroutine's own compensating finalize could not run either. The settle context
	// is derived inside the gate with context.WithoutCancel, which is what used to
	// require context.Background() here — cancellation was the only thing that
	// needed dropping, and Background() also threw away the trace and the request id.
	if ids.Gate != nil {
		if usage.Inconsistent {
			// The provider contradicted its own schema — a negative count, or an
			// OpenAI `cached_tokens` larger than the prompt it is a subset of. Logged
			// where an operator will see it, and settled with NO rated figure rather
			// than from numbers that cannot all be true. Repairing it would invent a
			// breakdown the provider never reported.
			log.Error().
				Int("prompt_tokens", usage.PromptTokens).
				Int("completion_tokens", usage.CompletionTokens).
				Int("cache_read_tokens", usage.CacheReadTokens).
				Int("cache_write_tokens", usage.CacheWriteTokens).
				Int("cache_write_1h_tokens", usage.CacheWrite1hTokens).
				Str("contradiction", usage.Contradiction).
				Str("model", model).
				Str("provider", providerName).
				Msg("[passthrough] the upstream's usage report contradicts itself; settling " +
					"with NO rated figure (AT-28l, AT-39)")
		}
		report, err := ids.Gate.Settle(c.Request.Context(), ids.Ticket, creditgate.SettleOutcome{
			// The upstream answered and reported usage — usage.Found is the guard above.
			// Status and delivery errors classify the outcome. Reported tokens
			// remain usable on a 4xx; policy V1 charges evidenced cost (AT-39).
			Outcome:         passthroughOutcome(status, usage),
			ServingProvider: providerName,
			// Presence, less any report that contradicts itself. It was an unconditional
			// `true` while only two classes existed and nothing could disagree.
			UsageKnown:       !usage.Inconsistent,
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			// Priced on their OWN catalog lines (per_1k_cache_read_tokens,
			// per_1k_cache_creation_tokens), which is the whole reason the prompt figure
			// above is the DISJOINT one.
			CacheReadTokens:  usage.CacheReadTokens,
			CacheWriteTokens: usage.CacheWriteTokens,
			// The 1h part of the writes, priced at per_1k_cache_creation_1h_tokens or,
			// on a catalog without that line, at the cache-creation rate.
			CacheWrite1hTokens: usage.CacheWrite1hTokens,
			// The Images API's whole-unit count: what the per_image line rates.
			Images: int64(usage.Images),
			// A transcription's billed seconds: what per_1k_audio_input_seconds rates.
			AudioInputSeconds: int64(usage.AudioSeconds),
			Usage:             event,
		})
		if err != nil {
			log.Error().Err(err).
				Msg("[passthrough] could not settle the forward synchronously; the attempt " +
					"stays resolvable and the finalizer will resolve it")
		}
		if report.LimitSettled {
			return true
		}
		// THE RESERVATION IS ONLY DISCHARGED HERE FOR A BYPASSED TICKET, which is the
		// one case with no attempt and no finalizer behind it. An earlier version
		// finalized on every failure using `event.CostUSD` — which this producer never
		// populates, so it was a literal ZERO — and FinalizeReservationGroup selects
		// only rows still `reserved`, so that zero would survive the real settlement
		// and let a customer walk past their cost limit permanently.
		//
		// FINALIZE rather than cancel: the upstream was reached and the capacity was
		// genuinely consumed, so handing it back would be as wrong as keeping it held.
		usagelimitguard.FinalizeActualGroup(context.Background(), limits,
			ids.ReservationGroupID, event.TotalTokens, event.CostUSD)
		return true
	}
	// No gate: the pre-billing shape, kept so the passthrough tests stay meaningful
	// without a billing stack. Synchronous for the same reason as above.
	if err := svc.Record(c.Request.Context(), event); err != nil {
		log.Warn().Err(err).Msg("[passthrough] failed to record token usage")
		usagelimitguard.FinalizeActualGroup(context.Background(), limits,
			ids.ReservationGroupID, event.TotalTokens, event.CostUSD)
	}
	return true
}

// applyBYOK meters a row the organization's own key served: the internal price
// as the row's cost, the list value beside it, and zero cost to serve — the
// upstream bills the organization, not Tokamak. usage is nil on the
// failure-only row, which then costs nothing.
//
// The byok_internal cost basis also keeps an auto-routed row out of the
// routing report's savings: usagetracking.withRouteBaseline records no
// baseline for it, since a catalog-priced baseline beside the internal price
// would report the organization's discount as a routing saving.
func applyBYOK(e *usagetracking.UsageEvent, m *BYOKMetering, dialect billingceiling.Dialect, usage *inference.PassthroughUsage) {
	if m == nil {
		return
	}
	id := m.OrgCredentialID
	e.OrgCredentialID = &id
	e.CredentialSource = string(credentialsource.SourceOrgKey)
	e.CostBasis = creditgate.CostBasisBYOKInternal
	if m.PricingVersion != "" {
		v := m.PricingVersion
		e.PricingVersion = &v
	}
	e.HasExplicitCost = true
	zero := decimal.Zero
	e.ProviderCostUSD = &zero
	e.CostUSD = decimal.Zero
	if usage == nil {
		return
	}
	if cost, ok := RateUsage(dialect, &m.InternalPricing, usage); ok {
		e.CostUSD = cost
	}
	if m.ListPricing != nil {
		if list, ok := RateUsage(dialect, m.ListPricing, usage); ok {
			e.ListCostUSD = &list
		}
	}
}

// executionID is the canonical A0 EX-1 generation id for a passthrough row.
//
// The gate's id when there is one; a fresh mint when no gate is wired in. It is
// never left nil: the schema drops the interim uniqueness guard on the
// proxy request_id namespace and relies on this column being populated on every
// row in every mode (EX-3).
func executionID(ids UsageIdentity) *uuid.UUID {
	if ids.ExecutionID != nil {
		return ids.ExecutionID
	}
	return usagetracking.NewExecutionID()
}

// reservationFor is the usage-limit group a row discharges, and it is nil unless
// the upstream actually reported counts.
//
// Putting the group on a FAILURE-only row would finalize the reservation from
// inside Record while Forward's defer — which that row does not suppress, because
// RecordUsage answers false for it — finalizes it again. Exactly one of them may.
func reservationFor(ids UsageIdentity, usage *inference.PassthroughUsage) *string {
	if usage == nil || !usage.Found {
		return nil
	}
	return ids.ReservationGroupID
}

// poolCredentialID is the pool id of a credential, nil for the provider key.
func poolCredentialID(c *credentialsource.Credential) *int64 {
	if c == nil {
		return nil
	}
	return c.PoolCredentialID
}

// principalTeamOf is the credential's container, nil-safe in c.
func principalTeamOf(c *gin.Context) *uint {
	if c == nil {
		return nil
	}
	return usagetracking.PrincipalTeamID(c.Request.Context())
}

// sourceOf is the usage row's source column: the host route's own when it gave
// one, UsageSource otherwise.
func sourceOf(source string) string {
	if source != "" {
		return source
	}
	return UsageSource
}

// routingTargetOf is the model actually executed upstream: the substituted
// provider id when the body was rewritten, the caller's model otherwise.
func routingTargetOf(model string, ids UsageIdentity) string {
	if ids.UpstreamModel != "" {
		return ids.UpstreamModel
	}
	return model
}

// upstreamRequestIDOf is the request id the CLIENT saw on this response: the
// upstream's own request-id header when it sent one (the forward mirrors it),
// else the gateway request id the RequestID middleware put on the response.
// It is what Claude Code records as api_request.request_id, so Insights can join
// the telemetry event to this row without guessing from time.
//
// A stream core started early carried Tokamak's headers, not the upstream's,
// so the id the client saw there is the gateway's.
func upstreamRequestIDOf(c *gin.Context, usage *inference.PassthroughUsage) *string {
	var upstream http.Header
	if usage != nil && !usage.EarlyCommitted {
		upstream = usage.ResponseHeader
	}
	return usagemeta.UpstreamRequestID(upstream, middlewares.RequestIDFromContext(c))
}

// applyLatencyAndUpstream copies what the relay measured onto a usage event:
// wall-clock duration, time to first byte, and the status the upstream
// actually answered with. Zero values mean "not measured" / "never answered"
// and are left NULL rather than written as 0, so a NULL upstream_status keeps
// its meaning as the unreachable marker.
func applyLatencyAndUpstream(e *usagetracking.UsageEvent, usage *inference.PassthroughUsage) {
	if e == nil || usage == nil {
		return
	}
	if usage.DurationMs > 0 {
		d := usage.DurationMs
		e.DurationMS = &d
	}
	if usage.FirstByteMs > 0 {
		f := usage.FirstByteMs
		e.TimeToFirstTokenMS = &f
	}
	if usage.UpstreamStatus > 0 {
		u := usage.UpstreamStatus
		e.UpstreamStatus = &u
	}
}

func passthroughOutcome(status int, usage *inference.PassthroughUsage) billingsettle.Outcome {
	if usage != nil && usage.ErrorClass == "client_cancelled" {
		return billingsettle.OutcomeClientDisconnect
	}
	if status >= 400 || (usage != nil && usage.ErrorClass != "") {
		return billingsettle.OutcomeProviderErrorAfterWork
	}
	return billingsettle.OutcomeProviderSuccess
}
