// Package billingroute is the canonical producer table of the billing plan
// §10, expressed as code, plus the rules that make it checkable.
//
// ADR-0002 AT-41: "Every producer of inference is enumerated and classified,
// and the classification is CI-enforced: a new route that reaches a provider
// without a billability classification MUST fail the build." The build failure
// is the point. A route that reaches an upstream provider and nobody decided
// whether it costs money is not a gap in a document — it is unmetered spend,
// and the two gaps the plan already calls out (passthrough bypassing the
// usage-limit guard, image generation wholly unmetered) both got in exactly
// that way: by being added without the question being asked.
//
// The enforcement lives in conformance_test.go, which discovers
// provider-reaching handler packages from the source tree rather than from this
// file, so a package that is missing here is discovered rather than overlooked.
//
// This package is pure data plus predicates. It imports nothing from handlers,
// infra or bootstrap (R1, depguard's domain-purity fence).
package billingroute

// Producer is the stable key for one inference producer. It is written onto
// every attempt row (billing_attempts.route_producer) so a settlement can be
// re-read against the classification that admitted it, and it survives route
// renames — the path is a wire detail, the producer is the thing money is
// attributed to.
type Producer string

const (
	ProducerChatCompletions   Producer = "chat.completions"
	ProducerMessages          Producer = "messages.create"
	ProducerMessagesCount     Producer = "messages.count_tokens"
	ProducerResponses         Producer = "responses.create"
	ProducerImageGeneration   Producer = "images.generations"
	ProducerImageEdit         Producer = "images.edits"
	ProducerOTLPTaskLogs      Producer = "otlp.task_logs"
	ProducerOTLPUserLogs      Producer = "otlp.user_logs"
	ProducerOTLPDrainStub     Producer = "otlp.drain_stub"
	ProducerPassthrough       Producer = "passthrough.forward"
	ProducerResponsesReadOnly Producer = "responses.read"
	ProducerSystemOne         Producer = "systemone.evaluate"
	// The voice producers. A realtime session is one route but many
	// generations: each turn (response.create → response.done) is its own
	// attempt, and each transcribed input item is another on the
	// transcription model.
	ProducerAudioTranscription    Producer = "audio.transcriptions"
	ProducerRealtimeTurn          Producer = "realtime.turn"
	ProducerRealtimeCallTurn      Producer = "realtime.call_turn"
	ProducerRealtimeTranscription Producer = "realtime.transcription"
	ProducerAudioSpeech           Producer = "audio.speech"
	// The web tools: one call of a search provider (handlers/websearch).
	ProducerWebSearch Producer = "web.search"
	ProducerWebFetch  Producer = "web.fetch"
)

// There is deliberately no Producer key for handlers/documents' OCR scan or for
// handlers/models' catalog probes. Both packages reach a provider and are
// declared at PACKAGE level with a Rationale and a FollowUp, because neither
// produces a customer-billable generation — and minting a producer key for a
// non-producer would put a value on the attempt row's route_producer column
// that no attempt row will ever carry.

// Admission is how a producer obtains permission to contact a provider.
type Admission string

const (
	// AdmissionCreditOrStatus is the §10 cell "credit authorization (ENFORCED)
	// or status admission (SHADOW/FREE)". Which of the three admission kinds
	// applies is a per-request property of the wallet's activation state
	// (ADR-0002 AT-1), not of the route — the route only declares that it needs
	// admission at all.
	AdmissionCreditOrStatus Admission = "credit_authorization_or_status"

	// AdmissionNone means the producer contacts no provider on behalf of a
	// customer, so there is nothing to admit.
	AdmissionNone Admission = "none"
)

// Charging is what a producer may debit.
type Charging string

const (
	// ChargePerSettlementResolution: the customer is debited exactly
	// customer_charge from the attempt's single settlement resolution
	// (ADR-0002 AT-18).
	ChargePerSettlementResolution Charging = "per_settlement_resolution"

	// ChargeNoneV1 means no customer debit in v1. It is NOT the same as "free":
	// a producer that reaches a provider and charges nothing is absorbing a real
	// cost, which is why FollowUp is mandatory for that combination.
	ChargeNoneV1 Charging = "none_v1"
)

// UsageKey is the identifier a producer's usage rows are keyed on.
type UsageKey string

const (
	// UsageKeyExecutionID is the A0 EX-1 server-minted per-attempt id.
	UsageKeyExecutionID UsageKey = "execution_id"

	// UsageKeyOTLPRequestID is the exporter-supplied deduplication key, unique
	// only within source='otlp' (A0 EX-4). It is deliberately a different key
	// space: Tokamak does not mint it and cannot guarantee it against proxy
	// traffic.
	UsageKeyOTLPRequestID UsageKey = "otlp_request_id"

	// UsageKeyNone means the producer records no usage row.
	UsageKeyNone UsageKey = "none"
)

// CrashSettlement is how an interrupted producer is resolved.
type CrashSettlement string

const (
	// CrashFencedFinalizer is the §10 cell "fenced finalizer + billability
	// matrix" (ADR-0002 §5, §9).
	CrashFencedFinalizer CrashSettlement = "fenced_finalizer_and_billability_matrix"

	// CrashNotApplicable is for producers with no authorization to resolve. It
	// does not mean "nothing to clean up" — it means no MONEY decision is
	// pending, which is the only thing the finalizer exists for.
	CrashNotApplicable CrashSettlement = "n/a"
)

// RouteKind distinguishes a mounted HTTP route from an in-handler forwarder.
type RouteKind string

const (
	// KindHTTPRoute is a route registered through contract.Registrar.
	KindHTTPRoute RouteKind = "http_route"

	// KindInHandlerForwarder is a producer with no route of its own. Passthrough
	// is the case: handlers/passthrough.Forward is called from inside the chat,
	// messages and responses handlers when the selected provider is flagged
	// passthrough, so there is no path to classify — only a branch. §10 lists it
	// as a producer anyway, and it must be classified anyway, because it is the
	// branch that currently returns before the usage-limit guard runs.
	KindInHandlerForwarder RouteKind = "in_handler_forwarder"
)

// Classification is one row of the §10 producer table.
type Classification struct {
	Producer Producer
	Kind     RouteKind

	// HandlerPackage is the import-path suffix of the package that registers
	// the route, e.g. "handlers/chat". The conformance check discovers packages
	// from the tree and matches them against this field, so it is what ties a
	// declaration to the code it describes.
	HandlerPackage string

	// Method and Path are the route as contract.Registrar records it (full path
	// including the group prefix). Empty for KindInHandlerForwarder.
	Method string
	Path   string

	// ReachesProvider says whether this producer causes an outbound call to an
	// upstream model provider on behalf of the caller. It is the fact the whole
	// gate turns on.
	ReachesProvider bool

	Admission       Admission
	Charging        Charging
	UsageKey        UsageKey
	CrashSettlement CrashSettlement

	// Rationale is mandatory. A classification without a stated reason is a
	// value someone can change without argument.
	Rationale string

	// FollowUp is mandatory when ReachesProvider is true and Charging is
	// ChargeNoneV1 — i.e. exactly when the platform absorbs a real provider
	// cost. Leaving that combination unexplained is how "wholly unmetered"
	// survives a review.
	FollowUp string
}

// Billable reports whether this producer may debit a customer.
func (c Classification) Billable() bool {
	return c.Charging == ChargePerSettlementResolution
}

// RequiresAttempt reports whether an admission attempt row must exist for this
// producer. It is the predicate C1's handlers branch on.
//
// It is derived from Admission rather than stored, because an attempt row and
// an admission decision are the same fact: the row IS the durable record of the
// decision (ADR-0002 Context), so a producer that needs one without the other
// is not expressible.
func (c Classification) RequiresAttempt() bool {
	return c.Admission == AdmissionCreditOrStatus
}
