package infrastructure

import (
	"os"

	"github.com/google/wire"
	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/handlers/billingops"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingchargerepo"
	"tokamak/core/internal/infra/database/repository/billingsettlerepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/jobs"
)

// BillingSettlementProvider is the C2 settlement wiring.
//
// It is a separate set from BillingProvider for the reason that one is separate
// from InfrastructureProvider: the settlement half is a readable unit on its own,
// and interleaving it with admission would make the file that already holds
// thirty providers hold fifty. Everything it builds is inert while delivery is
// gated off, which is the default.
var BillingSettlementProvider = wire.NewSet(
	ProvideBillingOpsHandler,
	ProvideSettlementResolutions,
	ProvideChargeOutboxRepository,
	ProvideSettlementUsageWriter,
	ProvideSettlementBreakerTripper,
	ProvideProviderEvidence,
	ProvideSettlementDeps,
	ProvideSettler,
	ProvideSettlementFinalizerConfig,
	ProvideSettlementFinalizer,
	ProvideSettlementReconciler,
	ProvideSettlementOps,
	ProvideChargeDispatcherConfig,
	ProvideChargeDispatcher,
	ProvideBillingChargeDispatcherJob,
	ProvideBillingSettlementFinalizerJob,
	ProvideBillingSettlementReconcilerJob,

	wire.Bind(new(billingsettle.SettlementEvidence), new(*billingsettlerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.Resolutions), new(*billingsettlerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.Observations), new(*billingsettlerepo.PostgresRepository)),
	// The failed-interaction breaker work lives on the same store: it is written in
	// the settle transaction and read by the finalizer's drain (AT-14).
	wire.Bind(new(billingsettle.BreakerWork), new(*billingsettlerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.RepairRepository), new(*billingsettlerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.ReconcileRepository), new(*billingsettlerepo.PostgresRepository)),
	wire.Bind(new(billingcharge.Repository), new(*billingchargerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.Outbox), new(*billingchargerepo.PostgresRepository)),
	wire.Bind(new(billingsettle.UsageWriter), new(*billing.SettlementUsageWriter)),
	wire.Bind(new(billingsettle.BreakerTripper), new(*billing.SettlementBreakerTripper)),
)

// ProvideSettlementResolutions builds the settlement-side Postgres repository.
func ProvideSettlementResolutions(db *transaction.Database) *billingsettlerepo.PostgresRepository {
	return billingsettlerepo.NewPostgresRepository(db)
}

// ProvideChargeOutboxRepository builds the AT-19 outbox repository.
func ProvideChargeOutboxRepository(db *transaction.Database) *billingchargerepo.PostgresRepository {
	return billingchargerepo.NewPostgresRepository(db)
}

// ProvideSettlementUsageWriter adapts the token-usage service.
func ProvideSettlementUsageWriter(svc *tokenusage.Service) *billing.SettlementUsageWriter {
	return billing.NewSettlementUsageWriter(svc)
}

// ProvideSettlementBreakerTripper adapts the AZ-29 breaker.
func ProvideSettlementBreakerTripper(b *billingbreaker.Breaker) *billing.SettlementBreakerTripper {
	return billing.NewSettlementBreakerTripper(b)
}

// ProvideProviderEvidence supplies the AT-26 authoritative-evidence seam.
//
// It returns the "no provider is queryable" implementation, which is the honest
// answer for this build: none of core's provider clients exposes a generation
// lookup. See billing.NoProviderEvidence for why that is a TYPE rather than a nil
// port.
func ProvideProviderEvidence() billingsettle.ProviderEvidence {
	return billing.NoProviderEvidence{}
}

// ProvideSettlementDeps assembles the settler's dependency set.
//
// It exists as its own provider so wire resolves each seam by its INTERFACE type
// rather than by position, for the reason ProvideBillingCoordinatorDeps gives: a
// nine-parameter constructor of same-shaped ports is one where two arguments can
// be silently swapped.
func ProvideSettlementDeps(
	evidence billingsettle.SettlementEvidence,
	attempts billingattempt.Repository,
	uow billingattempt.UnitOfWork,
	resolutions billingsettle.Resolutions,
	observations billingsettle.Observations,
	usage billingsettle.UsageWriter,
	limits billingsettle.LimitFinalizer,
	outbox billingsettle.Outbox,
	breaker billingsettle.BreakerTripper,
	breakerWork billingsettle.BreakerWork,
	clock billingsettle.Clock,
) billingsettle.Deps {
	return billingsettle.Deps{
		Evidence:     evidence,
		Attempts:     attempts,
		UOW:          uow,
		Resolutions:  resolutions,
		Observations: observations,
		Usage:        usage,
		Limits:       limits,
		Outbox:       outbox,
		Breaker:      breaker,
		BreakerWork:  breakerWork,
		Clock:        clock,
	}
}

// ProvideSettler builds the AT-17 settle transaction.
func ProvideSettler(deps billingsettle.Deps, log zerolog.Logger) *billingsettle.Settler {
	return billingsettle.NewSettler(deps, log)
}

// ProvideSettlementFinalizerConfig maps env config onto the finalizer's knobs.
func ProvideSettlementFinalizerConfig(cfg *config.Config) billingsettle.FinalizerConfig {
	return billingsettle.FinalizerConfig{
		Batch: cfg.BillingFinalizerBatch,
		Lease: cfg.BillingFinalizerLease,
		// The owner id names this worker in the claims it takes, so a stuck lease can
		// be traced to a process. HOSTNAME is what the deposit sweeper's ShedLock uses
		// for the same purpose, and an empty one falls back to the constructor's
		// default rather than producing an unattributable claim.
		OwnerID: workerID("billing-finalizer"),
	}
}

// ProvideSettlementFinalizer builds the fenced finalizer.
func ProvideSettlementFinalizer(
	settler *billingsettle.Settler,
	attempts billingattempt.Repository,
	providers billingattempt.ProviderRepository,
	evidence billingsettle.ProviderEvidence,
	clock billingsettle.Clock,
	cfg billingsettle.FinalizerConfig,
	log zerolog.Logger,
) *billingsettle.Finalizer {
	return billingsettle.NewFinalizer(settler, attempts, providers, evidence, clock, cfg, log)
}

// ProvideSettlementReconciler builds the plan §4.4 checker.
func ProvideSettlementReconciler(
	repo billingsettle.ReconcileRepository,
	clock billingsettle.Clock,
	cfg *config.Config,
	log zerolog.Logger,
) *billingsettle.Reconciler {
	return billingsettle.NewReconciler(repo, clock, cfg.BillingReconcileBatch, log)
}

// ProvideSettlementOps builds the audited operator verbs.
func ProvideSettlementOps(
	outbox billingcharge.Repository,
	repairs billingsettle.RepairRepository,
	uow billingattempt.UnitOfWork,
	clock billingsettle.Clock,
	log zerolog.Logger,
) *billingsettle.Ops {
	return billingsettle.NewOps(outbox, repairs, uow, clock, log)
}

// workerID names this process in the claims and leases it takes, so a stuck one
// can be traced to a host rather than merely observed.
//
// It mirrors ProvideBillingReaper's shape rather than sharing it, because the two
// prefixes have to differ: a fence claim and a compensation claim on the same
// attempt are held by different workers, and an operator reading
// `settlement_owner` needs to know which loop is stuck.
func workerID(prefix string) string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	return prefix + "@" + host
}

// ProvideChargeDispatcherConfig maps env config onto the dispatcher's knobs.
func ProvideChargeDispatcherConfig(cfg *config.Config) billingcharge.DispatcherConfig {
	return billingcharge.DispatcherConfig{
		Batch:       cfg.BillingChargeDispatchBatch,
		ClaimLease:  cfg.BillingChargeClaimLease,
		BackoffBase: cfg.BillingChargeBackoffBase,
		BackoffMax:  cfg.BillingChargeBackoffMax,
		MaxAttempts: cfg.BillingChargeMaxAttempts,
	}
}

// ProvideChargeDispatcher builds the delivery loop's engine.
func ProvideChargeDispatcher(
	repo billingcharge.Repository,
	resolver billingcharge.Resolver,
	gate billingcharge.DeliveryGate,
	clock billingcharge.Clock,
	cfg billingcharge.DispatcherConfig,
	log zerolog.Logger,
) *billingcharge.Dispatcher {
	return billingcharge.NewDispatcher(repo, resolver, gate, clock,
		workerID("billing-charge-dispatcher"), cfg, log)
}

// ProvideBillingChargeDispatcherJob builds the delivery loop.
func ProvideBillingChargeDispatcherJob(
	d *billingcharge.Dispatcher,
	m jobs.SettlementMetrics,
	cfg *config.Config,
	log zerolog.Logger,
) *jobs.BillingChargeDispatcherJob {
	return jobs.NewBillingChargeDispatcherJob(d, m, cfg.BillingChargeDispatchInterval, log)
}

// ProvideBillingSettlementFinalizerJob builds the finalizer loop.
func ProvideBillingSettlementFinalizerJob(
	f *billingsettle.Finalizer,
	settler *billingsettle.Settler,
	m jobs.SettlementMetrics,
	cfg *config.Config,
	log zerolog.Logger,
) *jobs.BillingSettlementFinalizerJob {
	return jobs.NewBillingSettlementFinalizerJob(f, settler, m, cfg.BillingFinalizerInterval, log)
}

// ProvideBillingSettlementReconcilerJob builds the reconciliation loop.
func ProvideBillingSettlementReconcilerJob(
	r *billingsettle.Reconciler,
	m jobs.SettlementMetrics,
	cfg *config.Config,
	log zerolog.Logger,
) *jobs.BillingSettlementReconcilerJob {
	return jobs.NewBillingSettlementReconcilerJob(r, m,
		cfg.BillingReconcileEnabled, cfg.BillingReconcileInterval, log)
}

// ProvideBillingOpsHandler builds the audited operator surface for the charge
// outbox.
//
// It is wired unconditionally, like the three settlement loops, and for the same
// reason: a route that only exists once billing is switched on is a route nobody
// has called. With billing off it answers 503, which is a state an operator can
// read; a missing route is a 404 they have to guess about.
func ProvideBillingOpsHandler(
	ops *billingsettle.Ops,
	outbox billingcharge.Repository,
	log zerolog.Logger,
) *billingops.Handler {
	return billingops.NewHandler(ops, outbox, log)
}
