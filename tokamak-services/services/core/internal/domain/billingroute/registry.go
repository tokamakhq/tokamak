package billingroute

import (
	"fmt"
	"sort"
)

// ProviderReachingImport is the import path that makes a handler package a
// candidate producer: it is the only way code under internal/handlers/ can
// issue an outbound call to an upstream model provider.
//
// The conformance check discovers candidates by this import rather than by a
// hand-kept list of package names, because a hand-kept list is exactly what a
// new package is missing from.
const ProviderReachingImport = "tokamak/core/internal/infra/inference"

// WebSearchProviderImport is the second way out: domain/websearch selects a
// web search provider and hands back the adapter that calls it, so a handler
// importing it reaches Serper, Exa or DeepSeek without importing
// infra/inference.
const WebSearchProviderImport = "tokamak/core/internal/domain/websearch"

// ProviderReachingImports is every import that makes a handler package a
// candidate producer.
var ProviderReachingImports = []string{ProviderReachingImport, WebSearchProviderImport}

// PackageDeclaration classifies one handler package. It exists so a package
// that reaches a provider but produces nothing billable can be settled with one
// reviewed statement instead of a row per route — handlers/models has fifteen
// admin routes and none of them is a generation.
type PackageDeclaration struct {
	// HandlerPackage is the import-path suffix, e.g. "handlers/chat".
	HandlerPackage string

	// ReachesProvider mirrors the discovery predicate. It is declared as well as
	// discovered so the two can be compared: a package declared not to reach a
	// provider while importing the inference client is a declaration that has
	// gone stale, and that is worth failing on.
	ReachesProvider bool

	// Producers are this package's classified routes. A package may declare
	// none.
	Producers []Classification

	// MutatingRoutesAreProducers, when false, asserts that no POST/PUT/PATCH
	// route in this package other than those listed in Producers causes a
	// customer-billable generation.
	//
	// This is the escape hatch for admin/catalog packages, and it is a REVIEWED
	// assertion, not a waiver: the conformance check still requires Rationale,
	// and it still fails if the package later starts metering usage or
	// forwarding through passthrough — the two things a generation route cannot
	// avoid doing.
	MutatingRoutesAreProducers bool

	Rationale string

	// FollowUp is mandatory when the package reaches a provider and declares no
	// billable producer.
	FollowUp string
}

// Declarations is the registry. It is a function rather than a package-level
// var so callers cannot mutate it, and so the returned slices cannot be
// aliased into shared state.
//
// Every entry below is a decision about money. The plan's §10 table has five
// rows; this has more, because §10 lists the producers the plan knew about and
// the discovery rule found one it did not:
//
//   - handlers/models reaches a provider for catalog probes (preview/sync),
//     which is a platform-admin operation rather than a customer generation.
//
// Finding those is the gate working as intended.
func Declarations() []PackageDeclaration {
	return []PackageDeclaration{
		{
			HandlerPackage:             "handlers/chat",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "The OpenAI-dialect generation surface. FROZEN public API, so the " +
				"classification travels with the route rather than the path.",
			Producers: []Classification{{
				Producer:        ProducerChatCompletions,
				Kind:            KindHTTPRoute,
				HandlerPackage:  "handlers/chat",
				Method:          "POST",
				Path:            "/v1/chat/completions",
				ReachesProvider: true,
				Admission:       AdmissionCreditOrStatus,
				Charging:        ChargePerSettlementResolution,
				UsageKey:        UsageKeyExecutionID,
				CrashSettlement: CrashFencedFinalizer,
				Rationale: "Plan §10 row 1. Reaches the provider, records usage, and its " +
					"passthrough branch returns before the usage-limit guard today — which is " +
					"one of the two gaps AT-41 exists to close.",
			}},
		},
		{
			HandlerPackage:             "handlers/messages",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "The Anthropic-dialect surface, forwarded byte-for-byte: a generation " +
				"route and the provider's own token counter.",
			Producers: []Classification{
				{
					Producer:        ProducerMessages,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/messages",
					Method:          "POST",
					Path:            "/v1/messages",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale:       "Plan §10 row 1.",
				},
				{
					Producer:        ProducerMessagesCount,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/messages",
					Method:          "POST",
					Path:            "/v1/messages/count_tokens",
					ReachesProvider: true,
					Admission:       AdmissionNone,
					Charging:        ChargeNoneV1,
					UsageKey:        UsageKeyNone,
					CrashSettlement: CrashNotApplicable,
					Rationale: "Forwarded to the provider's own count_tokens endpoint so the " +
						"answer is the provider's. A count is not a generation: no provider " +
						"prices it, so there is no cost to admit, meter or settle.",
					FollowUp: "Forwarded unmetered on purpose: Anthropic does not price a token " +
						"count, so there is no unit to admit or settle. Revisit if a provider ever " +
						"starts billing count_tokens.",
				},
			},
		},
		{
			HandlerPackage:             "handlers/responses",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "The Responses-dialect surface, forwarded byte-for-byte: one " +
				"generating route plus the id-addressed retrieve/delete/cancel/input_items " +
				"routes, each forwarded to the provider that minted the id.",
			Producers: []Classification{
				{
					Producer:        ProducerResponses,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/responses",
					Method:          "POST",
					Path:            "/v1/responses",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "Plan §10 row 1. One forward, streaming or not; the " +
						"settlement runs in the passthrough producer once the upstream answered.",
				},
				{
					Producer:        ProducerResponsesReadOnly,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/responses",
					Method:          "POST",
					Path:            "/v1/responses/:response_id/cancel",
					ReachesProvider: true,
					Admission:       AdmissionNone,
					Charging:        ChargeNoneV1,
					UsageKey:        UsageKeyNone,
					CrashSettlement: CrashNotApplicable,
					Rationale: "Forwarded to the provider that minted the id. The generation it " +
						"interrupts belongs to the attempt that opened it, and that attempt " +
						"settles through its own resolution — a cancel must not settle " +
						"anything itself (AT-35).",
					FollowUp: "Forwarded unmetered on purpose: retrieve/delete/cancel/input_items " +
						"are control calls over an already-priced generation and no provider " +
						"prices them.",
				},
			},
		},
		{
			HandlerPackage:             "handlers/systemone",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "TypeSafe's Jev System One dialect, forwarded byte-for-byte to a " +
				"provider of kind jev: one evaluation route, no streaming, no sibling " +
				"control calls. Not a frozen surface, so the classification is keyed on " +
				"the path like every other row.",
			Producers: []Classification{{
				Producer:        ProducerSystemOne,
				Kind:            KindHTTPRoute,
				HandlerPackage:  "handlers/systemone",
				Method:          "POST",
				Path:            "/v1/systemone",
				ReachesProvider: true,
				Admission:       AdmissionCreditOrStatus,
				Charging:        ChargePerSettlementResolution,
				UsageKey:        UsageKeyExecutionID,
				CrashSettlement: CrashFencedFinalizer,
				Rationale: "Plan §10 row 1 shape: reaches the provider, records usage from " +
					"the answer's usage.input_tokens / output_tokens, and settles through " +
					"the passthrough producer once the upstream answered. Jev prices input " +
					"tokens only; the output class is a priced zero line, not a missing one.",
			}},
		},
		{
			HandlerPackage:             "handlers/image",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "The Images API, forwarded byte-for-byte to the catalog provider of " +
				"the requested model (passthrough) and priced per image.",
			Producers: []Classification{
				{
					Producer:        ProducerImageGeneration,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/image",
					Method:          "POST",
					Path:            "/v1/images/generations",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "Plan §10 row 1 lists image alongside the dialects. " +
						"ADR-0001 AZ-27 applies with force here: the cost is bounded by the " +
						"image count, and the body goes out unchanged, so a count over the cap " +
						"is refused 422 rather than clamped.",
				},
				{
					Producer:        ProducerImageEdit,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/image",
					Method:          "POST",
					Path:            "/v1/images/edits",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale:       "Same provider surface and same unit-cap reasoning as generations.",
				},
			},
		},
		{
			HandlerPackage:             "handlers/websearch",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "POST /v1/web_search and POST /v1/web_fetch: one call to a web search " +
				"provider (Serper, Exa, DeepSeek) configured in the console, priced per call " +
				"from the provider's own settings.",
			Producers: []Classification{
				{
					Producer:        ProducerWebSearch,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/websearch",
					Method:          "POST",
					Path:            "/v1/web_search",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "One search at the provider's per_web_search price. A call that " +
						"returns no results, fails or times out is released uncharged.",
				},
				{
					Producer:        ProducerWebFetch,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/websearch",
					Method:          "POST",
					Path:            "/v1/web_fetch",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "One page fetch at the provider's per_request price. A page that " +
						"cannot be fetched is released uncharged.",
				},
			},
		},
		{
			HandlerPackage:             "handlers/audio",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "The OpenAI Audio transcription API, forwarded to the catalog provider " +
				"of the requested model (passthrough) and priced per second of audio.",
			Producers: []Classification{{
				Producer:        ProducerAudioTranscription,
				Kind:            KindHTTPRoute,
				HandlerPackage:  "handlers/audio",
				Method:          "POST",
				Path:            "/v1/audio/transcriptions",
				ReachesProvider: true,
				Admission:       AdmissionCreditOrStatus,
				Charging:        ChargePerSettlementResolution,
				UsageKey:        UsageKeyExecutionID,
				CrashSettlement: CrashFencedFinalizer,
				Rationale: "Duration-billed: the ceiling is per_1k_audio_input_seconds for an " +
					"upper bound on the upload's duration, and the settlement rates the seconds " +
					"upstream reports in its usage block.",
			}},
		},
		{
			HandlerPackage:  "handlers/realtime",
			ReachesProvider: true,
			// client_secrets mints a Tokamak token and hangup ends a call; neither
			// starts a generation. The generations are the turns inside a session.
			MutatingRoutesAreProducers: false,
			Rationale: "The OpenAI Realtime API over WebSocket and WebRTC. Core terminates the " +
				"session (or holds the call's control channel) and admits and settles every turn " +
				"as its own attempt.",
			Producers: []Classification{
				{
					Producer:        ProducerRealtimeTurn,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/realtime",
					Method:          "GET",
					Path:            "/v1/realtime",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "One attempt per turn: admitted before core sends response.create " +
						"upstream (core turns automatic responses off and creates them itself), " +
						"bounded by the model's context length and the session's output cap, " +
						"settled from that turn's response.done usage.",
				},
				{
					Producer:        ProducerRealtimeCallTurn,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/realtime",
					Method:          "POST",
					Path:            "/v1/realtime/calls",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "A WebRTC call's turns, settled from the control channel core holds. " +
						"The browser starts turns directly, so each is admitted when it is seen " +
						"(response.created) and an exhausted balance cancels and hangs up the call.",
				},
				{
					Producer:        ProducerAudioSpeech,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/realtime",
					Method:          "POST",
					Path:            "/v1/audio/speech",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "Text read aloud by a Realtime model, one attempt per sentence (and per " +
						"retry of a sentence whose read-back did not match): admitted before core sends " +
						"its out-of-band response.create, bounded by the sentence's length, settled from " +
						"that turn's response.done usage.",
				},
				{
					Producer:        ProducerRealtimeTranscription,
					Kind:            KindInHandlerForwarder,
					HandlerPackage:  "handlers/realtime",
					ReachesProvider: true,
					Admission:       AdmissionCreditOrStatus,
					Charging:        ChargePerSettlementResolution,
					UsageKey:        UsageKeyExecutionID,
					CrashSettlement: CrashFencedFinalizer,
					Rationale: "A session's input transcription, billed on the transcription model per " +
						"second of the committed item's audio, which bounds it.",
				},
			},
		},
		{
			HandlerPackage:             "handlers/passthrough",
			ReachesProvider:            true,
			MutatingRoutesAreProducers: true,
			Rationale: "Byte-for-byte provider forwarding. It mounts NO route: it is a " +
				"branch inside the chat, messages and responses handlers, taken when the " +
				"selected provider is flagged passthrough. §10 lists it as a producer, so it " +
				"is classified as one even though there is no path to attach the row to.",
			Producers: []Classification{{
				Producer:        ProducerPassthrough,
				Kind:            KindInHandlerForwarder,
				HandlerPackage:  "handlers/passthrough",
				ReachesProvider: true,
				Admission:       AdmissionCreditOrStatus,
				Charging:        ChargePerSettlementResolution,
				UsageKey:        UsageKeyExecutionID,
				CrashSettlement: CrashFencedFinalizer,
				Rationale: "The forward inherits the host route's attempt — it is the same " +
					"generation, so it must not mint a second execution_id (A0 EX-1: one per " +
					"attempt). Classified separately because the branch currently returns " +
					"before the usage-limit guard runs, which is the concrete gap AT-41 names.",
			}},
		},
		{
			HandlerPackage:  "handlers/otlpingest",
			ReachesProvider: false,
			Rationale: "Telemetry ingest. It records usage that ALREADY happened elsewhere " +
				"and contacts no provider, which is why it needs no admission and produces no " +
				"attempt row at all (AT-22).",
			Producers: []Classification{
				{
					Producer:        ProducerOTLPTaskLogs,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/otlpingest",
					Method:          "POST",
					Path:            "/v1/metrics/:taskId/v1/logs",
					ReachesProvider: false,
					Admission:       AdmissionNone,
					Charging:        ChargeNoneV1,
					UsageKey:        UsageKeyOTLPRequestID,
					CrashSettlement: CrashNotApplicable,
					Rationale: "Plan §10 row 2: usage-only in v1. It keys on the exporter's " +
						"deduplication value in its own namespace (A0 EX-4) precisely because " +
						"Tokamak does not mint that value and cannot guarantee it against " +
						"proxy traffic. Codex rows report zero cost explicitly and are kept " +
						"that way — recomputing them would invent charges.",
					FollowUp: "Charging OTLP usage requires an admission decision the exporter " +
						"cannot participate in (the work is already done when the record " +
						"arrives), so it stays usage-only until a design exists. Tracked as a " +
						"plan §3 phase-2 item, not as an oversight.",
				},
				{
					Producer:        ProducerOTLPUserLogs,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/otlpingest",
					Method:          "POST",
					Path:            "/v1/telemetry/users/:userId/v1/logs",
					ReachesProvider: false,
					Admission:       AdmissionNone,
					Charging:        ChargeNoneV1,
					UsageKey:        UsageKeyOTLPRequestID,
					CrashSettlement: CrashNotApplicable,
					Rationale:       "As the task-scoped logs endpoint; same funnel, different subject path.",
					FollowUp:        "As the task-scoped logs endpoint.",
				},
				{
					Producer:        ProducerOTLPDrainStub,
					Kind:            KindHTTPRoute,
					HandlerPackage:  "handlers/otlpingest",
					Method:          "POST",
					Path:            "/v1/metrics/:taskId/v1/metrics",
					ReachesProvider: false,
					Admission:       AdmissionNone,
					Charging:        ChargeNoneV1,
					UsageKey:        UsageKeyNone,
					CrashSettlement: CrashNotApplicable,
					Rationale: "Drain-and-200 stub. It exists so an exporter does not re-queue " +
						"forever; it parses nothing and records nothing.",
					FollowUp: "None needed: no provider is reached and no usage is recorded, so " +
						"there is no absorbed cost to account for.",
				},
			},
			// The remaining five OTLP routes (the telemetry metrics stub and the
			// four traces stubs) are the same drain-and-200 handler; they are
			// covered by MutatingRoutesAreProducers = false plus this rationale
			// rather than by five identical rows.
		},
		{
			HandlerPackage:  "handlers/models",
			ReachesProvider: true,
			Rationale: "Reaches a provider only to probe its model catalog " +
				"(PreviewProviderModels, SyncProviderModels). Those are platform-admin " +
				"operations against a provider's /models surface, not generations on a " +
				"customer's behalf: no tokens are produced, no usage row is written, and the " +
				"caller is an admin rather than a paying principal.",
			FollowUp: "Catalog probes are a platform operating cost, not a customer cost. If " +
				"a provider ever starts charging for catalog reads, this becomes a platform " +
				"expense to budget rather than a customer charge to admit.",
		},
	}
}

// Lookup returns the classification for a route, if one is declared.
func Lookup(method, path string) (Classification, bool) {
	for _, d := range Declarations() {
		for _, c := range d.Producers {
			if c.Kind == KindHTTPRoute && c.Method == method && c.Path == path {
				return c, true
			}
		}
	}
	return Classification{}, false
}

// MustLookup is the form C1's route wiring uses. It panics rather than
// returning a zero value, because a zero Classification would default to
// "AdmissionNone, ChargeNoneV1" — the most permissive possible answer — and a
// route that reaches a provider under that default is unmetered spend that
// boots cleanly.
func MustLookup(method, path string) Classification {
	c, ok := Lookup(method, path)
	if !ok {
		panic(fmt.Sprintf(
			"billingroute: %s %s has no billing classification. Add it to "+
				"billingroute.Declarations() before mounting it (ADR-0002 AT-41): a route "+
				"that reaches a provider with no classification is unmetered spend.",
			method, path))
	}
	return c
}

// LookupProducer returns the classification for a producer key.
//
// It exists for the producers that have NO route of their own — passthrough is
// the case, and the only one today. MustLookup keys on (method, path), which a
// KindInHandlerForwarder deliberately does not carry (Validate refuses one that
// does), so a forwarder cannot be looked up that way at all.
func LookupProducer(p Producer) (Classification, bool) {
	for _, d := range Declarations() {
		for _, c := range d.Producers {
			if c.Producer == p {
				return c, true
			}
		}
	}
	return Classification{}, false
}

// MustLookupProducer is the form the in-handler forwarders use. It panics for the
// same reason MustLookup does: a zero Classification defaults to "AdmissionNone,
// ChargeNoneV1" — the most permissive answer available — and a producer that
// reaches a provider under that default is unmetered spend that boots cleanly.
func MustLookupProducer(p Producer) Classification {
	c, ok := LookupProducer(p)
	if !ok {
		panic(fmt.Sprintf(
			"billingroute: producer %q has no billing classification. Add it to "+
				"billingroute.Declarations() before gating it (ADR-0002 AT-41).", p))
	}
	return c
}

// ProducerOf returns the producer key for a route.
func ProducerOf(method, path string) (Producer, bool) {
	c, ok := Lookup(method, path)
	return c.Producer, ok
}

// DeclarationFor returns the package declaration for an import-path suffix.
func DeclarationFor(handlerPackage string) (PackageDeclaration, bool) {
	for _, d := range Declarations() {
		if d.HandlerPackage == handlerPackage {
			return d, true
		}
	}
	return PackageDeclaration{}, false
}

// DeclaredPackages returns every declared handler package, sorted.
func DeclaredPackages() []string {
	decls := Declarations()
	out := make([]string, 0, len(decls))
	for _, d := range decls {
		out = append(out, d.HandlerPackage)
	}
	sort.Strings(out)
	return out
}

// BillableProducers returns every producer that may debit a customer.
func BillableProducers() []Classification {
	var out []Classification
	for _, d := range Declarations() {
		for _, c := range d.Producers {
			if c.Billable() {
				out = append(out, c)
			}
		}
	}
	return out
}

// Validate checks the registry's internal consistency. It returns every
// problem rather than the first, so a review sees the whole picture.
//
// The rules are the ones that make a classification MEAN something. A registry
// that type-checks but says "reaches a provider, charges nothing, no follow-up"
// has recorded a decision nobody made.
func Validate() []error {
	var problems []error
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Errorf(format, args...))
	}

	seenPackage := map[string]bool{}
	seenRoute := map[string]string{}

	for _, d := range Declarations() {
		if d.HandlerPackage == "" {
			add("a package declaration has no HandlerPackage")
			continue
		}
		if seenPackage[d.HandlerPackage] {
			add("%s: declared twice", d.HandlerPackage)
		}
		seenPackage[d.HandlerPackage] = true

		if d.Rationale == "" {
			add("%s: Rationale is mandatory — an unexplained classification is a value "+
				"someone can change without argument", d.HandlerPackage)
		}

		var anyBillable bool
		for _, c := range d.Producers {
			if c.HandlerPackage != d.HandlerPackage {
				add("%s: producer %q claims package %q", d.HandlerPackage, c.Producer, c.HandlerPackage)
			}
			if c.Rationale == "" {
				add("%s/%s: Rationale is mandatory", d.HandlerPackage, c.Producer)
			}
			if c.Billable() {
				anyBillable = true
			}

			switch c.Kind {
			case KindHTTPRoute:
				if c.Method == "" || c.Path == "" {
					add("%s/%s: an http_route needs a method and a path", d.HandlerPackage, c.Producer)
					break
				}
				key := c.Method + " " + c.Path
				if prior, dup := seenRoute[key]; dup {
					add("%s: declared twice (also under %s)", key, prior)
				}
				seenRoute[key] = d.HandlerPackage
			case KindInHandlerForwarder:
				if c.Method != "" || c.Path != "" {
					add("%s/%s: an in-handler forwarder has no route of its own, so it must "+
						"carry no method or path", d.HandlerPackage, c.Producer)
				}
			default:
				add("%s/%s: unknown RouteKind %q", d.HandlerPackage, c.Producer, c.Kind)
			}

			// A billable producer is exactly the AT-18/§10 shape: it needs
			// admission, it keys usage on execution_id, and it settles through
			// the fenced finalizer. Any other combination is a producer that
			// charges money without one of the three things that makes the charge
			// recoverable.
			if c.Billable() {
				if !c.ReachesProvider {
					add("%s/%s: charges per settlement resolution but does not reach a "+
						"provider — there is nothing to charge for", d.HandlerPackage, c.Producer)
				}
				if c.Admission != AdmissionCreditOrStatus {
					add("%s/%s: charges per settlement resolution but declares admission %q; "+
						"a debit with no admission is a charge nobody authorized",
						d.HandlerPackage, c.Producer, c.Admission)
				}
				if c.UsageKey != UsageKeyExecutionID {
					add("%s/%s: charges per settlement resolution but keys usage on %q; A0 EX-3 "+
						"makes execution_id the join between the metering half and the money half",
						d.HandlerPackage, c.Producer, c.UsageKey)
				}
				if c.CrashSettlement != CrashFencedFinalizer {
					add("%s/%s: charges per settlement resolution but declares crash "+
						"settlement %q; an interrupted charge with no finalizer is a permanent hold",
						d.HandlerPackage, c.Producer, c.CrashSettlement)
				}
			}

			// The converse: no admission means no attempt row, so nothing can be
			// settled or reaped.
			if c.Admission == AdmissionNone && c.CrashSettlement == CrashFencedFinalizer {
				add("%s/%s: declares no admission but a fenced finalizer; the finalizer "+
					"resolves authorizations, and there is none", d.HandlerPackage, c.Producer)
			}

			// The absorbed-cost rule, per route.
			if c.ReachesProvider && !c.Billable() && c.FollowUp == "" {
				add("%s/%s: reaches a provider and charges nothing, so the platform absorbs a "+
					"real cost. FollowUp is mandatory for that combination — it is how "+
					"'wholly unmetered' stops surviving a review",
					d.HandlerPackage, c.Producer)
			}
		}

		// The absorbed-cost rule, per package: a package that reaches a provider
		// and declares no billable producer at all is the "unmetered producer"
		// case one level up.
		if d.ReachesProvider && !anyBillable && d.FollowUp == "" {
			add("%s: reaches a provider and declares no billable producer, so FollowUp is "+
				"mandatory", d.HandlerPackage)
		}
	}

	// §10 coverage, by name. The discovery rule cannot find OTLP (it reaches no
	// provider) or passthrough (it mounts no route), so the plan's own list is
	// checked explicitly.
	required := []Producer{
		ProducerChatCompletions, ProducerMessages, ProducerResponses,
		ProducerPassthrough, ProducerImageGeneration, ProducerOTLPTaskLogs,
	}
	declared := map[Producer]bool{}
	for _, d := range Declarations() {
		for _, c := range d.Producers {
			declared[c.Producer] = true
		}
	}
	for _, p := range required {
		if !declared[p] {
			add("plan §10 producer %q is not classified", p)
		}
	}

	return problems
}
