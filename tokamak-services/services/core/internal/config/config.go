package config

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// pgIdentRE matches an unquoted Postgres identifier (letter/underscore then
// letters/digits/underscores). Used to validate config-supplied schema names
// before they are interpolated into SQL or DSN options.
//
// Mirrors tokamak/contract/dbutil.PgIdentRE; kept as a local copy because
// the config package is intentionally a low-level leaf and should not pull
// in the dbutil dependency just for one regex.
var pgIdentRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Global singleton for backwards compatibility with envs package
var globalConfig *Config

// The process-wide billing activation modes this config accepts.
//
// They are string constants here rather than the billingattempt.Mode type
// because config is intentionally a low-level leaf: importing a domain package
// for two string values would make every domain change a potential config
// change. The two are pinned together by a test in the billing wiring.
const (
	// BillingModeDisabled is the default. Nothing is written, nothing is
	// contacted, and the request path is unchanged.
	BillingModeDisabled = "DISABLED"

	// BillingModeShadow observes and charges nothing (ADR-0002 AT-4: never
	// debited, not even later). Billing IS consulted per org; its answer is capped
	// at SHADOW.
	BillingModeShadow = "SHADOW"

	// BillingModeAuthority uses billing's per-org activation answer verbatim,
	// enforcing modes included. It is the setting under which money moves, and it
	// is a separate value from the per-org state names on purpose: it says "this
	// process will act on what billing decides", never "every org is enforced".
	BillingModeAuthority = "AUTHORITY"
)

// Config holds all environment backed configuration for tokamak-core.
type Config struct {
	MCPAllowedOrigins      []string        `env:"TOKAMAK_MCP_ALLOWED_ORIGINS" envSeparator:","`
	GitHubAppID            int64           `env:"TOKAMAK_GITHUB_APP_ID"`
	GitHubPrivateKey       string          `env:"TOKAMAK_GITHUB_PRIVATE_KEY"`
	GitHubWebhookSecret    string          `env:"TOKAMAK_GITHUB_WEBHOOK_SECRET"`
	GitHubApprovedBindings string          `env:"TOKAMAK_GITHUB_APPROVED_BINDINGS"`
	GitHubBindings         map[int64]int64 `env:"-"`

	InferenceTrafficPolicy string `env:"INFERENCE_TRAFFIC_POLICY"`
	// InferenceCooldownMax bounds how long ONE upstream 429 can park a
	// provider. The cooldown is checked before every capacity limit, so while
	// it holds, every caller of that provider is refused -- which makes a long
	// upstream Retry-After an outage we inflict on ourselves long after the
	// upstream recovered. It ships at 60 s: a few more upstream 429s
	// while the provider recovers is cheaper than minutes of instant refusals
	// for every caller. An operator can still raise it, up to
	// trafficlimit.MaxCooldown (15 min).
	InferenceCooldownMax time.Duration `env:"INFERENCE_COOLDOWN_MAX" envDefault:"60s"`
	// HTTP Server
	HTTPPort    int `env:"HTTP_PORT" envDefault:"8080"`
	MetricsPort int `env:"METRICS_PORT" envDefault:"9091"`

	// InferenceDialectRefusals lists the frozen inference routes whose
	// admission refusals (credit gate, usage limit, traffic-guard) are written
	// in the route's own error dialect instead of the flat AZ-30 envelope (B3):
	// "messages" answers Anthropic's {"type":"error","error":{...}}, "chat" and
	// "responses" answer OpenAI's {"error":{...}}; "all" is all three. Status,
	// Retry-After and the `billing` / `result` siblings are unchanged. Empty
	// (the default) keeps the flat envelope on every route, byte for byte.
	InferenceDialectRefusals []string `env:"INFERENCE_DIALECT_REFUSALS" envSeparator:","`

	// UnknownModelRejectTTL is how long the model gate keeps the 404 it
	// recorded for an (organization, route, model) that nothing can serve, so
	// a repeat is answered before the body is validated or parsed and before
	// the user load (handlers/modelgate). Every replay still
	// re-checks the catalog resolution and the organization's own keys, so a
	// model that becomes servable stops being refused as soon as the resolution
	// cache sees it. 0 turns the replay off; the answer is then the handler's
	// on every request, as before.
	UnknownModelRejectTTL time.Duration `env:"UNKNOWN_MODEL_REJECT_TTL" envDefault:"30s"`

	// Database - Read/Write Split (required, no defaults)
	DBPostgresqlWriteDSN string `env:"DB_POSTGRESQL_WRITE_DSN,notEmpty"`
	DBPostgresqlRead1DSN string `env:"DB_POSTGRESQL_READ1_DSN"` // Optional read replica
	// DBSchema is the Postgres schema that holds every table this service
	// reads or writes. Threaded into GORM (via search_path on each
	// connection) and into the migration runner. Renaming is supported but
	// requires moving existing data (see docs/reference/db-schema-rename.md).
	DBSchema string `env:"TOKAMAK_CORE_DB_SCHEMA" envDefault:"llm_api"`

	// Scoped signing material for audited operator impersonation. Inbound
	// authentication continues to require gateway delegation verification.
	JWTSigningSecret   string        `env:"TOKAMAK_CORE_IMPERSONATION_SIGNING_SECRET"`
	JWTAccessTokenTTL  time.Duration `env:"JWT_ACCESS_TOKEN_TTL" envDefault:"1h"`
	JWTRefreshTokenTTL time.Duration `env:"JWT_REFRESH_TOKEN_TTL" envDefault:"168h"` // 7 days
	JWTIssuer          string        `env:"JWT_ISSUER" envDefault:"tokamak"`
	AuthClockSkew      time.Duration `env:"AUTH_CLOCK_SKEW" envDefault:"60s"`
	OAuthRedirectURI   string        `env:"OAUTH_REDIRECT_URI" envDefault:"http://localhost:8080/auth/callback"`
	// OAuthRedirectURIsExtra lists ADDITIONAL callback URIs the token proxy
	// will redeem a code against, beyond OAuthRedirectURI. One deployment
	// serves several frontends from different origins (the customer app and
	// the admin console), each with its own callback, and the token
	// exchange's redirect_uri must byte-match the one the authorize request
	// used — so a single value cannot serve both.
	//
	// This is an allowlist, not a passthrough: /v1/auth/oidc/token accepts a
	// caller-supplied redirect_uri only when it exactly matches an entry
	// here (or OAuthRedirectURI), so a caller still cannot invent a redirect
	// target. Keycloak's own Valid Redirect URIs remain the outer boundary;
	// this list must be a subset of what is registered there.
	OAuthRedirectURIsExtra []string `env:"OAUTH_REDIRECT_URIS_EXTRA" envSeparator:","`
	AuthServiceURL         string   `env:"TOKAMAK_AUTH_URL" envDefault:"http://tokamak-auth:8092"`

	// Insights prompt summaries. Summaries run on the internal
	// model a platform administrator chose per organization in the console
	// (organizations.internal_model), through core's own catalog → provider
	// routing on the provider's stored credential; none of these fields is
	// required for that. MODEL alone is the deployment-wide default for
	// organizations without a chosen model, and BASE_URL + API_KEY + MODEL
	// together (the legacy shape) point those organizations at an external
	// OpenAI-compatible endpoint instead. An organization with no model
	// anywhere answers 503 summaries_unavailable and is not summarised.
	InsightsSummaryBaseURL          string        `env:"TOKAMAK_INSIGHTS_SUMMARY_BASE_URL"`
	InsightsSummaryAPIKey           string        `env:"TOKAMAK_INSIGHTS_SUMMARY_API_KEY"`
	InsightsSummaryModel            string        `env:"TOKAMAK_INSIGHTS_SUMMARY_MODEL"`
	InsightsSummaryTimeout          time.Duration `env:"TOKAMAK_INSIGHTS_SUMMARY_TIMEOUT" envDefault:"90s"`
	InsightsSummaryInterval         time.Duration `env:"TOKAMAK_INSIGHTS_SUMMARY_INTERVAL" envDefault:"2m"`
	InsightsSummaryCaptureRetention time.Duration `env:"TOKAMAK_INSIGHTS_SUMMARY_CAPTURE_RETENTION" envDefault:"72h"`

	// Notification email (budget threshold alerts today). With no host the
	// alerts are still recorded and their deliveries logged as skipped.
	// Credentials require TLS; STARTTLS is required unless
	// NOTIFICATION_SMTP_REQUIRE_TLS is false (a local mail catcher).
	NotificationSMTPHost       string `env:"TOKAMAK_NOTIFICATION_SMTP_HOST"`
	NotificationSMTPPort       int    `env:"TOKAMAK_NOTIFICATION_SMTP_PORT" envDefault:"587"`
	NotificationSMTPUsername   string `env:"TOKAMAK_NOTIFICATION_SMTP_USERNAME"`
	NotificationSMTPPassword   string `env:"TOKAMAK_NOTIFICATION_SMTP_PASSWORD"`
	NotificationSMTPFrom       string `env:"TOKAMAK_NOTIFICATION_SMTP_FROM"`
	NotificationSMTPRequireTLS bool   `env:"TOKAMAK_NOTIFICATION_SMTP_REQUIRE_TLS" envDefault:"true"`
	// NotificationAppURL is the customer app's public URL, for links in alerts.
	NotificationAppURL string `env:"TOKAMAK_NOTIFICATION_APP_URL"`
	// NotificationDispatchInterval is how often the outbox is drained.
	NotificationDispatchInterval time.Duration `env:"TOKAMAK_NOTIFICATION_DISPATCH_INTERVAL" envDefault:"30s"`
	// Insights ↔ usage reconciler: joins metered requests to
	// client sessions by request id, session id, launch id or time window,
	// and builds request-derived sessions where no telemetry arrived. Always
	// on; with no Insights organization a tick is one cheap query. The lookback
	// bounds re-evaluation of weak links; the gap is the silence that ends a
	// request-derived session.
	InsightsLinkInterval  time.Duration `env:"TOKAMAK_INSIGHTS_LINK_INTERVAL" envDefault:"2m"`
	InsightsLinkLookback  time.Duration `env:"TOKAMAK_INSIGHTS_LINK_LOOKBACK" envDefault:"48h"`
	InsightsAPISessionGap time.Duration `env:"TOKAMAK_INSIGHTS_API_SESSION_GAP" envDefault:"30m"`
	AuthServiceToken      string        `env:"TOKAMAK_AUTH_SERVICE_TOKEN" envDefault:"svc_tokamak_auth_service_token_dev"`

	// Billing (billing plan C0). Every field defaults to the inert
	// configuration: BillingMode DISABLED means the admission coordinator writes
	// no attempt row and contacts no peer, so an undeployed billing service
	// cannot affect the request path.
	//
	// There is deliberately NO envDefault for BillingURL or the service token.
	// A default URL would make a missing configuration look like a working one,
	// and the failure mode of that mistake is either free inference for an
	// enforced org or a 503 on every request.
	BillingURL               string `env:"TOKAMAK_BILLING_URL"`
	BillingServiceToken      string `env:"TOKAMAK_BILLING_SERVICE_TOKEN"`
	BillingServiceTokenScope string `env:"TOKAMAK_BILLING_SERVICE_TOKEN_SCOPE" envDefault:"billing:internal"`
	// BillingOpsToken is core's credential for billing's OPERATOR surface,
	// /internal/v1/ops/*, relayed under /v1/admin/billing/ops for the admin
	// console. It is a separate secret from BillingServiceToken on purpose:
	// billing keys one credential per caller so a leak names its path, and this
	// one grants refunds, activation changes and freeze overrides. Unset leaves
	// the admin routes mounted and answering 503 with the knob's name.
	BillingOpsToken string `env:"TOKAMAK_BILLING_OPS_TOKEN"`

	// BillingMode is the process-wide CEILING on what billing's per-org answer may
	// mean in this deployment (plan §4.8). Three values, validated in Load:
	//
	//	DISABLED   billing is not consulted at all; every subject resolves DISABLED,
	//	           no attempt row is written and no peer is contacted. The default,
	//	           and what keeps an existing deployment byte-identical to its
	//	           pre-billing behaviour.
	//	SHADOW     billing IS consulted per subject and the answer is capped at
	//	           SHADOW: an org billing reports as ENFORCED is observed, never
	//	           charged. This is the plan §9 soak gate as a configuration.
	//	AUTHORITY  billing's per-org answer is used verbatim, enforcing modes
	//	           included. This is the setting under which money moves.
	//
	// The per-org state names (ENFORCING / ENFORCED / PAUSED_CLOSED) remain
	// REFUSED here, and that has not changed: they are per-organization states
	// reached through the two-phase cutover, and a process-wide ENFORCED would
	// enrol every org at once — including ones with no wallet, which is exactly
	// what the staged-enrolment runbook exists to prevent. AUTHORITY is how a
	// deployment opts in to acting on those states without asserting them.
	BillingMode string `env:"TOKAMAK_BILLING_MODE" envDefault:"DISABLED"`

	// BillingUIDisabled tells the apps that this deployment ships no billing
	// service (Tokamak Lite), through GET /v1/auth-config's billing_enabled.
	// It is presentation only: the gateway mounts /v1/billing/* from
	// TOKAMAK_BILLING_URL alone, and usage is metered either way.
	BillingUIDisabled bool `env:"BILLING_UI_DISABLED" envDefault:"false"`

	// BillingActivationEpoch is frozen onto every attempt (ADR-0002 AT-2) so an
	// attempt admitted under a superseded epoch stays identifiable forever.

	BillingHTTPTimeout        time.Duration `env:"TOKAMAK_BILLING_HTTP_TIMEOUT" envDefault:"3s"`
	BillingActivationLeaseTTL time.Duration `env:"TOKAMAK_BILLING_ACTIVATION_LEASE_TTL" envDefault:"30s"`

	// BillingJobsEnabled is the default-off switch for the billing background
	// machinery: the admission reaper, the lifecycle-outbox dispatcher, AND the
	// org-lifecycle emission that feeds that outbox.
	//
	// It exists because "inert" and "not running" are not the same thing. With
	// BillingMode=DISABLED the coordinator writes no attempt rows, so the reaper
	// finds nothing — but it still issues four queries per tick, in every
	// deployment, forever, against tables that are empty by construction. That is
	// load and log noise with no possible finding.
	//
	// IT GOVERNS NEW PRODUCTION ONLY. Both loops honour it when there is nothing
	// outstanding, and override it when there is: they keep watching for durable
	// work and start if any appears, because disabling production must never mean
	// abandoning work already recorded.
	//
	// So the accurate statement is "no new facts are produced, and the loops poll
	// on a five-minute safety tick instead of their working interval" — NOT "the
	// loops never run" and NOT "nothing queries the database".
	//
	// Gating only the dispatcher would leave organization writes appending
	// lifecycle facts that nothing delivers: an unbounded backlog in every
	// deployment with no billing service, and a first drain that replays the whole
	// history of org changes on activation day. So emission is gated too.
	//
	// KNOWN GAP, AND A C1 ACTIVATION PREREQUISITE: organizations created, deleted
	// or changed while emission is off leave no durable fact behind, so turning
	// the flag back on resumes FUTURE events and cannot reconstruct the missed
	// ones. Before C1 can trust billing-side lifecycle state, activation must
	// perform a current-state snapshot/backfill or fail closed. Re-enabling
	// emit+drain is not by itself sufficient.
	//
	// It is a SEPARATE knob from BillingMode rather than derived from it, and that
	// is the point: the wiring has to be rehearsable before activation day.
	// Setting this true with BillingMode=DISABLED runs the reaper against an empty
	// attempts table and exercises the emit→drain round trip for real — the smoke
	// test that proves the jobs are constructed, scheduled and hitting the right
	// schema. It needs a reachable billing peer to be a clean rehearsal; without
	// one the dispatcher will retry and log, which is a configuration error worth
	// seeing in staging rather than on cutover.
	//
	// Any non-DISABLED mode forces it on: once attempt rows exist, an unswept
	// DISPATCHING row from a CREDIT_AUTHORIZED admission is a stranded credit
	// hold, so this must not be able to express "billing on, reaper off".
	BillingJobsEnabled bool `env:"TOKAMAK_BILLING_JOBS_ENABLED" envDefault:"false"`

	BillingReaperInterval         time.Duration `env:"TOKAMAK_BILLING_REAPER_INTERVAL" envDefault:"30s"`
	BillingOutboxDispatchInterval time.Duration `env:"TOKAMAK_BILLING_OUTBOX_DISPATCH_INTERVAL" envDefault:"5s"`

	// BillingMaxRequestDuration and BillingClockSkewAllowance derive stale_after
	// (ADR-0002 AT-9), which MUST NOT be shorter than the enforced maximum
	// request duration plus a skew allowance: a short sweep timer turns slow
	// generations into UNCERTAIN rows and floods the operator queue.
	BillingMaxRequestDuration time.Duration `env:"TOKAMAK_BILLING_MAX_REQUEST_DURATION" envDefault:"1h"`
	BillingClockSkewAllowance time.Duration `env:"TOKAMAK_BILLING_CLOCK_SKEW" envDefault:"1m"`

	// BillingEvidenceWindow bounds the AT-34 single-resolution window.
	BillingEvidenceWindow time.Duration `env:"TOKAMAK_BILLING_EVIDENCE_WINDOW" envDefault:"24h"`
	// OrgProvisioningEnabled gates the personal-org provisioning driver — the
	// core-side loop that creates a personal org for a zero-org user's first
	// API key and drives auth's provisioning intent to ACTIVE
	// (docs/architecture/billing-subject-contract.md §2).
	//
	// Default FALSE, matching the same-named flag on the auth side. It stays
	// false until BOTH halves are deployed: the driver calls auth's
	// /api/auth/internal/org-provisioning-intents endpoints, which do not
	// exist until the A2b work merges.
	OrgProvisioningEnabled bool `env:"ORG_PROVISIONING_ENABLED" envDefault:"false"`
	// OrgProvisioningInterval is the driver's poll period. The intents gate a
	// credential a user is waiting on, inside PP-5's 15-minute deadline.
	OrgProvisioningInterval time.Duration `env:"ORG_PROVISIONING_INTERVAL" envDefault:"15s"`
	// OrgProvisioningBatchSize caps how many intents one cycle examines per
	// state.
	OrgProvisioningBatchSize int `env:"ORG_PROVISIONING_BATCH_SIZE" envDefault:"25"`

	// OrgDomainDNSServer sends organization-domain verification lookups to
	// one DNS server (host:port) instead of the system resolver — for
	// split-horizon networks and local stacks that serve test zones. Empty
	// uses the system resolver.
	OrgDomainDNSServer string `env:"ORG_DOMAIN_DNS_SERVER" envDefault:""`
	// OrgDomainRecheckInterval is how often a DNS-verified organization
	// domain is looked up again. 0 turns the re-check job off.
	OrgDomainRecheckInterval time.Duration `env:"ORG_DOMAIN_RECHECK_INTERVAL" envDefault:"24h"`
	// OrgDomainRecheckGrace is how long a verified domain's TXT record may stay
	// missing before the domain returns to pending and stops auto-join.
	OrgDomainRecheckGrace time.Duration `env:"ORG_DOMAIN_RECHECK_GRACE" envDefault:"72h"`
	// OrgDomainRecheckBatchSize caps the domains one re-check pass looks up.
	OrgDomainRecheckBatchSize int `env:"ORG_DOMAIN_RECHECK_BATCH_SIZE" envDefault:"50"`

	// ── Billing C2: settlement, delivery and reconciliation ─────────────────

	// BillingSettlePersistTimeout bounds the SYNCHRONOUS settlement tail.
	//
	// AT-16 removes the fire-and-forget usage write, so settlement is now on the
	// response path for a non-streaming call — which ADR-0002's Consequences names
	// as the cost of AT-16. This is what keeps that cost stated rather than
	// open-ended, and the default matches the timeout the Responses producer
	// already applied to its own synchronous recording, so making the other four
	// synchronous does not make any of them unbounded.
	BillingSettlePersistTimeout time.Duration `env:"TOKAMAK_BILLING_SETTLE_PERSIST_TIMEOUT" envDefault:"30s"`

	// BillingChargeDispatchInterval bounds how long a committed resolution can be
	// unknown to billing — which is a bound on how long a customer's hold stands
	// after their request finished. It is the shortest of the three settlement
	// loops for that reason.
	BillingChargeDispatchInterval time.Duration `env:"TOKAMAK_BILLING_CHARGE_DISPATCH_INTERVAL" envDefault:"5s"`
	BillingChargeDispatchBatch    int           `env:"TOKAMAK_BILLING_CHARGE_DISPATCH_BATCH" envDefault:"50"`

	// BillingChargeClaimLease is how long a dispatch claim is exclusive. It MUST
	// comfortably exceed BillingHTTPTimeout, or a worker's claim expires while its
	// resolve call is still in flight and a second worker sends the same envelope
	// — harmless for correctness (billing is idempotent on charge_event_id) and
	// pure waste.
	BillingChargeClaimLease time.Duration `env:"TOKAMAK_BILLING_CHARGE_CLAIM_LEASE" envDefault:"2m"`

	// BillingChargeBackoffBase and BillingChargeBackoffMax are the delivery
	// retry schedule, doubled from the base to the cap. Deterministic, because it
	// is stored on the row: a random delay would write a next_attempt_at another
	// worker cannot reason about.
	BillingChargeBackoffBase time.Duration `env:"TOKAMAK_BILLING_CHARGE_BACKOFF_BASE" envDefault:"5s"`
	BillingChargeBackoffMax  time.Duration `env:"TOKAMAK_BILLING_CHARGE_BACKOFF_MAX" envDefault:"10m"`

	// BillingChargeMaxAttempts bounds the retry schedule before an envelope is
	// dead-lettered. Zero would disable the DLQ, which is NOT the safe default: a
	// resolution that can never be delivered would then retry forever behind a lag
	// metric, which is the "alert nobody looks at" failure in slow motion.
	BillingChargeMaxAttempts int `env:"TOKAMAK_BILLING_CHARGE_MAX_ATTEMPTS" envDefault:"12"`

	// BillingFinalizerInterval bounds how long an abandoned attempt holds a
	// customer's credit past the reaper's strand, and how soon after the AT-34
	// window closes the AT-36 audited release happens.
	BillingFinalizerInterval time.Duration `env:"TOKAMAK_BILLING_FINALIZER_INTERVAL" envDefault:"30s"`
	BillingFinalizerBatch    int           `env:"TOKAMAK_BILLING_FINALIZER_BATCH" envDefault:"50"`

	// BillingFinalizerLease is how long a fence claim is exclusive. It MUST exceed
	// the provider query's own timeout, or the claim expires mid-query, a second
	// finalizer raises the token, and the first one's settle matches zero rows —
	// its whole pass wasted.
	BillingFinalizerLease time.Duration `env:"TOKAMAK_BILLING_FINALIZER_LEASE" envDefault:"2m"`

	// BillingReconcileEnabled gates the row-level reconciliation of plan §4.4.
	//
	// It is the only one of the three settlement loops behind a flag, because it is
	// the only one that writes nothing but its own cursor: a deployment can leave
	// it off without changing any money behaviour, and turning it on is the
	// cheapest way to find out whether the other two are correct. The other two are
	// not optional in the same sense — without the dispatcher settlements never
	// reach billing, and without the finalizer abandoned holds never release.
	BillingReconcileEnabled  bool          `env:"TOKAMAK_BILLING_RECONCILE_ENABLED" envDefault:"false"`
	BillingReconcileInterval time.Duration `env:"TOKAMAK_BILLING_RECONCILE_INTERVAL" envDefault:"1m"`
	BillingReconcileBatch    int           `env:"TOKAMAK_BILLING_RECONCILE_BATCH" envDefault:"500"`

	// ── Billing C1: ceilings, caps and unit bounds ──────────────────────────

	// BillingCeilingInputSafetyBasisPoints inflates the prompt-token estimate
	// before it is priced into the ceiling. 2500 = +25%.
	//
	// It exists because the prompt figure is a heuristic and the two error
	// directions cost different things: an under-estimate makes rated_actual
	// exceed authorized_amount, which AZ-29 answers by tripping the circuit
	// breaker and failing every subsequent ENFORCED admission on the route until a
	// human reviews it. The margin turns a near-certain breaker trip into a rare
	// one, at the price of reserving credit the request cannot consume. It is
	// always bounded by the model's declared context length, so it can never
	// inflate past what the provider could physically accept.
	BillingCeilingInputSafetyBasisPoints int64 `env:"TOKAMAK_BILLING_CEILING_INPUT_SAFETY_BPS" envDefault:"2500"`

	// BillingCeilingOpaqueInputEnvelopeTokens budgets provider-added framing.
	// Zero uses the domain default; negative values are rejected at startup.
	BillingCeilingOpaqueInputEnvelopeTokens int64 `env:"TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS" envDefault:"1024"`

	// BillingMaxInFlightPerSubject caps how many un-settled credit
	// authorizations one billing subject may hold at once. 0 disables the cap.
	//
	// Plan §4.3 requires aggregate loss to be capped per route and per org. This
	// is the count half: a subject with a thousand simultaneous holds has a
	// thousand ceilings of the platform's risk outstanding, and any systematic
	// mispricing is multiplied by that number before the breaker notices.
	BillingMaxInFlightPerSubject int `env:"TOKAMAK_BILLING_MAX_IN_FLIGHT_PER_SUBJECT" envDefault:"64"`

	// BillingMaxExposurePerSubject caps the SUM of authorized_amount over one
	// subject's un-settled attempts, as a decimal USD string. Empty or "0"
	// disables the cap.
	//
	// The amount half of the same bound: many cheap requests and one enormous one
	// are both ways to hold more of the platform's exposure than an operator
	// intended, and only two numbers can express both.
	//
	// It is a STRING rather than a float because it is money: a float64 env value
	// would introduce a rounding error into a figure compared against
	// numeric(24,12) sums.
	BillingMaxExposurePerSubject string `env:"TOKAMAK_BILLING_MAX_EXPOSURE_PER_SUBJECT" envDefault:"250"`

	// BillingMaxImagesPerRequest bounds the `n` an image request may ask for.
	//
	// An unbounded count is an unbounded cost, which AZ-27 refuses rather than
	// authorizes. The Images API is forwarded byte-for-byte, so a count over the
	// cap cannot be clamped: it makes the request unboundable, which a charged
	// organization sees as 422 (handlers/image).
	BillingMaxImagesPerRequest int64 `env:"TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST" envDefault:"10"`

	// Realtime (handlers/realtime): the OpenAI Realtime surface over WebSocket
	// and WebRTC. RealtimeEnabled is the feature switch; with it off the
	// routes answer 404. A session (WebSocket or WebRTC call) is closed after
	// RealtimeMaxSessionSeconds, and a WebSocket session with no frame in
	// either direction for RealtimeIdleTimeoutSeconds. Every turn is capped at
	// RealtimeMaxOutputTokens output tokens, which is the bound its credit
	// hold is priced at. RealtimeMaxSessionsPerOrg caps one organization's
	// (or, without one, one user's) open WebRTC calls across replicas and
	// its WebSocket sessions on each replica; 0 is no cap.
	RealtimeEnabled            bool `env:"TOKAMAK_CORE_REALTIME_ENABLED" envDefault:"true"`
	RealtimeMaxSessionSeconds  int  `env:"TOKAMAK_CORE_REALTIME_MAX_SESSION_SECONDS" envDefault:"900"`
	RealtimeIdleTimeoutSeconds int  `env:"TOKAMAK_CORE_REALTIME_IDLE_TIMEOUT_SECONDS" envDefault:"300"`
	RealtimeMaxOutputTokens    int  `env:"TOKAMAK_CORE_REALTIME_OUTPUT_CAP" envDefault:"4096"`
	RealtimeMaxSessionsPerOrg  int  `env:"TOKAMAK_CORE_REALTIME_MAX_SESSIONS_PER_ORG" envDefault:"20"`
	// RealtimeTranscriptionModel is the catalog model a transcription-only
	// session (?intent=transcription) is probed on and whose provider it
	// dials before its client names one; empty tries the built-in list.
	RealtimeTranscriptionModel string `env:"TOKAMAK_CORE_REALTIME_TRANSCRIPTION_MODEL" envDefault:""`

	// Speech (POST /v1/audio/speech, handlers/realtime/speech.go): text read
	// aloud by a Realtime model. SpeechModel serves a request that names an
	// OpenAI TTS model (tts-1, gpt-4o-mini-tts) or none; SpeechFallbackModel,
	// when set, gets a sentence the default model would not read back
	// verbatim. SpeechRetries bounds the attempts per sentence after the
	// first; SpeechMaxInputChars the input length (OpenAI's limit is 4096).
	// All are read per request (config.Runtime), so they apply without a
	// restart.
	SpeechEnabled       bool   `env:"TOKAMAK_CORE_SPEECH_ENABLED" envDefault:"true"`
	SpeechModel         string `env:"TOKAMAK_CORE_SPEECH_MODEL" envDefault:"openai/gpt-realtime-2.1-mini"`
	SpeechFallbackModel string `env:"TOKAMAK_CORE_SPEECH_FALLBACK_MODEL" envDefault:""`
	SpeechVoice         string `env:"TOKAMAK_CORE_SPEECH_VOICE" envDefault:"marin"`
	SpeechFormat        string `env:"TOKAMAK_CORE_SPEECH_FORMAT" envDefault:"wav"`
	SpeechRetries       int    `env:"TOKAMAK_CORE_SPEECH_RETRIES" envDefault:"2"`
	SpeechMaxInputChars int    `env:"TOKAMAK_CORE_SPEECH_MAX_INPUT_CHARS" envDefault:"4096"`

	// BillingMaxWebSearchesPerRequest bounds the per_web_search unit when a
	// request enables server-side web search without declaring its own max_uses.
	//
	// A model with no per_web_search price line is unaffected by this value; it is
	// consulted only when the catalog actually charges for the unit, and it is an
	// UPPER BOUND rather than an expectation.
	//
	// It is ALSO the hard limit the search-execution loop enforces. Pricing a bound
	// the tool loop could exceed would not be a bound at all: the ceiling would be
	// computed for five searches and the model could run twenty.
	BillingMaxWebSearchesPerRequest int64 `env:"TOKAMAK_BILLING_MAX_WEB_SEARCHES_PER_REQUEST" envDefault:"5"`

	// BillingMaxChoicesPerRequest caps the OpenAI `n`.
	//
	// `n` MULTIPLIES the billable output: one request, n independently generated
	// completions, each up to max_tokens, all billed. An unbounded count is an
	// unbounded cost, which AZ-27 refuses rather than authorizes — so the gate
	// clamps to this value rather than rejecting, because the fix is one integer and
	// serving the capped number is a result the caller can act on.
	//
	// 0 disables the cap, which is safe only because the ceiling prices whatever
	// count it is given: the bound remains a bound, it is just a larger one.
	BillingMaxChoicesPerRequest int64 `env:"TOKAMAK_BILLING_MAX_CHOICES_PER_REQUEST" envDefault:"8"`

	// Keycloak OIDC Auth (external identity provider)
	KeycloakEnabled bool   `env:"KEYCLOAK_ENABLED" envDefault:"false"`
	KeycloakBaseURL string `env:"TOKAMAK_OIDC_BASE_URL"`
	// KeycloakPublicURL is the address BROWSERS use to reach the identity
	// provider, when it differs from the one this service uses (a private
	// in-cluster name, or a container hostname in local compose). It is what
	// /v1/auth-config advertises as auth_url; every server-side call keeps
	// using KeycloakBaseURL. Empty means "the same as the base URL".
	KeycloakPublicURL string `env:"TOKAMAK_OIDC_PUBLIC_URL"`
	KeycloakRealm     string `env:"TOKAMAK_OIDC_REALM"`
	KeycloakClientID  string `env:"TOKAMAK_OIDC_CLIENT_ID"`
	KeycloakJWKSURL   string `env:"KEYCLOAK_JWKS_URL"` // Auto-derived from base URL + realm if not set
	KeycloakIssuer    string `env:"KEYCLOAK_ISSUER"`   // Auto-derived from base URL + realm if not set

	// System Admin (comma-separated emails that get admin role)

	// API Keys
	APIKeyDefaultTTL time.Duration `env:"API_KEY_DEFAULT_TTL" envDefault:"2160h"` // 90 days
	APIKeyMaxTTL     time.Duration `env:"API_KEY_MAX_TTL" envDefault:"2160h"`
	APIKeyMaxPerUser int           `env:"API_KEY_MAX_PER_USER" envDefault:"100"`
	APIKeyPrefix     string        `env:"API_KEY_PREFIX" envDefault:"sk_live"`

	// Model Provider
	ModelProviderSecretPrevious string `env:"MODEL_PROVIDER_SECRET_PREVIOUS"`
	// ModelProviderSecret (default DefaultModelProviderSecret) also keys the
	// routing-only session hashes (domain/sessionrouting derives its own key from it), so no second
	// secret has to be shared across replicas.
	ModelProviderSecret string `env:"MODEL_PROVIDER_SECRET" envDefault:"dev-only-model-provider-secret"`

	// ── Bring your own key (domain/orgcredential) ────────────────────────────
	// Organization provider keys are encrypted with the Claude Pool cipher key
	// above (TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY, AAD bound to the org and
	// row); without it keys cannot be stored and BYOK answers 503 on writes.
	// BYOKAllowEndpointOverride lets BYOKEndpointOverrides
	// ("anthropic=http://byokstub:9877/v1,openai=…") replace the templates'
	// official HTTPS endpoints — for local and CI runs against a stub only. A
	// production deployment leaves it off, so a customer key only ever goes to
	// the provider's own API.
	BYOKAllowEndpointOverride bool   `env:"TOKAMAK_BYOK_ALLOW_ENDPOINT_OVERRIDE" envDefault:"false"`
	BYOKEndpointOverrides     string `env:"TOKAMAK_BYOK_ENDPOINT_OVERRIDES"`

	// ── Claude Pool (domain/claudepool) ──────────────────────────────────────
	// ClaudePoolEnabled is the platform switch. Off (the default) means the pool
	// does not exist: the selector is never consulted, the admin API answers 404.
	ClaudePoolEnabled bool `env:"TOKAMAK_CLAUDE_POOL_ENABLED" envDefault:"false"`
	// ClaudePoolTokenEncryptionKey encrypts pooled secrets at rest (AES-256-GCM,
	// HKDF-derived per key id). Required when the pool is enabled; core refuses
	// to boot otherwise, the same posture as TOKAMAK_BILLING_URL.
	ClaudePoolTokenEncryptionKey           string `env:"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY"`
	ClaudePoolTokenEncryptionKeyID         string `env:"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID" envDefault:"v1"`
	ClaudePoolTokenEncryptionKeyPrevious   string `env:"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_PREVIOUS"`
	ClaudePoolTokenEncryptionKeyIDPrevious string `env:"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID_PREVIOUS"`
	// ClaudePoolUtilizationCeiling skips a credential whose last observed
	// five-hour utilization (Anthropic's own header) is at or above this fraction.
	ClaudePoolUtilizationCeiling float64 `env:"TOKAMAK_CLAUDE_POOL_UTILIZATION_CEILING" envDefault:"0.9"`
	// ClaudePoolAffinityTTL keeps one (user, model) pair on one credential so the
	// account's prompt cache keeps hitting.
	ClaudePoolAffinityTTL time.Duration `env:"TOKAMAK_CLAUDE_POOL_AFFINITY_TTL" envDefault:"60s"`
	// ClaudePoolValidationBaseURL is where a newly registered token is proven
	// live with one count_tokens call.
	ClaudePoolValidationBaseURL string `env:"TOKAMAK_CLAUDE_POOL_VALIDATION_BASE_URL" envDefault:"https://api.anthropic.com/v1"`
	// ClaudePoolAllowedHosts are the only hosts a pooled secret may be sent to
	// (HTTPS only). A provider of kind anthropic pointed anywhere else gets the
	// provider key, never a pooled token.
	ClaudePoolAllowedHosts []string `env:"TOKAMAK_CLAUDE_POOL_ALLOWED_HOSTS" envDefault:"api.anthropic.com" envSeparator:","`
	// ClaudePoolMaxRetries caps per-request fall-through after a credential
	// rejection.
	ClaudePoolMaxRetries int    `env:"TOKAMAK_CLAUDE_POOL_MAX_RETRIES" envDefault:"2"`
	RemoteLLMEnabled     bool   `env:"REMOTE_LLM_ENABLED" envDefault:"false"`
	RemoteLLMProviderURL string `env:"REMOTE_LLM_PROVIDER_URL"`
	RemoteAPIKey         string `env:"REMOTE_API_KEY"`

	// Cached bootstrap entry built from env vars (not parsed from env directly)
	providerEntry *ProviderBootstrapEntry

	// Model Sync
	ModelSyncIntervalMinutes int  `env:"MODEL_SYNC_INTERVAL_MINUTES" envDefault:"60"`
	ModelSyncEnabled         bool `env:"MODEL_SYNC_ENABLED" envDefault:"true"`
	// CatalogSyncMode is what a provider sync writes. "legacy" (the
	// default) creates models and offerings as before; "inbox" only records
	// what the provider listed in the Discovery inbox, links rows to existing
	// offerings, adds synced costs, and pauses or resumes offerings the
	// provider stops or resumes listing. Read once at startup.
	CatalogSyncMode string `env:"CATALOG_SYNC_MODE" envDefault:"legacy"`
	// PriceSource is where inference reads a price from. "legacy"
	// (the default) reads provider_models.pricing as before; "shadow" also
	// resolves the offering price versions and counts every difference
	// without using them; "offerings" routes by the admins' offering order,
	// holds the highest sell price over the offerings the router may pick,
	// charges the serving offering's sell price and records its cost
	// version, and boot refuses it while a routable offering lacks a sell or
	// cost version or CATALOG_SYNC_MODE is not inbox. Read once at startup.
	PriceSource string `env:"PRICE_SOURCE" envDefault:"legacy"`

	// Logging
	ServiceName string `env:"SERVICE_NAME" envDefault:"llm-api"`
	Environment string `env:"ENVIRONMENT" envDefault:"development"`
	LogLevel    string `env:"LOG_LEVEL" envDefault:"info"`
	LogFormat   string `env:"LOG_FORMAT" envDefault:"console"`

	// CORS
	CORSExtraOrigins string `env:"CORS_EXTRA_ORIGINS"` // Comma-separated additional allowed origins

	// Features
	AutoMigrate bool `env:"AUTO_MIGRATE" envDefault:"true"`

	// Media Storage (formerly media-api service)
	MediaStorageBackend    string `env:"MEDIA_STORAGE_BACKEND" envDefault:"s3"` // "s3" or "local"
	MediaS3Endpoint        string `env:"MEDIA_S3_ENDPOINT" envDefault:"https://s3.example.com"`
	MediaS3PublicEndpoint  string `env:"MEDIA_S3_PUBLIC_ENDPOINT"`
	MediaS3URLEnabled      bool   `env:"MEDIA_S3_URL_ENABLED" envDefault:"false"`
	MediaS3Region          string `env:"MEDIA_S3_REGION" envDefault:"us-west-2"`
	MediaS3Bucket          string `env:"MEDIA_S3_BUCKET"`
	MediaS3AccessKeyID     string `env:"MEDIA_S3_ACCESS_KEY_ID"`
	MediaS3SecretAccessKey string `env:"MEDIA_S3_SECRET_ACCESS_KEY"`
	MediaS3UsePathStyle    bool   `env:"MEDIA_S3_USE_PATH_STYLE" envDefault:"true"`
	MediaLocalStoragePath  string `env:"MEDIA_LOCAL_STORAGE_PATH"`
	MediaLocalStorageURL   string `env:"MEDIA_LOCAL_STORAGE_BASE_URL"`
	MediaMaxBytes          int64  `env:"MEDIA_MAX_BYTES" envDefault:"52428800"`
	MediaProxyDownload     bool   `env:"MEDIA_PROXY_DOWNLOAD" envDefault:"true"`
	MediaRetentionDays     int    `env:"MEDIA_RETENTION_DAYS" envDefault:"30"`
	// ResponseRouteRetentionDays bounds response_routes (which provider minted a
	// Responses-API id). Providers keep stored responses ~30 days, so older
	// routes are dead weight.
	ResponseRouteRetentionDays int           `env:"RESPONSE_ROUTE_RETENTION_DAYS" envDefault:"30"`
	MediaRemoteFetchTimeout    time.Duration `env:"MEDIA_REMOTE_FETCH_TIMEOUT" envDefault:"15s"`
	MediaPublicURL             string        `env:"MEDIA_PUBLIC_URL" envDefault:"http://localhost:8080"` // Public URL for media access

	// StreamTimeout is the ceiling on one upstream exchange, streaming or not:
	// headers, body and the drain after a client hangs up. It is a backstop for
	// a runaway response, not the limit a working stream should meet. At 600s it
	// truncated agent turns that were still producing tokens, so it now sits an
	// hour out and StreamIdleTimeout catches an upstream that has stopped.
	StreamTimeout time.Duration `env:"STREAM_TIMEOUT" envDefault:"3600s"`
	// StreamIdleTimeout ends an upstream exchange once this long passes with
	// nothing from the upstream: no response headers, then no body byte. A
	// non-streaming answer sends no header until it is done, so it is bounded
	// by this too. 0 turns the check off. It is read per forward.
	StreamIdleTimeout time.Duration `env:"STREAM_IDLE_TIMEOUT" envDefault:"300s"`
	// StreamKeepAliveInterval is how long an SSE response to the client may sit
	// silent before core writes a `: keep-alive` comment, so edge proxies that
	// time out an idle connection (NGINX's 60s, Cloudflare's 100s) keep it open
	// while a model reasons. 0 turns keep-alives off. It is read per forward.
	StreamKeepAliveInterval time.Duration `env:"STREAM_KEEPALIVE_INTERVAL" envDefault:"15s"`
	// StreamEarlyCommitAfter is how long a streaming request on chat,
	// messages or responses waits for the upstream's response headers before
	// core starts the stream itself (a 200 plus keep-alives), so an upstream
	// that sends nothing until its first token is not cut by the edge. An
	// upstream that answers first is relayed unchanged. 0 turns it off, and so
	// does STREAM_KEEPALIVE_INTERVAL=0: a started stream relies on keep-alives
	// to stay open. It is read per forward.
	StreamEarlyCommitAfter time.Duration `env:"STREAM_EARLY_COMMIT_AFTER" envDefault:"30s"`

	// Deprecated / migration compatibility placeholder:
	// IMAGE_GENERATION_TIMEOUT is retired (the Images API is a passthrough dialect);
	// retained as a no-op to tolerate legacy deployment environments.
	ImageGenerationTimeout time.Duration `env:"IMAGE_GENERATION_TIMEOUT" envDefault:"120s"`

	OAuthFrontendURL string `env:"OAUTH_FRONTEND_URL" envDefault:"http://localhost:3001"`

	// Internal Access Control
	// Comma-separated list of email domains allowed to access internal features (e.g., usage dashboard)
	InternalEmailDomains string `env:"INTERNAL_EMAIL" envDefault:""`

	// Public Sharing

	// Shared Redis client. Used as the default backend for any cache
	// whose own *_REDIS_URL is unset. Mirrors the platform/api-gateway
	// REDIS_* env contract: REDIS_URL is a comma-separated host:port
	// list (NOT a redis:// URL — legacy per-cache *_REDIS_URL still
	// parses with redis.ParseURL). REDIS_MODE picks the topology.
	RedisURL                string `env:"REDIS_URL"`
	RedisMode               string `env:"REDIS_MODE" envDefault:"single"` // single | sentinel | cluster
	RedisPassword           string `env:"REDIS_PASSWORD"`
	RedisDB                 int    `env:"REDIS_DB" envDefault:"0"`
	RedisSentinelMasterName string `env:"REDIS_SENTINEL_MASTER_NAME"`
	RedisSentinelPassword   string `env:"REDIS_SENTINEL_PASSWORD"`
	RedisPoolSize           int    `env:"REDIS_POOL_SIZE" envDefault:"10"`
	RedisMinIdleConns       int    `env:"REDIS_MIN_IDLE_CONNS" envDefault:"2"`

	// Request/Response Archival (S3)
	ArchiveEnabled           bool          `env:"ARCHIVE_ENABLED" envDefault:"false"`
	ArchiveS3Bucket          string        `env:"ARCHIVE_S3_BUCKET"`
	ArchiveS3Region          string        `env:"ARCHIVE_S3_REGION" envDefault:"us-west-2"`
	ArchiveS3Endpoint        string        `env:"ARCHIVE_S3_ENDPOINT"`
	ArchiveS3AccessKeyID     string        `env:"ARCHIVE_S3_ACCESS_KEY_ID"`
	ArchiveS3SecretAccessKey string        `env:"ARCHIVE_S3_SECRET_ACCESS_KEY"`
	ArchiveS3UsePathStyle    bool          `env:"ARCHIVE_S3_USE_PATH_STYLE" envDefault:"false"`
	ArchiveS3KeyPrefix       string        `env:"ARCHIVE_S3_KEY_PREFIX" envDefault:"archives"`
	ArchiveCompression       bool          `env:"ARCHIVE_COMPRESSION" envDefault:"true"`
	ArchiveBufferSize        int           `env:"ARCHIVE_BUFFER_SIZE" envDefault:"100"`
	ArchiveWorkers           int           `env:"ARCHIVE_WORKERS" envDefault:"4"`
	ArchivePresignTTL        time.Duration `env:"ARCHIVE_PRESIGN_TTL" envDefault:"1h"`

	// Data capture (docs/reference/data-capture.md). The pipeline only does
	// work for organizations whose data_capture feature is on; CAPTURE_ENABLED
	// is the deployment kill switch. The platform bucket reuses ARCHIVE_S3_*
	// under its own key prefix. CAPTURE_DB_DSN points the outbox at a separate
	// Postgres (same migrations) when capture volume should not share the core
	// instance; empty means a dedicated small pool on the core DSN.
	CaptureEnabled           bool          `env:"CAPTURE_ENABLED" envDefault:"true"`
	CaptureS3KeyPrefix       string        `env:"CAPTURE_S3_KEY_PREFIX" envDefault:"captures"`
	CaptureDBDSN             string        `env:"CAPTURE_DB_DSN"`
	CaptureDBMaxOpen         int           `env:"CAPTURE_DB_MAX_OPEN" envDefault:"4"`
	CaptureQueueSize         int           `env:"CAPTURE_QUEUE_SIZE" envDefault:"2048"`
	CaptureBatchRows         int           `env:"CAPTURE_BATCH_ROWS" envDefault:"50"`
	CaptureFlushInterval     time.Duration `env:"CAPTURE_FLUSH_INTERVAL" envDefault:"250ms"`
	CaptureMaxResponseBytes  int           `env:"CAPTURE_MAX_RESPONSE_BYTES" envDefault:"8388608"`
	CaptureMemoryBudgetBytes int64         `env:"CAPTURE_MEMORY_BUDGET_BYTES" envDefault:"268435456"`
	CaptureOutboxMaxBytes    int64         `env:"CAPTURE_OUTBOX_MAX_BYTES" envDefault:"21474836480"`
	CaptureUploadWorkers     int           `env:"CAPTURE_UPLOAD_WORKERS" envDefault:"4"`
	CaptureUploadInterval    time.Duration `env:"CAPTURE_UPLOAD_INTERVAL" envDefault:"2s"`
	CaptureMaxAttempts       int           `env:"CAPTURE_MAX_ATTEMPTS" envDefault:"50"`
	CapturePolicyTTL         time.Duration `env:"CAPTURE_POLICY_TTL" envDefault:"30s"`
	CaptureRetentionInterval time.Duration `env:"CAPTURE_RETENTION_INTERVAL" envDefault:"10m"`
	CapturePlatformQuota     int64         `env:"CAPTURE_PLATFORM_QUOTA_BYTES" envDefault:"53687091200"`
	CapturePresignTTL        time.Duration `env:"CAPTURE_PRESIGN_TTL" envDefault:"15m"`
	// CAPTURE_LOCAL_STORAGE_PATH is a directory for capture bodies and blocks
	// on a single-host (Lite) deployment with no object storage. It is the
	// platform store only when no ARCHIVE_S3_* platform bucket is configured
	// (the bucket wins when both are set); keys keep the CAPTURE_S3_KEY_PREFIX
	// layout. Several core replicas must not use it: each sees only its own
	// disk. Local files have no presigned URLs: core serves raw-record and
	// export downloads through its own authenticated routes instead.
	CaptureLocalStoragePath string `env:"CAPTURE_LOCAL_STORAGE_PATH"`
	// TOKAMAK_GUARDRAILS_CLOAK_SECRET derives every organization's guardrail
	// cloak key (domain/guardrail): stand-ins are HMAC(secret, org, version).
	// Empty disables cloak — rules that ask for it mask instead. Changing it
	// changes every stand-in (one prompt-cache miss per conversation).
	GuardrailsCloakSecret string `env:"TOKAMAK_GUARDRAILS_CLOAK_SECRET"`
	// CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS admits http and loopback /
	// private organization bucket endpoints (a local MinIO such as
	// http://capture-minio:9000); link-local (cloud metadata) addresses stay
	// refused at save and at dial. Local development only: off, an
	// organization endpoint must be https on a public host.
	CaptureDestinationAllowPrivateEndpoints bool `env:"CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS" envDefault:"false"`

	// Usage batch writer (analytics A4): usage events queue in a bounded
	// buffer and flush as one multi-row insert per batch-size/interval,
	// replacing per-request inserts + per-row rollup triggers.
	UsageWriterBuffer  int `env:"USAGE_WRITER_BUFFER" envDefault:"2048"`
	UsageWriterBatch   int `env:"USAGE_WRITER_BATCH" envDefault:"200"`
	UsageWriterFlushMS int `env:"USAGE_WRITER_FLUSH_MS" envDefault:"500"`
	// USAGE_JOURNAL_MODE selects where durable usage intake lives: "db" (the
	// shared usage_journal_entries table every replica drains, migration
	// the schema; the file journal under USAGE_JOURNAL_DIR is only its outage
	// fallback) or "file" (the per-replica file journal alone, which needs
	// persistent storage per replica). Anything else fails boot.
	UsageJournalMode string `env:"USAGE_JOURNAL_MODE" envDefault:"db"`

	// Usage retention (analytics A8): token_usage partitions whose whole
	// month is older than this many days are dropped by the partition
	// maintenance job. 0 (the default) keeps history forever — the job then
	// only pre-creates upcoming partitions.
	UsageRetentionDays int `env:"USAGE_RETENTION_DAYS" envDefault:"0"`

	// OTLP Telemetry Debugging

	PreviewAuthMode string `env:"PREVIEW_AUTH_MODE" envDefault:"oauth"`

	// LoginMethods lists the identity-provider buttons /v1/auth-config
	// advertises, in order: "google" and "microsoft", whose Keycloak identity
	// provider alias matches the name. "none" alone means no provider
	// buttons. The default keeps the historical Google-only page.
	//
	// It decides only what the page DRAWS: the providers themselves are
	// enabled in the Keycloak realm. The Tokamak-served methods (email and
	// password, emailed code) and self sign-up are not listed here; the auth
	// service owns them and the sign-in pages read them from it.
	//
	// Hot: /v1/auth-config reads the runtime snapshot per request.
	LoginMethods []string `env:"LOGIN_METHODS" envSeparator:"," envDefault:"google"`

	// Admin Impersonation
	AdminImpersonationEnabled bool `env:"ADMIN_IMPERSONATION_ENABLED" envDefault:"false"`

	// Internal
	EnvReloadedAt time.Time
}

// Load parses environment variables into Config and performs minimal validation.

var (
	sharedOnce sync.Once
	sharedCfg  *Config
	sharedErr  error
)

// Shared returns the process-wide Config instance, loading it on the first
// call. Boot code and DI providers must use this instead of Load so the whole
// process reads ONE instance: admin overrides (adminconfig.ApplyOverrides) and
// hot-reloads mutate the shared instance, and they are silently lost by any
// code path holding a privately Loaded copy. Load stays exported for tests
// that need a fresh parse.
func Shared() (*Config, error) {
	sharedOnce.Do(func() {
		sharedCfg, sharedErr = Load()
	})
	return sharedCfg, sharedErr
}

// GetDatabaseWriteDSN returns the write database connection string.
func (c *Config) GetDatabaseWriteDSN() string {
	return c.DBPostgresqlWriteDSN
}

// GetDatabaseReadDSN returns the read database connection string.
// If DB_POSTGRESQL_READ1_DSN is set, it returns that.
// Otherwise, falls back to write DSN (no replica configured).
func (c *Config) GetDatabaseReadDSN() string {
	if c.DBPostgresqlRead1DSN != "" {
		return c.DBPostgresqlRead1DSN
	}
	return c.GetDatabaseWriteDSN()
}

// GetGlobal returns the global config instance for backwards compatibility.
// Deprecated: Use dependency injection with Load() instead.
func GetGlobal() *Config {
	return globalConfig
}

// GetEnvReloadedAt returns when the environment was last reloaded
// Deprecated: Use GetGlobal().EnvReloadedAt instead
func GetEnvReloadedAt() time.Time {
	if globalConfig != nil {
		return globalConfig.EnvReloadedAt
	}
	return time.Time{}
}

// ProviderBootstrapEntries returns the configured provider definitions.
func (c *Config) ProviderBootstrapEntries() []ProviderBootstrapEntry {
	if c == nil || c.providerEntry == nil {
		return nil
	}
	return []ProviderBootstrapEntry{*c.providerEntry}
}

// IsMediaLocalStorage returns true if local storage backend is configured.
func (c *Config) IsMediaLocalStorage() bool {
	return strings.ToLower(strings.TrimSpace(c.MediaStorageBackend)) == "local"
}

var Version = "dev"

func IsDev() bool {
	return strings.HasPrefix(Version, "dev")
}

// BillingMaxExposurePerSubjectDecimal parses the configured per-subject exposure
// cap.
//
// It returns ZERO — which the coordinator reads as "no cap" — for an empty or
// unparseable value, and that is safe here only because Load already refused an
// unparseable one at boot. The parse is repeated rather than cached on the struct
// because config is a plain env-decoded value type and a derived field would have
// to be kept in sync with every hot-reload of the shared instance.
func (c *Config) BillingMaxExposurePerSubjectDecimal() decimal.Decimal {
	if c == nil {
		return decimal.Zero
	}
	raw := strings.TrimSpace(c.BillingMaxExposurePerSubject)
	if raw == "" {
		return decimal.Zero
	}
	v, err := decimal.NewFromString(raw)
	if err != nil || v.IsNegative() {
		return decimal.Zero
	}
	return v
}

// ParseAdminEmails splits a comma-separated SYSTEM_ADMIN_EMAIL string into
// a normalised (lowercased, trimmed) slice. Safe to call with an empty string.
func ParseAdminEmails(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, email := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(email)
		if trimmed != "" {
			out = append(out, strings.ToLower(trimmed))
		}
	}
	return out
}

// DefaultModelProviderSecret is MODEL_PROVIDER_SECRET's envDefault, named so
// boot can warn when a deployment still runs on it. A test pins the two.
const DefaultModelProviderSecret = "dev-only-model-provider-secret" //nolint:gosec // G101: public dev placeholder that boot warns about, not a credential

// billingBatchCeiling bounds the three settlement batch sizes.
//
// They were clamped only from BELOW, so a misconfigured deployment could set one
// arbitrarily high and get a single query bounded by nothing but a fixed context
// timeout — which is how a routine job turns into a statement that holds locks
// long enough to matter. The ceiling is generous: 50 is the default, 1000 is far
// past any batch a healthy backlog produces, and a value above it is a typo
// rather than a tuning decision.
const billingBatchCeiling = 1000

func clampBillingBatch(v int, def int) int {
	if v <= 0 {
		return def
	}
	if v > billingBatchCeiling {
		return billingBatchCeiling
	}
	return v
}
