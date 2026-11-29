package infrastructure

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/wire"
	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingoutbox"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/billingadmin"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingbreakerrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/jobs"
)

// BillingProvider is the wire set for the billing plan's C0 slice.
//
// It is a separate set from InfrastructureProvider so the whole of billing can
// be read (and reviewed) in one place rather than interleaved with forty
// unrelated providers. Everything it builds is inert while the activation mode
// is DISABLED, which is the default.
var BillingProvider = wire.NewSet(
	ProvideBillingClientConfig,
	ProvideBillingOpsClient,
	ProvideBillingAdminHandler,
	ProvideBillingAuthorizationClient,
	ProvideBillingStatusClient,
	ProvideBillingActivationSource,
	ProvideBillingUnitOfWork,
	ProvideBillingClock,
	ProvideBillingIDSource,
	ProvideBillingLimitReserver,
	ProvideBillingSubjectResolver,
	ProvideBillingBreakerRepository,
	ProvideBillingOverageBreaker,
	ProvideBillingBreakerGate,
	ProvideBillingCeilingConfig,
	ProvideBillingCoordinatorConfig,
	ProvideBillingCoordinatorDeps,
	ProvideBillingCoordinator,
	ProvideBillingReaper,
	ProvideBillingAdmissionReaperJob,
	ProvideBillingLifecycleSender,
	ProvideBillingOutboxService,
	ProvideBillingOutboxDispatcher,
	ProvideBillingLifecycleDispatcherJob,
	ProvideOrgLifecycleAdapter,
	ProvideOrgLifecycleWiring,
	ProvideCreditGate,

	wire.Bind(new(billingadmission.AuthorizationClient), new(*billing.AuthorizationClient)),
	wire.Bind(new(billingadmission.ActivationSource), new(*billing.CachedActivationSource)),
	wire.Bind(new(billingadmission.SubjectStatusSource), new(*billing.CachedActivationSource)),
	wire.Bind(new(billingoutbox.DeliveryGate), new(*billing.CachedActivationSource)),
	wire.Bind(new(billing.SubjectSnapshotSource), new(*billing.StatusClient)),
	wire.Bind(new(billingattempt.UnitOfWork), new(*billing.UnitOfWork)),
	wire.Bind(new(billingadmission.LimitReserver), new(*billing.LimitReserver)),
	wire.Bind(new(billingadmission.SubjectResolver), new(*billing.SubjectResolver)),
	wire.Bind(new(billingadmission.BreakerGate), new(*billing.BreakerGate)),
	wire.Bind(new(billingbreaker.Repository), new(*billingbreakerrepo.PostgresRepository)),
	wire.Bind(new(billingoutbox.Sender), new(*billing.LifecycleSender)),

	// ── C2 settlement binds ────────────────────────────────────────────────
	//
	// They live HERE rather than in BillingSettlementProvider for the reason the
	// note below already records: wire requires a bind and the provider of the
	// concrete type to be in ONE set, and every concrete type on the right-hand
	// side of these five is provided above.
	//
	// The two clock binds are the same concrete type reached through two ports,
	// and that is deliberate rather than redundant: the settler and the dispatcher
	// must sample ONE clock, or a fenced write and the backoff it schedules would
	// be reasoning about different "now"s.
	wire.Bind(new(billingsettle.LimitFinalizer), new(*billing.LimitReserver)),
	wire.Bind(new(billingsettle.Clock), new(billing.SystemClock)),
	wire.Bind(new(billingcharge.Clock), new(billing.SystemClock)),
	// The resolution transport is the SAME client that speaks Authorize, Cancel
	// and Strand — see billing.AuthorizationClient.Resolve for why a second client
	// would be a second place to decode the peer's two response spellings.
	wire.Bind(new(billingcharge.Resolver), new(*billing.AuthorizationClient)),
	// The charge dispatcher's gate is the AUTHORIZATION CLIENT rather than the
	// activation source, and the difference is a stranded hold.
	//
	// The lifecycle outbox gates on "is billing switched on", which is right for it:
	// its messages describe subjects, and a DISABLED deployment has no peer that wants
	// them. A RESOLUTION is different — it releases or captures a hold billing is
	// ALREADY holding — so gating it on the current mode means an operator rolling back
	// to DISABLED during an incident strands every outstanding authorization for the
	// duration, which is exactly when nobody is watching the billing dashboards. The
	// only question that makes delivery genuinely impossible is whether a peer is
	// configured at all.
	wire.Bind(new(billingcharge.DeliveryGate), new(*billing.AuthorizationClient)),
	// ExposureReader and OrgReader are bound in repository_provider.go, next to
	// the providers of the concrete repositories they name: wire requires the
	// bind and the provider to live in one set, and splitting them was how the
	// first attempt at this wiring failed.
)

// ProvideBillingClientConfig builds the shared transport configuration.
// ProvideBillingOpsClient builds the relay to billing's operator surface. It
// is built unconditionally, like the settlement ops handler and for the same
// reason: an admin route that answers 503 "not configured" is a state an
// operator can read, a missing route is a 404 they have to guess about.
func ProvideBillingOpsClient(cfg *config.Config) *billing.OpsClient {
	return billing.NewOpsClient(billing.OpsClientConfig{
		BaseURL: cfg.BillingURL,
		Token:   cfg.BillingOpsToken,
	})
}

// ProvideBillingAdminHandler is the admin console's door into that surface.
func ProvideBillingAdminHandler(client *billing.OpsClient, log zerolog.Logger) *billingadmin.Handler {
	return billingadmin.NewHandler(client, log)
}

func ProvideBillingClientConfig(cfg *config.Config) billing.ClientConfig {
	return billing.ClientConfig{
		BaseURL:      cfg.BillingURL,
		ServiceToken: cfg.BillingServiceToken,
		TokenScope:   cfg.BillingServiceTokenScope,
		Timeout:      cfg.BillingHTTPTimeout,
	}
}

// ProvideBillingAuthorizationClient builds the ADR-0001 client.
func ProvideBillingAuthorizationClient(cc billing.ClientConfig, log zerolog.Logger) *billing.AuthorizationClient {
	return billing.NewAuthorizationClient(cc, log)
}

// ProvideBillingStatusClient builds the internal subject-status client.
//
// It is a SEPARATE client from the authorization one even though both speak to the
// same peer with the same token, and the reason is the timeout: the authorization
// call is a write on the hot path where a slow answer costs a user latency, while
// the status read is cached and its slow path is a cache miss. Sharing one
// http.Client would make the two share a timeout that suits neither.
func ProvideBillingStatusClient(cc billing.ClientConfig, log zerolog.Logger) *billing.StatusClient {
	return billing.NewStatusClient(cc, log)
}

// ProvideBillingActivationSource builds the billing-backed activation cache,
// failing boot on a configuration it cannot honestly serve.
//
// The error return is what makes the config check real: wire propagates it out of
// CreateApplication, run.go logs it fatally, and the process does not start. A
// provider that swallowed it and returned a DISABLED source would silently
// un-bill a deployment its operator believed was enrolled.
//
// The snapshot source is passed even under the DISABLED ceiling, and the cache
// never calls it there. That is deliberate rather than wasteful: a wiring that
// only existed once billing was switched on is a wiring nobody has exercised, and
// activation day is the worst time to discover a nil dependency.
func ProvideBillingActivationSource(
	cfg *config.Config,
	src billing.SubjectSnapshotSource,
	log zerolog.Logger,
) (*billing.CachedActivationSource, error) {
	ceiling := billing.ModeCeiling(cfg.BillingMode)
	out, err := billing.NewCachedActivationSource(src, ceiling, cfg.BillingClockSkewAllowance, log)
	if err != nil {
		return nil, fmt.Errorf("billing activation: %w", err)
	}
	log.Info().
		Str("billing_mode_ceiling", string(ceiling)).
		Bool("billing_peer_configured", cfg.BillingURL != "" && cfg.BillingServiceToken != "").
		Dur("clock_skew_allowance", cfg.BillingClockSkewAllowance).
		Msg("billing activation cache installed; per-org activation is billing's to decide and " +
			"this ceiling bounds what this process will act on")
	return out, nil
}

// ProvideBillingSubjectResolver builds the numeric-org to A0 BS-1 translator.
func ProvideBillingSubjectResolver(orgs billing.OrgReader) *billing.SubjectResolver {
	return billing.NewSubjectResolver(orgs)
}

// ProvideBillingBreakerRepository builds the durable AZ-29 breaker store.
func ProvideBillingBreakerRepository(db *transaction.Database) *billingbreakerrepo.PostgresRepository {
	return billingbreakerrepo.NewPostgresRepository(db)
}

// ProvideBillingOverageBreaker builds the breaker service.
func ProvideBillingOverageBreaker(repo billingbreaker.Repository, log zerolog.Logger) *billingbreaker.Breaker {
	return billingbreaker.New(repo, nil, 0, log)
}

// ProvideBillingBreakerGate adapts the breaker to the coordinator's port.
func ProvideBillingBreakerGate(b *billingbreaker.Breaker) *billing.BreakerGate {
	return billing.NewBreakerGate(b)
}

// ProvideBillingCeilingConfig maps env config onto the ceiling calculator.
func ProvideBillingCeilingConfig(cfg *config.Config) billingceiling.Config {
	return billingceiling.Config{
		InputSafetyBasisPoints:    cfg.BillingCeilingInputSafetyBasisPoints,
		OpaqueInputEnvelopeTokens: cfg.BillingCeilingOpaqueInputEnvelopeTokens,
	}
}

// ProvideBillingUnitOfWork adapts the transaction handle to the domain port.
func ProvideBillingUnitOfWork(db *transaction.Database) *billing.UnitOfWork {
	return billing.NewUnitOfWork(db)
}

// ProvideBillingClock provides the production clock.
func ProvideBillingClock() billing.SystemClock { return billing.SystemClock{} }

// ProvideBillingIDSource provides the production id minter.
func ProvideBillingIDSource() billing.UUIDSource { return billing.UUIDSource{} }

// ProvideBillingLimitReserver adapts the usage-limit service.
func ProvideBillingLimitReserver(svc *usagelimits.Service) *billing.LimitReserver {
	return billing.NewLimitReserver(svc)
}

// ProvideBillingCoordinatorConfig maps env config onto the coordinator's knobs.
func ProvideBillingCoordinatorConfig(cfg *config.Config) billingadmission.Config {
	return billingadmission.Config{
		Currency: "USD",
		// The billability-matrix version is a constant rather than an env value:
		// AT-40 requires an attempt to keep the version it was admitted under
		// forever, and a version an operator can change per deployment would make
		// two environments disagree about what "bm-v1" meant.
		SettlementPolicyVersion: billingadmission.DefaultSettlementPolicyVersion,
		MaxRequestDuration:      cfg.BillingMaxRequestDuration,
		ClockSkewAllowance:      cfg.BillingClockSkewAllowance,
		EvidenceWindow:          cfg.BillingEvidenceWindow,
		StatusLeaseMaxLifetime:  cfg.BillingActivationLeaseTTL,
		MaxInFlightPerSubject:   cfg.BillingMaxInFlightPerSubject,
		MaxExposurePerSubject:   cfg.BillingMaxExposurePerSubjectDecimal(),
	}
}

// ProvideBillingCoordinatorDeps assembles the coordinator's dependency set.
//
// It exists as its own provider so wire resolves each seam by its INTERFACE type
// rather than by position: the previous ten-parameter constructor had reached the
// point where two same-shaped additions would have been silently swappable.
func ProvideBillingCoordinatorDeps(
	attempts billingattempt.Repository,
	providers billingattempt.ProviderRepository,
	uow billingattempt.UnitOfWork,
	limits billingadmission.LimitReserver,
	client billingadmission.AuthorizationClient,
	activation billingadmission.ActivationSource,
	status billingadmission.SubjectStatusSource,
	breaker billingadmission.BreakerGate,
	exposure billingadmission.ExposureReader,
	clock billing.SystemClock,
	ids billing.UUIDSource,
) billingadmission.Deps {
	return billingadmission.Deps{
		Attempts:   attempts,
		Providers:  providers,
		UOW:        uow,
		Limits:     limits,
		Billing:    client,
		Activation: activation,
		Status:     status,
		Breaker:    breaker,
		Exposure:   exposure,
		Clock:      clock,
		IDs:        ids,
	}
}

// ProvideBillingCoordinator builds the ADR-0002 §7 saga.
func ProvideBillingCoordinator(
	deps billingadmission.Deps,
	coordCfg billingadmission.Config,
	log zerolog.Logger,
) *billingadmission.Coordinator {
	return billingadmission.NewCoordinator(deps, coordCfg, log)
}

// ProvideCreditGate builds the handler-facing admission gate.
func ProvideCreditGate(
	coord *billingadmission.Coordinator,
	subjects billingadmission.SubjectResolver,
	catalog pricing.CatalogSource,
	activation *billing.CachedActivationSource,
	ceilingCfg billingceiling.Config,
	reserver billingadmission.LimitReserver,
	settler *billingsettle.Settler,
	usage *usagetracking.Service,
	cfg *config.Config,
	log zerolog.Logger,
) *creditgate.Gate {
	return creditgate.New(creditgate.Deps{
		Coordinator: coord,
		Subjects:    subjects,
		Catalog:     catalog,
		// DeliveryEnabled is the same predicate the lifecycle outbox gates on:
		// "is billing switched on for this deployment at all". Sharing it is
		// deliberate — two predicates that answered that question could disagree,
		// and a deployment where the outbox delivers but the gate does not would
		// provision wallets for orgs it never admits.
		Enabled:     activation.DeliveryEnabled,
		Authority:   func() bool { return activation.Ceiling() == billing.CeilingAuthority },
		Reserver:    reserver,
		Ceiling:     ceilingCfg,
		MaxImages:   cfg.BillingMaxImagesPerRequest,
		WebSearches: cfg.BillingMaxWebSearchesPerRequest,
		MaxChoices:  cfg.BillingMaxChoicesPerRequest,

		// ── The settlement half (PR C2) ──────────────────────────────────────
		Settler: settler,
		// The analytics recorder is still wired in because the BYPASSED path still
		// needs it: a deployment with billing DISABLED must record usage exactly as it
		// did before billing existed, cost estimate and usage-limit finalize included.
		Usage: usage,
		// The bound on the synchronous settlement tail. It is the Responses producer's
		// own pre-existing timeout by default, which is why making the other four
		// producers synchronous does not make any of them unbounded.
		PersistTimeout: cfg.BillingSettlePersistTimeout,
	}, log)
}

// ProvideBillingReaper builds the incomplete-admission sweeper.
//
// The owner id includes the hostname so a stuck compensation claim can be traced
// to a pod rather than merely observed. The claim lease and the minimum age are
// left at their defaults, which derive from the configured maximum request
// duration — an attempt cannot legitimately sit pre-dispatch for longer than a
// request may take, so anything older is abandoned rather than slow.
func ProvideBillingReaper(c *billingadmission.Coordinator) *billingadmission.Reaper {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	return billingadmission.NewReaper(c, 0, "billing-reaper@"+host, 0, 0)
}

// ProvideBillingAdmissionReaperJob builds the reaper's background loop.
//
// It takes the authorization client as well as the reaper, and only to READ its
// off-protocol counter. The client alerts at the moment of each mismatch, which is
// what pages; the sweep tick is what keeps telling an operator that the peer is
// STILL answering wrongly, and a peer whose codes have drifted does not heal
// itself.
// The job is always CONSTRUCTED, and decides for itself whether to loop: with the
// flag off it watches for outstanding durable work and stays idle only while
// there is none. Constructing it unconditionally is what makes that possible —
// returning nil here would have made "disabled" mean "abandon anything the
// system still owes".
//
// A CONFIGURATION THAT CANNOT FINISH THE JOB IS WARNED ABOUT, NOT REFUSED.
// DISABLED mode does not require a billing URL or token, so work forced into
// recovery may find no peer to cancel authorizations against. Refusing to boot
// would take the whole inference router down over a billing backlog, which trades
// a money problem for an availability outage.
//
// Be clear about what that costs: a pre-dispatch CREDIT_AUTHORIZED attempt
// CANNOT reach CANCELLED while the Cancel call keeps failing — AT-33 forbids
// writing "compensated" on a compensation that did not happen — so it stays
// nonterminal and retries. The warning is the mechanism that gets the peer
// configured; the reaper alone cannot finish those rows.
func ProvideBillingAdmissionReaperJob(
	reaper *billingadmission.Reaper,
	client *billing.AuthorizationClient,
	attempts billingattempt.Repository,
	cfg *config.Config,
	log zerolog.Logger,
) *jobs.BillingAdmissionReaperJob {
	enabled := cfg != nil && cfg.BillingJobsEnabled
	interval := time.Duration(0)
	if cfg != nil {
		interval = cfg.BillingReaperInterval
	}
	if !enabled && cfg != nil && (cfg.BillingURL == "" || cfg.BillingServiceToken == "") {
		log.Warn().Msg("billing loops are disabled and no billing peer is configured; " +
			"if outstanding work forces them on, compensations that need the peer cannot " +
			"complete until TOKAMAK_BILLING_URL and TOKAMAK_BILLING_SERVICE_TOKEN are set")
	}
	return jobs.NewBillingAdmissionReaperJob(
		reaper, client, interval, enabled, unfinishedAttempts{attempts}, log)
}

// unfinishedAttempts adapts the attempt repository to the job's probe.
type unfinishedAttempts struct{ repo billingattempt.Repository }

func (u unfinishedAttempts) Pending(ctx context.Context) (int64, error) {
	if u.repo == nil {
		return 0, nil
	}
	return u.repo.CountUnfinished(ctx)
}

// pendingOutbox adapts the outbox repository to the job's probe.
type pendingOutbox struct{ repo billingoutbox.Repository }

func (p pendingOutbox) Pending(ctx context.Context) (int64, error) {
	if p.repo == nil {
		return 0, nil
	}
	return p.repo.PendingCount(ctx)
}

// ProvideBillingLifecycleSender builds the HTTP sender for org lifecycle facts.
//
// Its timeout comes from a separate, longer default inside the sender rather
// than from BillingHTTPTimeout: the authorization call is on the request path
// where a slow answer costs a user latency, while a lifecycle event has nobody
// waiting on it, so a short timeout there would only manufacture retries.
func ProvideBillingLifecycleSender(cc billing.ClientConfig, log zerolog.Logger) *billing.LifecycleSender {
	cc.Timeout = 0
	return billing.NewLifecycleSender(cc, log)
}

// ProvideBillingOutboxService builds the lifecycle-fact emitter.
func ProvideBillingOutboxService(
	repo billingoutbox.Repository,
	versions billingoutbox.VersionAllocator,
	clock billing.SystemClock,
	ids billing.UUIDSource,
) *billingoutbox.Service {
	return billingoutbox.NewService(repo, versions, clock, ids)
}

// ProvideBillingOutboxDispatcher builds the drain loop's logic.
func ProvideBillingOutboxDispatcher(
	repo billingoutbox.Repository,
	sender billingoutbox.Sender,
	gate billingoutbox.DeliveryGate,
	clock billing.SystemClock,
	log zerolog.Logger,
) *billingoutbox.Dispatcher {
	return billingoutbox.NewDispatcher(repo, sender, gate, clock, billingoutbox.DispatcherConfig{}, log)
}

// ProvideOrgLifecycleAdapter builds the seam the organization service reports
// lifecycle facts through.
func ProvideOrgLifecycleAdapter(outbox *billingoutbox.Service) *billing.OrgLifecycleAdapter {
	return billing.NewOrgLifecycleAdapter(outbox)
}

// ProvideOrgLifecycleWiring attaches the emitter and the transaction boundary to
// the organization service.
//
// The marker return is load-bearing, not ceremony: Wire prunes a provider whose
// result nobody consumes, and this provider's whole job is a side effect. Without
// a consumed value the emitter would be silently dropped and the outbox would
// stay empty forever, with nothing failing to say so. Same reason
// RBACMirrorWired exists.
func ProvideOrgLifecycleWiring(
	orgSvc *organization.Service,
	adapter *billing.OrgLifecycleAdapter,
	uow *billing.UnitOfWork,
	cfg *config.Config,
	log zerolog.Logger,
) billing.OrgLifecycleWiring {
	if orgSvc == nil || adapter == nil || uow == nil {
		return billing.OrgLifecycleWiring{}
	}
	// PRODUCTION IS GATED BY THE SAME FLAG AS THE DRAIN, and it has to be.
	//
	// The emitter appends a lifecycle fact inside every organization write. The
	// dispatcher that delivers those facts is behind TOKAMAK_BILLING_JOBS_ENABLED.
	// If production were left unconditional, the default configuration would
	// append rows forever with nothing draining them — an unbounded backlog in
	// every deployment that has no billing service at all, and a first-drain that
	// replays the entire history of org changes on the day billing is switched on.
	//
	// The flag therefore stops NEW production here. It does not stop delivery of
	// what is already recorded: the dispatcher watches for a non-empty outbox and
	// drains it regardless, because another pod may still be producing.
	//
	// C1 ACTIVATION PREREQUISITE. Org changes made while this is off leave no
	// durable fact, so turning it back on resumes future events and cannot replay
	// the missed ones. Activation must snapshot current org state or fail closed
	// before billing-side lifecycle state can be trusted.
	if cfg == nil || !cfg.BillingJobsEnabled {
		log.Info().Msg("billing lifecycle emission is off (TOKAMAK_BILLING_JOBS_ENABLED=false); " +
			"org changes made now will need an activation-time snapshot, not a replay")
		return billing.OrgLifecycleWiring{}
	}
	// SetBillingLifecycle installs the emitter and the unit of work together, or
	// neither: an emitter without a transaction boundary would append lifecycle
	// facts that can commit independently of their cause, which is the exact
	// failure the outbox pattern exists to prevent.
	orgSvc.SetBillingLifecycle(adapter, uow)
	log.Info().Msg("organization lifecycle facts are emitted to the billing outbox")
	return billing.OrgLifecycleWiring{}
}

// ProvideBillingLifecycleDispatcherJob builds the drain loop's background job.
//
// Behind the same flag as the reaper AND as lifecycle emission, so a deployment
// never produces facts it does not drain. Like the reaper it is always
// constructed and, when disabled, watches the outbox rather than checking once:
// rows appended before the flag was turned off — or by a pod that still has it
// on — have to be delivered, and nothing else delivers them.
func ProvideBillingLifecycleDispatcherJob(
	dispatcher *billingoutbox.Dispatcher,
	outbox billingoutbox.Repository,
	cfg *config.Config,
	log zerolog.Logger,
) *jobs.BillingLifecycleDispatcherJob {
	enabled := cfg != nil && cfg.BillingJobsEnabled
	interval := time.Duration(0)
	if cfg != nil {
		interval = cfg.BillingOutboxDispatchInterval
	}
	return jobs.NewBillingLifecycleDispatcherJob(
		dispatcher, interval, enabled, pendingOutbox{outbox}, log)
}
